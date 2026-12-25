// Package objects makes Object events (ADR-0025, decision 4) of what the
// Object detector finds: it runs the detector while the licence allows it,
// gives it the motion episodes, and records the several Decisions of an
// episode as one Event with one thumbnail. Recording and motion Events never
// depend on it. It says when an episode has a person and when nobody looks for
// one (Options.Person, Options.Unwatched); picture, box and score stay here.
package objects

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/camhive/hive/internal/detect"
	"github.com/camhive/hive/internal/detect/source"
	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/events"
	"github.com/camhive/hive/internal/pull"
	"github.com/camhive/hive/internal/store"
)

// KindPerson is the kind of the Event for a person.
const KindPerson = "object.person"

// checkEvery is how often the licence is looked at: it changes when the cloud
// sends another, and by itself when it expires.
const checkEvery = 5 * time.Second

// Detector finds persons in motion episodes; *detect.Detector does.
type Detector interface {
	Begin(e detect.Episode)
	End(camera string)
	Ready() bool // a sidecar has passed its start
	Works() bool // one runs now
	Decodes(codec pull.Codec) bool
	Close()
}

// Events is where the Events are kept; *store.Events is one.
type Events interface {
	events.Sink
	SetData(ctx context.Context, id int64, data json.RawMessage) error
}

// Options are what a Watch works with; all but Logger are required.
type Options struct {
	Events Events
	// Source is what a motion episode of the Camera that begins now is judged
	// from; false when there is nothing.
	Source func(camera string) (source.Source, bool)
	// Thumbnail stores an Event's picture beside the footage of the time at.
	Thumbnail func(ctx context.Context, camera, stream string, at time.Time, event int64, jpeg []byte) error
	// Allowed says whether the licence in force has person detection.
	Allowed func() bool
	// Start starts a Detector; cfg has what the Watch wants to be told.
	Start func(cfg detect.Config) (Detector, error)
	// Person gets the Object event once it is written, without its data, and
	// the motion Event of its episode: once for an episode.
	Person func(e, motion store.Event)
	// Unwatched gets the motion Event of an episode that Watches promised and
	// nobody looks at after all, as long as no person was found in it.
	Unwatched func(motion store.Event)
	Logger    *slog.Logger
}

// Watch is object detection as the Hive runs it; Run drives it.
type Watch struct {
	o        Options
	log      *slog.Logger
	rec      *recorder
	degraded *events.Condition

	mu     sync.Mutex
	det    Detector // nil while none runs
	proven bool     // a detector has been ready since the Hive started
}

// New makes a Watch.
func New(o Options) *Watch {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	return &Watch{
		o: o, log: o.Logger, rec: newRecorder(o),
		degraded: events.NewCondition(o.Events, "", detect.KindDegraded, events.WithLogger(o.Logger)),
	}
}

// Run starts and stops the detector as the licence says, until ctx ends. The
// motion hub must have ended its episodes by then: Run returns when their
// Events are written, or after stopIn when the disk does not answer. A Hive
// where the detector does not start is not one that can do it later, so that
// is tried once.
func (w *Watch) Run(ctx context.Context) {
	go w.rec.run()
	defer w.rec.stop()
	defer w.switchOff()
	tick := time.NewTicker(checkEvery)
	defer tick.Stop()
	for refused := false; ; {
		switch allowed, runs := w.o.Allowed(), w.detector() != nil; {
		case allowed && !runs && !refused:
			refused = !w.switchOn()
		case !allowed && runs:
			w.log.Info("object detection is off: the licence does not have it")
			w.switchOff()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (w *Watch) switchOn() bool {
	d, err := w.o.Start(detect.Config{Sink: w.rec, Degraded: w.degraded, Unwatched: w.rec.unwatched})
	if err != nil {
		level := slog.LevelWarn
		if errors.Is(err, detect.ErrNoUser) { // an installation from before the detector
			level = slog.LevelInfo
		}
		if errors.Is(err, detect.ErrUserRefused) { // the owner has to change it, and start the hive again
			w.degraded.Begin(context.Background(), time.Now(), detect.Degradation{Reason: detect.Reason(err)})
		}
		w.log.Log(context.Background(), level, "no object detection on this hive", "err", err)
		return false
	}
	w.log.Info("object detection is on")
	w.mu.Lock()
	w.det = d
	w.mu.Unlock()
	return true
}

// switchOff ends the detector, and with it analytics.degraded.
func (w *Watch) switchOff() {
	w.Ready() // before what it says is gone
	w.mu.Lock()
	d := w.det
	w.det = nil
	w.mu.Unlock()
	if d != nil {
		d.Close()
	}
	w.degraded.End(context.Background(), time.Now()) // also of a detector that was refused
}

func (w *Watch) detector() Detector {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.det
}

// Ready reports whether this Hive can detect objects (the Capability
// analytics.objects): a detector has been ready since the Hive started. It
// says nothing about a pause or the licence, which have their own signs.
func (w *Watch) Ready() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.proven = w.proven || w.det != nil && w.det.Ready()
	return w.proven
}

// Runs reports whether a detector takes pictures now.
func (w *Watch) Runs() bool {
	d := w.detector()
	return d != nil && d.Works()
}

// Decodes reports whether the detector takes pictures of this codec; true
// while none runs.
func (w *Watch) Decodes(codec pull.Codec) bool {
	d := w.detector()
	return d == nil || d.Decodes(codec)
}

// Watches reports whether persons are looked for in a motion episode of the
// Camera that begins now: a detector runs and the Camera has a source for it.
func (w *Watch) Watches(camera string) bool {
	if !w.Runs() {
		return false
	}
	_, ok := w.o.Source(camera)
	return ok
}

// Observe takes a motion Event when it begins and when it ends
// (motion.Options.Observe). watched is what Watches said of it at its
// beginning. It waits for no disk and no detector.
func (w *Watch) Observe(e store.Event, watched bool) {
	d := w.detector()
	if !e.End.IsZero() {
		w.rec.ended(e)
		if d != nil {
			d.End(e.Camera)
		}
		return
	}
	var from source.Source
	ok := d != nil
	if ok {
		from, ok = w.o.Source(e.Camera)
	}
	if !ok {
		if watched { // gone since Watches was asked
			w.o.Unwatched(e)
		}
		return
	}
	w.rec.began(e, string(from.Stream), watched)
	d.Begin(detect.Episode{ID: e.ID, Camera: e.Camera, Start: e.At, Keyframes: from.Keyframes, Full: from.Stream == camera.Main, Snapshot: from.Snapshot})
}
