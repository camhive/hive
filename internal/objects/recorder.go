package objects

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/camhive/hive/internal/detect"
	"github.com/camhive/hive/internal/store"
)

const (
	// keepEnded is how long an episode is remembered after its end, for the
	// answer to the keyframe that was in flight then (2 s at most) and for a
	// write that failed.
	keepEnded = time.Minute
	settleIn  = 10 * time.Second // between two tries of a failed write
	writeIn   = 5 * time.Second  // for one write to the store
	stopIn    = 5 * time.Second  // for all that waits at the end
)

var errNoPicture = errors.New("the detector gave no picture")

// eventData is the data of an Object event.
type eventData struct {
	Episode    int64      `json:"episode"` // the motion Event
	Class      string     `json:"class"`
	Confidence float64    `json:"confidence"` // the highest score seen
	Box        [4]float64 `json:"box"`        // of that score: left, top, right, bottom
}

// episode is a motion episode, what was found in it, and how much of that is
// written.
type episode struct {
	motion  store.Event // as it began
	stream  string
	watched bool // promised to be looked at, and not taken back
	ended   bool
	end     time.Time // of the motion: its last activity
	forget  time.Time // once ended

	since time.Time // the first keyframe with a person; zero: none yet
	best  eventData

	id       int64     // of the Event; 0: not written
	written  eventData // as the store has it
	closed   bool      // its end is written
	pictured float64   // the score of the stored thumbnail; 0: none
	lost     error     // why there is no thumbnail: the archive's last reason, else errNoPicture

	waiting detect.Decision // the best with a picture since then, until the Event has its id
}

// recorder is the detector's Sink. All that it knows of the episodes belongs
// to the goroutine of run, which alone writes to the disk; the others leave
// it messages in the order things happened, and only Found waits.
type recorder struct {
	o        Options
	log      *slog.Logger
	episodes map[int64]*episode // run's own: by the motion Event's id

	mu       sync.Mutex
	messages []func()
	wake     chan struct{}
	stopping chan struct{}
	stopped  chan struct{}
}

func newRecorder(o Options) *recorder {
	return &recorder{o: o, log: o.Logger, episodes: map[int64]*episode{}, wake: make(chan struct{}, 1), stopping: make(chan struct{}), stopped: make(chan struct{})}
}

// tell leaves a message for run. They are bounded by what the detector and
// the motion hub do: one Decision at a time and three for an episode.
func (r *recorder) tell(message func()) {
	r.mu.Lock()
	r.messages = append(r.messages, message)
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *recorder) take() []func() {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.messages
	r.messages = nil
	return m
}

func (r *recorder) run() {
	defer close(r.stopped)
	tick := time.NewTicker(settleIn)
	defer tick.Stop()
	for last := false; !last; {
		select {
		case <-r.wake:
		case now := <-tick.C:
			r.settle(now)
		case <-r.stopping:
			last = true
		}
		for _, message := range r.take() {
			message()
		}
	}
	for _, e := range r.episodes {
		r.unpictured(e)
	}
}

// stop ends run once what waits is written, or leaves it behind after stopIn.
func (r *recorder) stop() {
	close(r.stopping)
	select {
	case <-r.stopped:
	case <-time.After(stopIn):
		r.log.Warn("object events: the disk does not answer; not waiting for it")
	}
}

// settle repeats failed writes and forgets the episodes that are over.
func (r *recorder) settle(now time.Time) {
	for _, e := range r.episodes {
		r.save(e)
	}
	maps.DeleteFunc(r.episodes, func(_ int64, e *episode) bool {
		over := e.ended && e.settled() && now.After(e.forget)
		if over {
			r.unpictured(e)
		}
		return over
	})
}

// unpictured tells of an Event that has no thumbnail, once none can come any
// more: the owner sees a person without a picture, and only the log can say
// why.
func (r *recorder) unpictured(e *episode) {
	if e.id != 0 && e.pictured == 0 {
		r.log.Warn("a person without a picture", "camera", e.motion.Camera, "event", e.id, "at", e.since, "err", e.lost)
	}
}

func (r *recorder) began(motion store.Event, stream string, watched bool) {
	r.tell(func() { r.episodes[motion.ID] = &episode{motion: motion, stream: stream, watched: watched} })
}

// unwatched takes back the promise that an episode is looked at. One with a
// person was looked at well enough.
func (r *recorder) unwatched(id int64) {
	r.tell(func() {
		if e, ok := r.episodes[id]; ok && e.watched && e.since.IsZero() {
			e.watched = false
			r.o.Unwatched(e.motion)
		}
	})
}

func (r *recorder) ended(motion store.Event) {
	r.tell(func() {
		if e, ok := r.episodes[motion.ID]; ok {
			e.ended, e.end, e.forget = true, motion.End, time.Now().Add(keepEnded)
			r.save(e)
		}
	})
}

// Found takes a Decision. It waits until it is on the disk, so that at most
// one picture waits here, or until ctx ends.
func (r *recorder) Found(ctx context.Context, d detect.Decision) {
	done := make(chan struct{})
	r.tell(func() { defer close(done); r.found(d) })
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (r *recorder) found(d detect.Decision) {
	e, ok := r.episodes[d.Episode]
	if !ok {
		r.log.Warn("a person in an episode that is long over", "camera", d.Camera, "episode", d.Episode)
		return
	}
	if e.since.IsZero() {
		e.since = d.At
	}
	if d.Score > e.best.Confidence {
		e.best = eventData{Episode: d.Episode, Class: d.Class, Confidence: d.Score, Box: [4]float64{d.Box.Left, d.Box.Top, d.Box.Right, d.Box.Bottom}}
	}
	switch {
	case len(d.Picture) > 0 && d.Score > max(e.pictured, e.waiting.Score):
		e.waiting = d
	case len(d.Picture) == 0 && e.lost == nil:
		e.lost = errNoPicture
	}
	r.save(e)
}

// settled: the store has the Event as it is known here.
func (e *episode) settled() bool {
	return e.since.IsZero() || e.written == e.best && e.closed == e.ended
}

// save brings the store, then the archive, to what is known of the episode;
// what the store does not take is left for the next call.
func (r *recorder) save(e *episode) {
	if !e.settled() {
		ctx, cancel := context.WithTimeout(context.Background(), writeIn)
		defer cancel()
		if err := r.write(ctx, e); err != nil {
			r.log.Error("store event", "kind", KindPerson, "camera", e.motion.Camera, "err", err)
		}
	}
	r.picture(e)
}

func (r *recorder) write(ctx context.Context, e *episode) error {
	if e.written != e.best {
		if err := r.writeBest(ctx, e); err != nil {
			return err
		}
	}
	if !e.ended || e.closed {
		return nil
	}
	// The motion ended with its last activity, and a person may have been
	// seen only after it.
	end := e.end
	if end.Before(e.since) {
		end = e.since
	}
	if err := r.o.Events.End(ctx, e.id, end.UTC()); err != nil {
		return err
	}
	e.closed = true
	return nil
}

// writeBest begins the Event, or gives the one there is better data.
func (r *recorder) writeBest(ctx context.Context, e *episode) (err error) {
	data, err := json.Marshal(e.best)
	if err != nil {
		return err
	}
	if e.id != 0 {
		err = r.o.Events.SetData(ctx, e.id, data)
	} else {
		person := store.Event{Camera: e.motion.Camera, Kind: KindPerson, At: e.since.UTC()}
		begun := person
		begun.Data = data
		if e.id, err = r.o.Events.Begin(ctx, begun); err == nil {
			person.ID = e.id
			r.o.Person(person, e.motion)
		}
	}
	if err == nil {
		e.written = e.best
	}
	return err
}

// picture stores the waiting picture as the Event's thumbnail, once there is
// an Event. One that the archive does not take is given up: a better one may
// follow, and unpictured tells if none did.
func (r *recorder) picture(e *episode) {
	d := e.waiting
	if e.id == 0 || len(d.Picture) == 0 {
		return
	}
	e.waiting = detect.Decision{}
	err := r.o.Thumbnail(context.Background(), e.motion.Camera, e.stream, d.At, e.id, d.Picture)
	if err == nil {
		e.pictured = d.Score
		return
	}
	e.lost = err
	r.log.Debug("no thumbnail", "camera", e.motion.Camera, "event", e.id, "err", err)
}
