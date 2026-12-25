// Package source chooses what the Object detector looks at in a Camera's
// motion episodes (ADR-0025, decision 2): the keyframes of its analysed
// Stream, or, where they are known not to serve, the camera's own snapshot. It
// tries the snapshot before motion begins, so the choice itself waits for
// nobody, and it says why a Camera has neither.
//
// A snapshot leaves this package only to the detector. What is logged are
// the Camera and the kind of a failure, never the camera's URL.
package source

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/camhive/hive/internal/detect"
	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/onvif"
	"github.com/camhive/hive/internal/pull"
)

const (
	checkEvery = 10 * time.Second // whether a Camera needs its snapshot tried
	failLimit  = 3                // failures in a row, and a Camera has no snapshot
	firstRetry = time.Minute      // doubles with each trial that fails
	lastRetry  = time.Hour
)

// Ring is a Stream's keyframes; *pull.Ring is one.
type Ring interface {
	detect.Keyframes
	Codec() pull.Codec // "" before the camera connected
	Cadence() pull.Cadence
}

// Source is what the detector looks at in one episode: Keyframes or Snapshot,
// the other is nil.
type Source struct {
	Keyframes detect.Keyframes
	Snapshot  func(ctx context.Context) ([]byte, error)
	Stream    camera.Stream // the analysed one
}

// Options are what Sources works with; all but Logger are required.
type Options struct {
	Cameras interface {
		List(ctx context.Context) ([]camera.Camera, error)
		Get(ctx context.Context, id camera.ID) (camera.Camera, error)
	}
	// Keyframes are those of a Camera's analysed Stream, and which Stream that
	// is; false when it has none.
	Keyframes func(camera string) (Ring, camera.Stream, bool)
	Runs      func() bool                 // a detector runs now; without one no camera is asked
	Decodes   func(codec pull.Codec) bool // what it takes
	Logger    *slog.Logger
}

// fetcher gets a camera's current picture; *onvif.Snapshots does.
type fetcher interface {
	Fetch(ctx context.Context) ([]byte, error)
	Close()
}

// Sources knows the source of every Camera; Run keeps it up to date.
type Sources struct {
	o    Options
	log  *slog.Logger
	open func(c camera.Camera, profile string) fetcher
	wake chan struct{}
	wg   sync.WaitGroup

	mu     sync.Mutex
	trials map[string]*trial // by Camera
}

// New makes the Sources of a Hive.
func New(o Options) *Sources {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	s := &Sources{o: o, log: o.Logger, wake: make(chan struct{}, 1), trials: map[string]*trial{}}
	s.open = func(c camera.Camera, profile string) fetcher {
		return onvif.NewSnapshots(c.Source.Address, onvif.Credentials{Username: c.Credentials.Username, Password: c.Credentials.Password}, profile,
			func() bool { return s.digestOnly(c.ID) })
	}
	return s
}

// digestOnly reports a Camera that gets no password in clear: it has taken its
// login with Digest over RTSP (ADR-0017, decision 10), or nobody can say now.
func (s *Sources) digestOnly(id camera.ID) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := s.o.Cameras.Get(ctx, id)
	return err != nil || c.DigestLogin
}

// Notify says that a Camera was changed.
func (s *Sources) Notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run tries the snapshots of the Cameras that need one, until ctx ends.
func (s *Sources) Run(ctx context.Context) {
	defer s.wg.Wait()
	tick := time.NewTicker(checkEvery)
	defer tick.Stop()
	for {
		s.round(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.wake:
		}
	}
}

// round drops the trials that are over and starts those that are due.
func (s *Sources) round(ctx context.Context) {
	cams, err := s.o.Cameras.List(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Error("cameras for the object detector", "err", err)
		}
		return
	}
	s.forget(cams)
	for _, c := range cams {
		if _, stream, why := s.keyframes(string(c.ID)); why != "" && c.Enabled && s.o.Runs() {
			s.try(ctx, c, stream)
		}
	}
}

// forget drops the trials of Cameras that were changed or removed, whether or
// not they need a new one: an open episode must not go on asking the old
// address with the old login.
func (s *Sources) forget(cams []camera.Camera) {
	updated := map[string]time.Time{}
	for _, c := range cams {
		updated[string(c.ID)] = c.UpdatedAt
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, t := range s.trials {
		if at, ok := updated[id]; !ok || !at.Equal(t.updated) {
			t.close()
			delete(s.trials, id)
		}
	}
}

// Why a Camera's keyframes do not serve.
const (
	codecMissing = "codec"
	undecodable  = "keyframes_undecodable"
	sparse       = "keyframes_sparse"
	none         = "keyframes_none"
)

// keyframes are a Camera's, nil when it has none, and why they do not serve; ""
// as long as nothing is known against them.
func (s *Sources) keyframes(id string) (Ring, camera.Stream, string) {
	ring, stream, ok := s.o.Keyframes(id)
	if !ok {
		return nil, "", ""
	}
	if c := ring.Codec(); c != "" && !s.o.Decodes(c) {
		return ring, stream, codecMissing
	}
	return ring, stream, map[pull.CadenceState]string{
		pull.CadenceSparse: sparse, pull.CadenceNone: none, pull.CadenceUndecodable: undecodable,
	}[ring.Cadence().State]
}

// Of is the source for a motion episode of the Camera that begins now; false
// when it has none. It asks nobody.
func (s *Sources) Of(id string) (Source, bool) {
	ring, stream, why := s.keyframes(id)
	if ring == nil {
		return Source{}, false
	}
	if why == "" {
		return Source{Keyframes: ring, Stream: stream}, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.trials[id]
	if t == nil || !t.works {
		return Source{}, false
	}
	return Source{Stream: stream, Snapshot: func(ctx context.Context) ([]byte, error) { return s.look(ctx, t) }}, true
}

// View is what the Camera's page says of its source.
type View struct {
	Source           string  `json:"source"`                        // keyframes, snapshots or none
	Keyframes        string  `json:"keyframes,omitempty"`           // why they do not serve
	KeyframeInterval float64 `json:"keyframe_interval_s,omitempty"` // in seconds, when they come too seldom
	Snapshot         string  `json:"snapshot,omitempty"`            // why there is none
}

// View is nil as long as the source is not known.
func (s *Sources) View(id string) *View {
	ring, _, why := s.keyframes(id)
	if ring == nil {
		return nil
	}
	if why == "" {
		if ring.Cadence().State != pull.CadenceRegular {
			return nil
		}
		return &View{Source: "keyframes"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.trials[id]
	if t == nil || !t.works && t.problem == "" {
		return nil
	}
	v := &View{Source: "snapshots", Keyframes: why}
	if why == sparse {
		v.KeyframeInterval = ring.Cadence().Interval.Seconds()
	}
	if !t.works {
		v.Source, v.Snapshot = "none", t.problem
	}
	return v
}

var errNotNow = errors.New("the camera is not asked for a snapshot now")

// look fetches a picture for an episode. A camera whose snapshot has stopped
// working is left alone until a trial finds that it works again, and one that
// was changed since the episode began for the rest of it.
func (s *Sources) look(ctx context.Context, t *trial) ([]byte, error) {
	s.mu.Lock()
	works := t.works && s.trials[t.camera] == t
	s.mu.Unlock()
	if !works {
		return nil, errNotNow
	}
	return s.fetch(ctx, t)
}
