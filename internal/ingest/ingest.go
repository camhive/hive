// Package ingest keeps the video engine in step with the camera store: every
// enabled camera's streams are engine sources, nothing else is. A source
// carries the camera's audio setting; changing it re-adds the source. It also
// supervises the engine process, restarting it and re-adding sources when it
// dies, stops answering or takes no camera (silence.go). Reconcile is idempotent and runs periodically, on demand (Notify)
// and after an engine restart.
package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/video"
)

// CameraLister is the part of the store ingest needs.
type CameraLister interface {
	List(ctx context.Context) ([]camera.Camera, error)
}

// Supervised is implemented by engines whose process can die; Exited is
// closed when the current process has exited.
type Supervised interface {
	Exited() <-chan struct{}
}

// Options tune the loop.
type Options struct {
	Interval       time.Duration // periodic reconcile; default 30s
	RestartBackoff time.Duration // wait before restarting a dead engine; default 2s
	AskEvery       time.Duration // from one question to the engine whether it lives to the next (#290); default 10s
	AskLimit       time.Duration // for its answer; default 10s
	// OnStart hears every (re)start of the engine: camera care (#163) does
	// not count the gap and the streams coming up as trouble.
	OnStart func(at time.Time)
	// OnHung hears of every engine that is ended because it does not answer
	// (#290) or takes no Camera (#294), before it is. It must not block.
	OnHung func(Hung)
	// Step hears that the loop moves (#283): at every round, start and source.
	Step   func()
	Logger *slog.Logger
}

// Ingest is the reconciler.
type Ingest struct {
	store  CameraLister
	engine video.Engine
	opts   Options
	log    *slog.Logger

	mu     sync.Mutex
	actual map[sourceKey]video.Source // what we believe the engine has; the zero Source: not known, a call failed
	again  sync.Map                   // sourceKey: Sources to delete and add again; filled by listen
	kick   chan struct{}
	down   atomic.Pointer[error] // why no engine runs; nil while one does and before Run
	hangs  atomic.Pointer[Hangs] // nil before the first; written by one goroutine after another, Run's or its listen's
}

type sourceKey struct {
	cam    video.CameraID
	stream video.Stream
}

// New creates an Ingest; Run or Reconcile drive it.
func New(store CameraLister, engine video.Engine, opts Options) *Ingest {
	if opts.Interval == 0 {
		opts.Interval = 30 * time.Second
	}
	if opts.RestartBackoff == 0 {
		opts.RestartBackoff = 2 * time.Second
	}
	if opts.AskEvery == 0 {
		opts.AskEvery = askEvery
	}
	if opts.AskLimit == 0 {
		opts.AskLimit = askLimit
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.OnStart == nil {
		opts.OnStart = func(time.Time) {}
	}
	if opts.OnHung == nil {
		opts.OnHung = func(Hung) {}
	}
	if opts.Step == nil {
		opts.Step = func() {}
	}
	return &Ingest{store: store, engine: engine, opts: opts, log: opts.Logger, actual: map[sourceKey]video.Source{}, kick: make(chan struct{}, 1)}
}

// Notify asks the running loop to reconcile now (e.g. after a camera change).
func (i *Ingest) Notify() {
	select {
	case i.kick <- struct{}{}:
	default:
	}
}

// Reconcile makes the engine's sources equal the desired set. Errors from
// individual sources are collected; the rest of the set is still applied.
func (i *Ingest) Reconcile(ctx context.Context) error {
	cams, err := i.store.List(ctx)
	if err != nil {
		return fmt.Errorf("ingest: list cameras: %w", err)
	}
	desired := desiredSources(cams)

	i.mu.Lock()
	defer i.mu.Unlock()
	var errs []error
	for key, src := range desired {
		i.opts.Step() // an engine that hangs makes each of them take seconds
		if _, again := i.again.LoadAndDelete(key); again {
			errs = append(errs, i.remove(ctx, key)) // added below in any case: the path may have come free since
		}
		if cur, ok := i.actual[key]; ok && cur == src {
			continue
		}
		if err := i.engine.AddSource(ctx, src); err != nil {
			i.actual[key] = video.Source{}
			errs = append(errs, fmt.Errorf("ingest: add %s/%s: %w", key.cam, key.stream, err))
			continue
		}
		i.actual[key] = src
		i.log.Info("source added", "camera", key.cam, "stream", key.stream)
	}
	for key := range i.actual {
		i.opts.Step()
		if _, ok := desired[key]; ok {
			continue
		}
		errs = append(errs, i.remove(ctx, key))
	}
	return errors.Join(errs...)
}

// remove takes a source from the engine. The caller holds the lock.
func (i *Ingest) remove(ctx context.Context, key sourceKey) error {
	if err := i.engine.RemoveSource(ctx, key.cam, key.stream); err != nil {
		i.actual[key] = video.Source{}
		return fmt.Errorf("ingest: remove %s/%s: %w", key.cam, key.stream, err)
	}
	delete(i.actual, key)
	i.log.Info("source removed", "camera", key.cam, "stream", key.stream)
	return nil
}

// desiredSources maps enabled cameras with known streams to engine sources,
// with credentials placed in the URL for the RTSP client that pulls them, the
// camera's audio setting (ADR-0015) and the Stream analysed for motion.
func desiredSources(cams []camera.Camera) map[sourceKey]video.Source {
	out := map[sourceKey]video.Source{}
	for _, c := range cams {
		if !c.Enabled {
			continue
		}
		for name, s := range c.Streams {
			if s.URL == "" {
				continue
			}
			key := sourceKey{cam: video.CameraID(c.ID), stream: video.Stream(name)}
			out[key] = video.Source{Camera: key.cam, Stream: key.stream, URL: withCredentials(s.URL, c.Credentials), Audio: c.RecordAudio,
				Analyse: name == c.AnalysedStream()}
		}
	}
	return out
}

func withCredentials(raw string, creds camera.Credentials) string {
	if creds.Username == "" && creds.Password == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.User = url.UserPassword(creds.Username, creds.Password)
	return u.String()
}

// Reasons of Down that are not a failed start.
var (
	errStarting = errors.New("ingest: the video engine is starting")
	errEnded    = errors.New("ingest: the video engine ended by itself")
	errSilent   = errors.New("ingest: the video engine does not answer")
	errRefuses  = errors.New("ingest: the video engine takes no camera")
)

// ranBefore reports an engine that had started: each of its ends is told.
func ranBefore(err error) bool {
	return errors.Is(err, errEnded) || errors.Is(err, errSilent) || errors.Is(err, errRefuses)
}

// Down says why no engine runs, nil while one does; one in Trouble does not. Before
// Run there is nothing to say.
func (i *Ingest) Down() error {
	if err := i.down.Load(); err != nil {
		return *err
	}
	return nil
}

// Run keeps an engine running until ctx ends: it starts it, again when it
// dies, hangs or does not start, and keeps its sources in step. It returns once the
// engine is gone (#233).
func (i *Ingest) Run(ctx context.Context) {
	defer func() { _ = i.engine.Stop() }()
	i.down.Store(&errStarting)
	said := ""
	for ctx.Err() == nil {
		i.opts.Step()
		err := i.startEngine(ctx)
		if err == nil {
			i.down.Store(nil)
			err = i.follow(ctx)
		}
		if ctx.Err() != nil {
			return
		}
		i.down.Store(&err)
		if err.Error() != said || ranBefore(err) { // a taken port stays taken for hours
			said = err.Error()
			i.log.Error("no video engine: nothing is recorded; starting it again", "err", err, "every", i.opts.RestartBackoff)
		}
		select {
		case <-ctx.Done():
		case <-time.After(i.opts.RestartBackoff):
		}
	}
}

// follow reconciles at once, every Interval and on Notify, until the engine
// has exited, hangs, or ctx ends; it returns which.
func (i *Ingest) follow(ctx context.Context) error {
	exited := i.exited()
	ctx, end := context.WithCancelCause(ctx)
	var asking sync.WaitGroup
	defer asking.Wait()
	defer end(nil)
	asking.Go(func() { // beside the loop: an engine that hangs keeps that waiting for minutes
		if err := i.listen(ctx, exited); err != nil {
			end(err)
		}
	})
	ticker := time.NewTicker(i.opts.Interval)
	defer ticker.Stop()
	for {
		if err := i.Reconcile(ctx); err != nil && ctx.Err() == nil {
			i.log.Warn("reconcile", "err", err)
		}
		i.opts.Step()
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-ticker.C:
		case <-i.kick:
		case <-exited:
			return errEnded
		}
	}
}

// startEngine (re)starts the engine and forgets what it had: a fresh process
// has no sources, so the next Reconcile re-adds everything.
func (i *Ingest) startEngine(ctx context.Context) error {
	_ = i.engine.Stop()
	if err := i.engine.Start(ctx); err != nil {
		return fmt.Errorf("ingest: start engine: %w", err)
	}
	i.hangs.Store(&Hangs{Restarts: i.Hangs().Restarts})
	i.opts.OnStart(time.Now())
	i.mu.Lock()
	i.actual = map[sourceKey]video.Source{}
	i.mu.Unlock()
	return nil
}

// exited returns the engine's exit channel, or one that never fires.
func (i *Ingest) exited() <-chan struct{} {
	if s, ok := i.engine.(Supervised); ok {
		return s.Exited()
	}
	return nil
}
