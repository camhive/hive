// Package detect is the Hive's side of the object detector (ADR-0025): it
// runs the sidecar camhive-detect, sends it keyframes while a Camera has a
// motion episode, and hands each person found to a Sink.
//
// The sidecar decodes what cameras send with C code, so neither its input
// nor its output is trusted: it runs with an empty environment, no
// descriptor but its three pipes and a memory limit, every answer is
// checked against docs/protocol/detect.md, and a sidecar that hangs, crashes
// or breaks the protocol is killed. Nothing here is on the packet path: the
// keyframes come out of a pull.Ring, which never waits for its readers.
package detect

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/camhive/hive/internal/pull"
)

// class is what is looked for: persons first (ADR-0025).
const class = "person"

// PersonThreshold is the lowest score that counts as a person. ADR-0025,
// decision 3, says how it is set.
const PersonThreshold = 0.45

// MaxMemory is what the sidecar may hold, in bytes (ADR-0025, decision 7).
const MaxMemory = 300 << 20

// maxAddressSpace is RLIMIT_AS of a sidecar whose memory no control group
// caps. It is more than twice the largest virtual size measured: 71.4 MiB on a
// Raspberry Pi 400, 81.7 MiB on x86-64 (ADR-0025, decision 7).
const maxAddressSpace = 192 << 20

// Decision is one person found in one keyframe. A person who stays in the
// picture gives several in one episode.
type Decision struct {
	Camera  string
	Episode int64     // the ID of the Episode the keyframe was judged for
	At      time.Time // the keyframe's; it may be a little before the episode's start
	Class   string    // the model's name for it
	Score   float64   // 0 to 1, at least the Threshold
	Box     Box
	Picture []byte // the box and a fifth around it as a JPEG of at most 64 KiB; nil when it did not fit
}

// Box is a place in a picture: fractions of its width and height from the
// top left corner, each 0 to 1.
type Box struct{ Left, Top, Right, Bottom float64 }

// Sink takes the decisions, one call at a time. Detection waits for it. The
// answer to a keyframe that was sent before its episode ended still comes
// after the end.
type Sink interface {
	Found(ctx context.Context, d Decision)
}

// Config describes a Detector.
type Config struct {
	Binary string // camhive-detect
	Model  string // its model: the path without .param and .bin
	Sink   Sink
	// Degraded, when set, begins when detection pauses after repeated
	// failures and ends once it has run for ten minutes without one.
	Degraded Condition
	// Unwatched, when set, is told, once for an episode, that nobody looks for
	// persons in it: it went answerIn without an answer, not counting a wait
	// for its turn (queue.overdue), it ended without one to its last keyframe,
	// or the sidecar failed or Close came with it open. A person may still be
	// found later. It is called with the Detector locked: it must return at
	// once and not call the Detector.
	Unwatched func(episode int64)

	// User is who the sidecar runs as: the dedicated user with nothing of its
	// own. Only a Hive that is root can set it, and it must: nil is the Hive's
	// own user.
	User *User
	// Prepare, when set, runs before every start of the sidecar: it puts the
	// files at Binary and Model in place and returns the directory of the
	// control group that caps its memory, "" for none. An error is a failed
	// start.
	Prepare func() (cgroup string, err error)

	Threshold float64       // the lowest score that counts; default PersonThreshold
	StartIn   time.Duration // how long a start may take; default 30s
	Deadline  time.Duration // for each picture; default 2s
	Logger    *slog.Logger

	euid         func() int // of the Hive; default os.Geteuid
	addressSpace uint64     // where no control group caps the memory; default maxAddressSpace
}

// User is an account of the system.
type User struct{ UID, GID uint32 }

// ErrRoot is New's when the sidecar would run as root.
var ErrRoot = errors.New("detect: the sidecar must not run as root")

// ErrUser is New's when Config.User is set and the Hive is not root: it could
// not start anything as somebody else.
var ErrUser = errors.New("detect: only a hive that is root can run the sidecar as another user")

func (c *Config) applyDefaults() {
	if c.Threshold == 0 {
		c.Threshold = PersonThreshold
	}
	if c.StartIn == 0 {
		c.StartIn = 30 * time.Second
	}
	if c.Deadline == 0 {
		c.Deadline = 2 * time.Second
	}
	if c.euid == nil {
		c.euid = os.Geteuid
	}
	if c.addressSpace == 0 {
		c.addressSpace = maxAddressSpace
	}
	if c.Degraded == nil {
		c.Degraded = nobody{}
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
}

// sidecar is one running camhive-detect; *process is the real one.
type sidecar interface {
	handshake() error                // until it is ready and tested
	offers(c codec) bool             // whether it decodes c; once it is ready
	model() Model                    // what it says it is; once it is ready
	judge(r request) (answer, error) // after an error only end may follow
	exited() <-chan struct{}         // closed when it ended by itself
	cpu() time.Duration              // used in its life, also after end
	end(err error) error             // makes sure it is gone and says why
}

// spawner starts a sidecar.
type spawner func(ctx context.Context) (sidecar, error)

// Detector runs one sidecar for all Cameras, from New to Close: it starts
// it again when it fails and spreads its CPU budget over the Cameras. Its
// methods never wait for the sidecar, but for Close.
type Detector struct {
	cfg    Config
	log    *slog.Logger
	spawn  spawner
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	wake   chan struct{}                       // something new waits
	ready  atomic.Bool                         // a sidecar has passed its start
	works  atomic.Bool                         // one that has runs now
	offers atomic.Pointer[map[pull.Codec]bool] // what the last one said it decodes

	mu    sync.Mutex
	queue *queue

	// For the goroutine of loop alone.
	budget  budget
	told    map[string]time.Time // when a Camera last had a codec that the sidecar lacks
	counted time.Duration        // of the running sidecar's CPU time
}

// New starts a Detector. It fails where there is no sidecar to run
// (os.ErrNotExist, but not when cfg.Prepare brings it; or
// errors.ErrUnsupported on systems other than Linux), where it would run as
// root (ErrRoot) and where the Hive cannot run it as cfg.User (ErrUser); what
// goes wrong later is handled and logged.
func New(cfg Config) (*Detector, error) {
	if cfg.Sink == nil {
		return nil, errors.New("detect: no sink")
	}
	cfg.applyDefaults()
	spawn, err := newSpawner(cfg)
	if err != nil {
		return nil, err
	}
	return run(cfg, spawn), nil
}

func run(cfg Config, spawn spawner) *Detector {
	d := &Detector{cfg: cfg, log: cfg.Logger, spawn: spawn, queue: newQueue(), wake: make(chan struct{}, 1), told: map[string]time.Time{}}
	d.queue.unwatched = cfg.Unwatched
	d.ctx, d.cancel = context.WithCancel(context.Background())
	d.wg.Go(func() { d.loop(d.ctx) })
	return d
}

// Close ends every episode and the sidecar and waits until both are gone.
func (d *Detector) Close() {
	d.mu.Lock()
	d.queue.giveUp()
	d.cancel()
	d.mu.Unlock()
	d.wg.Wait()
}

// Ready reports whether a sidecar of this Detector has passed its start: it
// was ready, confined, and its self-test was right. It stays true while
// detection pauses because later ones fail (Config.Degraded).
func (d *Detector) Ready() bool { return d.ready.Load() }

// Works reports whether a sidecar runs now that takes pictures: not between a
// failure and the next start, and not in a pause.
func (d *Detector) Works() bool { return d.works.Load() }

// Decodes reports whether the sidecar takes pictures of this codec. Before
// one has said what it takes, none counts as missing.
func (d *Detector) Decodes(c pull.Codec) bool {
	offers := d.offers.Load()
	return offers == nil || (*offers)[c]
}

// answerIn is how long an episode may go without a keyframe judged before it
// counts as unwatched. The first answer normally takes less than a second,
// and the first new keyframe goes 2.5 s after the episode's beginning.
const answerIn = 15 * time.Second

// Begin starts detection for a motion episode. One of the same Camera that
// is still open ends.
func (d *Detector) Begin(e Episode) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ctx.Err() != nil {
		if d.cfg.Unwatched != nil {
			d.cfg.Unwatched(e.ID)
		}
		return
	}
	ctx, cancel := context.WithCancel(d.ctx)
	now := time.Now()
	ep := &episode{Episode: e, opened: now, looked: now, cancel: cancel}
	d.queue.open(ep)
	d.watch(ep, answerIn)
	d.wg.Go(func() {
		if e.Snapshot != nil {
			d.snapshots(ctx, ep)
			return
		}
		e.Keyframes.Serve(ctx, e.Start, taker{d, ep})
	})
}

// watch looks again in a while whether an episode is looked at, until it is
// over or given up.
func (d *Detector) watch(e *episode, in time.Duration) {
	time.AfterFunc(in, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if in := d.queue.overdue(time.Now(), e); in > 0 {
			d.watch(e, in)
		}
	})
}

// judged notes whether a keyframe of the episode got an answer.
func (d *Detector) judged(e *episode, answered bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	e.judged = answered
	if answered {
		e.looked = time.Now()
	}
}

// End ends detection for the Camera's motion episode.
func (d *Detector) End(camera string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if e, ok := d.queue.episodes[camera]; ok {
		d.queue.close(e)
	}
}

// taker is an episode as the consumer of its keyframes.
type taker struct {
	d *Detector
	e *episode
}

// Take lets the keyframe wait for the sidecar. Only for the ones kept from
// the episode's beginning it waits for the answer: they go one after the
// other, until a person is found. A later one is replaced by the next when
// it still waits then. k.At must carry its monotonic reading, as time.Now
// gives it: a keyframe that seems no newer than the Camera's last one, because
// the wall clock stepped back, is taken for one that was judged.
func (t taker) Take(ctx context.Context, k pull.Keyframe) (found bool) {
	r, ok := keyframeRequest(k, t.e.Full)
	if !ok {
		return false
	}
	j := &job{request: r, at: k.At, kept: !k.At.After(t.e.opened), found: make(chan bool, 1)}
	if !t.d.submit(t.e, j) || !j.kept {
		return false
	}
	select {
	case found = <-j.found:
	case <-ctx.Done():
	}
	return found
}

func (d *Detector) submit(e *episode, j *job) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.queue.wait(time.Now(), e, j) {
		return false
	}
	select {
	case d.wake <- struct{}{}:
	default:
	}
	return true
}

// loop keeps a sidecar running until ctx ends.
func (d *Detector) loop(ctx context.Context) {
	var b breaker
	for {
		j, err := d.session(ctx)
		if ctx.Err() != nil {
			return
		}
		wait, paused := b.failed(time.Now())
		dropped := d.drop(j, paused)
		d.log.Warn("object detector failed", "err", err, "episodes_dropped", dropped, "retry_in", wait)
		if paused {
			d.log.Error("object detection pauses: too many failures", "for", wait)
			d.cfg.Degraded.Begin(ctx, time.Now(), Degradation{Reason: Reason(err)})
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		d.resume()
	}
}

// drop ends the episodes a failed sidecar leaves without an answer; in a
// pause no other may wait either, so all are unwatched.
func (d *Detector) drop(j *job, paused bool) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.queue.paused = paused
	if paused {
		d.queue.giveUp()
	}
	return d.queue.drop(j)
}

func (d *Detector) resume() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.queue.paused = false
}

// session is the life of one sidecar. It returns why it ended and what was
// in flight then.
func (d *Detector) session(ctx context.Context) (*job, error) {
	s, err := d.spawn(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNotStarted, err)
	}
	d.counted = 0
	defer func() { d.budget.start(time.Now(), d.used(s)) }()
	if err := s.handshake(); err != nil {
		return nil, fmt.Errorf("%w: %w", errNotStarted, s.end(err))
	}
	offers := map[pull.Codec]bool{}
	for name, c := range codecs {
		offers[name] = s.offers(c)
	}
	d.offers.Store(&offers)
	d.ready.Store(true)
	d.works.Store(true)
	defer d.works.Store(false)
	j, err := d.serve(ctx, s)
	return j, s.end(err)
}

// used is the CPU time the sidecar has used since the last call.
func (d *Detector) used(s sidecar) time.Duration {
	total := max(s.cpu(), d.counted) // 0 when it ends this moment
	used := total - d.counted
	d.counted = total
	return used
}

// serve sends the sidecar what waits, one picture at a time, until it fails
// or ctx ends.
func (d *Detector) serve(ctx context.Context, s sidecar) (*job, error) {
	d.budget.start(time.Now(), d.used(s))
	well := time.NewTimer(failWindow)
	defer well.Stop()
	for {
		j, wait := d.next(time.Now())
		if j != nil {
			if err := d.judge(ctx, s, j); err != nil {
				return j, err
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.exited():
			return nil, errClosed
		case <-well.C:
			d.cfg.Degraded.End(ctx, time.Now())
		case <-d.wake:
		case <-time.After(wait):
		}
	}
}

// next takes the picture to send now, and returns in how long to look again.
func (d *Detector) next(now time.Time) (*job, time.Duration) {
	if wait := d.budget.wait(now); wait > 0 {
		return nil, wait
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	j, wait := d.queue.next(now, d.budget.interval(now, len(d.queue.episodes)))
	if wait != forever {
		wait = min(wait, pace) // the interval may shrink before it is over
	}
	return j, wait
}

// lacks logs that the sidecar does not decode a Camera's codec, once until
// the Camera has not been seen for a day.
func (d *Detector) lacks(c codec, camera string, now time.Time) {
	maps.DeleteFunc(d.told, func(_ string, seen time.Time) bool { return now.Sub(seen) >= 24*time.Hour })
	if _, ok := d.told[camera]; !ok {
		d.log.Warn("no object detection: this sidecar does not decode the camera's codec", "camera", camera, "codec", codecNames[c])
	}
	d.told[camera] = now
}

// judge has the sidecar look at one picture. One of a codec that it does not
// offer is not sent.
func (d *Detector) judge(ctx context.Context, s sidecar, j *job) error {
	if c := j.request.codec; !s.offers(c) {
		j.found <- false
		d.judged(j.episode, false)
		d.lacks(c, j.episode.Camera, time.Now())
		return nil
	}
	a, err := s.judge(j.request)
	if err != nil {
		return err
	}
	d.budget.request(time.Now(), d.used(s))
	found := a.best != nil && a.best.score >= d.cfg.Threshold
	j.found <- found
	d.judged(j.episode, a.refused == "")
	if a.refused != "" {
		level := slog.LevelDebug
		if a.refused == "bad_request" { // the Hive's own mistake, not the camera's
			level = slog.LevelError
		}
		d.log.Log(ctx, level, "no decision for a keyframe", "camera", j.episode.Camera, "code", a.refused, "text", a.message)
	}
	if found {
		d.cfg.Sink.Found(ctx, Decision{
			Camera: j.episode.Camera, Episode: j.episode.ID, At: j.at, Class: class, Score: a.best.score, Box: a.best.box,
			Picture: encodeCrop(a.best.rgb, a.best.width, a.best.height, maxPicture),
		})
	}
	return nil
}
