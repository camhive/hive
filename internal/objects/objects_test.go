package objects_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/detect"
	"github.com/camhive/hive/internal/detect/source"
	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/objects"
	"github.com/camhive/hive/internal/pull"
	"github.com/camhive/hive/internal/store"
)

// detector stands in for *detect.Detector: the test says what it finds.
type detector struct {
	sink      detect.Sink
	degraded  detect.Condition
	unwatched func(int64)

	mu     sync.Mutex
	ready  bool
	pauses bool
	closed bool
	began  []detect.Episode
	ended  []string
}

func (d *detector) Begin(e detect.Episode) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.began = append(d.began, e)
}
func (d *detector) End(camera string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ended = append(d.ended, camera)
}
func (d *detector) Ready() bool               { d.mu.Lock(); defer d.mu.Unlock(); return d.ready }
func (d *detector) Works() bool               { d.mu.Lock(); defer d.mu.Unlock(); return d.ready && !d.pauses }
func (d *detector) Decodes(c pull.Codec) bool { return c == pull.H264 }
func (d *detector) Close()                    { d.mu.Lock(); defer d.mu.Unlock(); d.closed = true }

type noFrames struct{}

func (noFrames) Serve(context.Context, time.Time, pull.Consumer) {}

// put is one picture the archive was given.
type put struct {
	camera, stream string
	at             time.Time
	event          int64
	jpeg           string
}

// told is a call of Options.Person or, without a person, of Unwatched.
type told struct{ person, motion store.Event }

// house is a Hive with its store, whose motion and detector the test plays.
type house struct {
	*objects.Watch
	t    *testing.T
	st   *store.Store
	log  bytes.Buffer
	stop func()

	mu        sync.Mutex
	allowed   bool
	refuse    error // of the detector's start
	starts    []*detector
	tries     int
	puts      []put
	told      []told
	putErr    error
	hang      chan struct{} // the archive disk answers once it is closed; nil: at once
	noRing    bool
	snapshot  func(context.Context) ([]byte, error) // the source, when set
	stream    string
	failStore error // of the next writes
}

// Begin, End and SetData are the store's, which can fail.
func (h *house) Begin(ctx context.Context, e store.Event) (int64, error) {
	if err := h.broken(); err != nil {
		return 0, err
	}
	return h.st.Events().Begin(ctx, e)
}

func (h *house) End(ctx context.Context, id int64, end time.Time) error {
	if err := h.broken(); err != nil {
		return err
	}
	return h.st.Events().End(ctx, id, end)
}

func (h *house) SetData(ctx context.Context, id int64, data json.RawMessage) error {
	if err := h.broken(); err != nil {
		return err
	}
	return h.st.Events().SetData(ctx, id, data)
}

func (h *house) broken() error { h.mu.Lock(); defer h.mu.Unlock(); return h.failStore }

func (h *house) set(f func()) { h.mu.Lock(); f(); h.mu.Unlock() }

// newHouse runs a Watch that is allowed to detect, until the test ends.
func newHouse(t *testing.T, change func(*house)) *house {
	t.Helper()
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	h := &house{t: t, st: st, allowed: true, stream: "sub"}
	if change != nil {
		change(h)
	}
	h.start()
	t.Cleanup(func() { h.stop(); _ = st.Close() })
	return h
}

// kind are the Hive's own Events of one kind.
func (h *house) kind(kind string) []store.Event {
	h.t.Helper()
	all, err := h.st.Events().Range(context.Background(), "", time.Now().Add(-24*time.Hour), time.Now().Add(time.Hour))
	if err != nil {
		h.t.Fatal(err)
	}
	return slices.DeleteFunc(all, func(e store.Event) bool { return e.Kind != kind })
}

func (h *house) start() {
	h.Watch = objects.New(objects.Options{
		Events: h,
		Source: func(string) (source.Source, bool) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.snapshot != nil {
				return source.Source{Snapshot: h.snapshot, Stream: camera.Stream(h.stream)}, true
			}
			return source.Source{Keyframes: noFrames{}, Stream: camera.Stream(h.stream)}, !h.noRing
		},
		Allowed:   func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.allowed },
		Person:    func(e, motion store.Event) { h.set(func() { h.told = append(h.told, told{e, motion}) }) },
		Unwatched: func(motion store.Event) { h.set(func() { h.told = append(h.told, told{motion: motion}) }) },
		Start: func(cfg detect.Config) (objects.Detector, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.tries++
			if h.refuse != nil {
				return nil, h.refuse
			}
			d := &detector{sink: cfg.Sink, degraded: cfg.Degraded, unwatched: cfg.Unwatched, ready: true}
			h.starts = append(h.starts, d)
			return d, nil
		},
		Thumbnail: func(_ context.Context, camera, stream string, at time.Time, event int64, jpeg []byte) error {
			h.mu.Lock()
			hang, err := h.hang, h.putErr
			h.mu.Unlock()
			if hang != nil {
				<-hang
			}
			if err != nil {
				return err
			}
			h.set(func() { h.puts = append(h.puts, put{camera, stream, at, event, string(jpeg)}) })
			return nil
		},
		Logger: slog.New(slog.NewTextHandler(&h.log, nil)),
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.Run(ctx); close(done) }()
	h.stop = func() { cancel(); <-done }
	synctest.Wait()
}

// detector is the one that runs now.
func (h *house) detector() *detector {
	h.t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.starts) == 0 {
		h.t.Fatal("no detector was started")
	}
	return h.starts[len(h.starts)-1]
}

// motion begins an episode on the camera and returns its Event.
func (h *house) motion(camera string) store.Event {
	h.t.Helper()
	e := store.Event{Camera: camera, Kind: "motion", At: time.Now().UTC()}
	id, err := h.st.Events().Begin(context.Background(), e)
	if err != nil {
		h.t.Fatal(err)
	}
	e.ID = id
	h.Observe(e, h.Watches(camera))
	return e
}

// still ends the episode at its last activity, end.
func (h *house) still(e store.Event, end time.Time) {
	h.t.Helper()
	if err := h.st.Events().End(context.Background(), e.ID, end); err != nil {
		h.t.Fatal(err)
	}
	e.End = end.UTC()
	h.Observe(e, false)
	synctest.Wait()
}

// found has the detector find a person at the time at.
func (h *house) found(e store.Event, at time.Time, score float64, picture string) {
	h.t.Helper()
	d := detect.Decision{Camera: e.Camera, Episode: e.ID, At: at, Class: "person", Score: score, Box: detect.Box{Left: score / 10, Top: 0.2, Right: 0.3, Bottom: 0.9}}
	if picture != "" {
		d.Picture = []byte(picture)
	}
	h.detector().sink.Found(context.Background(), d)
	synctest.Wait()
}

type person struct {
	store.Event
	data struct {
		Episode    int64
		Class      string
		Confidence float64
		Box        []float64
	}
}

// persons are the object.person Events of the store.
func (h *house) persons(camera string) []person {
	h.t.Helper()
	now := time.Now()
	rows, err := h.st.Events().Range(context.Background(), camera, now.Add(-100*time.Hour), now.Add(time.Hour))
	if err != nil {
		h.t.Fatal(err)
	}
	var out []person
	for _, r := range rows {
		if r.Kind == objects.KindPerson {
			p := person{Event: r}
			if err := json.Unmarshal(r.Data, &p.data); err != nil {
				h.t.Fatal(err)
			}
			out = append(out, p)
		}
	}
	return out
}

func (h *house) onePerson(camera string) person {
	h.t.Helper()
	all := h.persons(camera)
	if len(all) != 1 {
		h.t.Fatalf("%d object.person events, want 1: %+v", len(all), all)
	}
	return all[0]
}

func pictures(puts []put) []string {
	out := make([]string, 0, len(puts))
	for _, p := range puts {
		out = append(out, p.jpeg)
	}
	return out
}

// pass lets time pass and everything that is due then happen.
func pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// near: the store keeps times to a precision of its own.
func near(a, b time.Time) bool { return a.Sub(b).Abs() < 2*time.Millisecond }

// ADR-0025 decision 4: several Decisions of an episode are one Event, from
// the first keyframe with a person to the end of the episode, with the best
// score, its box and its picture.
func TestAnEpisodeWithAPersonIsOneEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, nil)
		m := h.motion("gate")
		if b := h.detector().began; len(b) != 1 || b[0].ID != m.ID || b[0].Camera != "gate" || !b[0].Start.Equal(m.At) || b[0].Keyframes == nil || b[0].Full {
			t.Fatalf("the detector was given %+v", b)
		}
		first := m.At.Add(-time.Second) // a keyframe kept from before the motion
		h.found(m, first, 0.6, "first")
		p := h.onePerson("gate")
		if !near(p.At, first) || !p.End.IsZero() || p.data.Episode != m.ID || p.data.Class != "person" || p.data.Confidence != 0.6 || !slices.Equal(p.data.Box, []float64{0.06, 0.2, 0.3, 0.9}) {
			t.Fatalf("after the first: %+v %+v", p.Event, p.data)
		}
		pass(3 * time.Second)
		h.found(m, time.Now(), 0.9, "best")
		best := time.Now()
		pass(3 * time.Second)
		h.found(m, time.Now(), 0.7, "worse")
		h.found(m, time.Now(), 0.9, "as good") // the first of two equals stays
		end := time.Now()
		pass(10 * time.Second)
		h.still(m, end)

		p = h.onePerson("gate")
		if !near(p.At, first) || !near(p.End, end) || p.data.Confidence != 0.9 || p.data.Box[0] != 0.09 || p.data.Episode != m.ID {
			t.Fatalf("in the end: %+v %+v", p.Event, p.data)
		}
		if got := pictures(h.puts); !slices.Equal(got, []string{"first", "best"}) {
			t.Fatalf("pictures %v", got)
		}
		if last := h.puts[1]; last.camera != "gate" || last.stream != "sub" || last.event != p.ID || !last.at.Equal(best) {
			t.Fatalf("the best picture was stored as %+v", last)
		}
		if got := h.detector().ended; !slices.Equal(got, []string{"gate"}) {
			t.Fatalf("the detector was told the end of %v", got)
		}
	})
}

func TestEpisodesAndCamerasAreApart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, nil)
		gate, yard := h.motion("gate"), h.motion("yard")
		h.found(yard, time.Now(), 0.8, "")
		h.still(gate, time.Now())
		h.still(yard, time.Now())
		if got := h.persons("gate"); len(got) != 0 {
			t.Fatalf("nobody was at the gate: %+v", got)
		}
		if p := h.onePerson("yard"); p.data.Episode != yard.ID {
			t.Fatalf("yard: %+v", p.data)
		}
		pass(time.Minute)
		again := h.motion("yard")
		h.found(again, time.Now(), 0.5, "")
		h.still(again, time.Now())
		if got := h.persons("yard"); len(got) != 2 || got[1].data.Episode != again.ID || got[1].data.Confidence != 0.5 {
			t.Fatalf("a second episode is a second event: %+v", got)
		}
	})
}

// The answer to a keyframe that was in flight when the episode ended still
// counts for it, as the first of the episode or as a better one.
func TestALateDecisionCountsForItsEpisode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, nil)
		m := h.motion("gate")
		seen := time.Now()
		pass(5 * time.Second)
		end := time.Now()
		h.still(m, end)
		next := h.motion("gate") // motion begins again at once
		h.found(m, seen, 0.6, "late")
		p := h.onePerson("gate")
		if p.data.Episode != m.ID || !near(p.At, seen) || !near(p.End, end) || p.data.Confidence != 0.6 {
			t.Fatalf("a first person after the end: %+v %+v", p.Event, p.data)
		}
		h.found(m, seen.Add(time.Second), 0.8, "later")
		if p := h.onePerson("gate"); p.data.Confidence != 0.8 || !near(p.End, end) || !near(p.At, seen) {
			t.Fatalf("a better one after the end: %+v %+v", p.Event, p.data)
		}
		if got := pictures(h.puts); !slices.Equal(got, []string{"late", "later"}) {
			t.Fatalf("pictures %v", got)
		}
		h.still(next, time.Now())
	})
}

// An episode is kept in memory for a minute after its end, no longer.
func TestAnEpisodeIsForgottenAMinuteAfterItsEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, nil)
		m := h.motion("gate")
		h.found(m, time.Now(), 0.6, "")
		h.still(m, time.Now())
		pass(50 * time.Second)
		h.found(m, time.Now(), 0.7, "")
		pass(time.Minute)
		h.found(m, time.Now(), 0.9, "")
		if p := h.onePerson("gate"); p.data.Confidence != 0.7 {
			t.Fatalf("confidence %v, want the 0.7 of the first minute", p.data.Confidence)
		}
	})
}

// Motion ends at its last activity, some seconds before the hub knows. A
// person first seen in that time must not give an Event that ends before it
// begins.
func TestAPersonAfterTheLastActivityGivesAnEventOfAnInstant(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, nil)
		m := h.motion("gate")
		last := time.Now()
		pass(5 * time.Second)
		seen := time.Now()
		h.found(m, seen, 0.6, "")
		h.still(m, last)
		if p := h.onePerson("gate"); !near(p.At, seen) || !p.End.Equal(p.At) {
			t.Fatalf("%v to %v, want both %v", p.At, p.End, seen)
		}
	})
}

// A picture that cannot be stored is no error for the Event, and whatever
// picture there is stays until a better one is stored.
func TestAMissingPictureIsNoErrorForTheEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, func(h *house) { h.putErr = archive.ErrNoFootage })
		m := h.motion("gate")
		h.found(m, time.Now(), 0.8, "no footage")
		h.set(func() { h.putErr = errors.New("no space left on device") })
		h.found(m, time.Now(), 0.81, "disk full")
		h.set(func() { h.putErr = nil })
		h.found(m, time.Now(), 0.9, "") // it did not fit
		h.found(m, time.Now(), 0.6, "some")
		h.found(m, time.Now(), 0.5, "worse")
		h.found(m, time.Now(), 0.7, "better")
		h.still(m, time.Now())
		if p := h.onePerson("gate"); p.data.Confidence != 0.9 || p.End.IsZero() {
			t.Fatalf("event %+v %+v", p.Event, p.data)
		}
		if got := pictures(h.puts); !slices.Equal(got, []string{"some", "better"}) {
			t.Fatalf("pictures %v", got)
		}
	})
}

// An Event that stays without a picture is one warning in the log, however
// many Decisions failed, when no better picture can come any more; it says
// when the person was seen and why there is none (issue 268). The archive's
// reason wins over a Decision that had no picture.
func TestAnEventWithoutAPictureSaysWhy(t *testing.T) {
	noFootage := fmt.Errorf("%w: the last recording before 18:40:00 ends at 18:30:00", archive.ErrNoFootage)
	diskFull := errors.New("no space left on device")
	for _, c := range []struct {
		name     string
		putErr   error
		pictures []string // of the Decisions, 3 s apart
		reason   string   // empty: no warning
	}{
		{"no footage of its time", noFootage, []string{"1", "2", "3", "4", "5"}, "ends at 18:30:00"},
		{"a disk that takes none", diskFull, []string{"1", "2", "3", "4", "5"}, "no space left"},
		{"the detector gave none", nil, []string{"", ""}, "the detector gave no picture"},
		{"no footage, then no picture", noFootage, []string{"1", ""}, "ends at 18:30:00"},
		{"no picture, then no footage", noFootage, []string{"", "2"}, "ends at 18:30:00"},
		{"stored", nil, []string{"1", ""}, ""},
	} {
		for _, stopped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, stopped %v", c.name, stopped), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h := newHouse(t, func(h *house) { h.putErr = c.putErr })
					h.motion("yard") // nobody in it
					pass(time.Second)
					m := h.motion("gate")
					seen := time.Now()
					for n, picture := range c.pictures {
						h.found(m, time.Now(), 0.5+float64(n)/20, picture)
						pass(3 * time.Second)
					}
					if strings.Contains(h.log.String(), "level=WARN") {
						t.Fatalf("a better picture may still come:\n%s", &h.log)
					}
					if stopped {
						h.stop()
					} else {
						h.still(m, time.Now())
						pass(5 * time.Minute)
					}
					var lines []string
					for line := range strings.Lines(h.log.String()) {
						if strings.Contains(line, "level=WARN") {
							lines = append(lines, line)
						}
					}
					if c.reason == "" {
						if len(lines) != 0 {
							t.Fatalf("it has a picture: %q", lines)
						}
						return
					}
					if len(lines) != 1 {
						t.Fatalf("%d warnings, want 1:\n%s", len(lines), &h.log)
					}
					for _, want := range []string{"a person without a picture", "camera=gate", fmt.Sprintf("event=%d", h.onePerson("gate").ID), " at=" + seen.Format("2006-01-02T15:04:05.000Z07:00"), c.reason} {
						if !strings.Contains(lines[0], want) {
							t.Errorf("no %q in %s", want, lines[0])
						}
					}
				})
			})
		}
	}
}

// After a crash in the middle of an episode the Event is closed as every
// other that lasts (store.Events.CloseOpen), and the next run starts afresh.
func TestARestartLeavesNoEventOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, nil)
		m := h.motion("gate")
		h.found(m, time.Now(), 0.6, "")
		if p := h.onePerson("gate"); !p.End.IsZero() {
			t.Fatalf("the episode goes on: %+v", p.Event)
		}
		h.stop() // without the motion's end: the hive crashed
		if _, err := h.st.Events().CloseOpen(context.Background(), "storage.low"); err != nil {
			t.Fatal(err)
		}
		h.start()
		if p := h.onePerson("gate"); !p.End.Equal(p.At) {
			t.Fatalf("after the restart: %+v", p.Event)
		}
		again := h.motion("gate")
		h.found(again, time.Now(), 0.7, "")
		h.still(again, time.Now())
		if got := h.persons("gate"); len(got) != 2 || got[0].data.Episode != m.ID || got[1].data.Episode != again.ID || got[1].End.IsZero() {
			t.Fatalf("%+v", got)
		}
	})
}

// On a clean stop the motion hub ends its episodes first; Run returns only
// once that is written, because the store closes next.
func TestACleanStopWritesWhatWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, nil)
		m := h.motion("gate")
		h.found(m, time.Now(), 0.6, "")
		m.End = time.Now().Add(-time.Millisecond)
		h.Observe(m, false)
		h.stop()
		if p := h.onePerson("gate"); p.End.IsZero() {
			t.Fatalf("still open: %+v", p.Event)
		}
		if !h.detector().closed {
			t.Fatal("the detector still runs")
		}
	})
}

// The licence decides whether the detector runs, without a restart. Motion
// goes on either way, and what was found ends with its episode.
func TestTheLicenceStartsAndStopsDetection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, func(h *house) { h.allowed = false })
		if h.tries != 0 || h.Ready() {
			t.Fatal("a detector without the licence")
		}
		h.still(h.motion("gate"), time.Now())
		h.set(func() { h.allowed = true })
		pass(10 * time.Second)
		if h.tries != 1 || !h.Ready() {
			t.Fatalf("%d starts once the licence allows it; ready = %v", h.tries, h.Ready())
		}
		m := h.motion("gate")
		h.found(m, time.Now(), 0.6, "")
		before := h.detector()
		before.degraded.Begin(context.Background(), time.Now(), detect.Degradation{Reason: "crash"})

		h.set(func() { h.allowed = false }) // in the middle of the episode
		pass(10 * time.Second)
		if !before.closed {
			t.Fatal("the detector runs without the licence")
		}
		if !h.Ready() {
			t.Fatal("the capability is about what the hive can do, not about the licence")
		}
		if e, open, err := h.st.Events().Open(context.Background(), "", detect.KindDegraded); open || err != nil {
			t.Fatalf("nothing is degraded that does not run: %+v %v", e, err)
		}
		if p := h.onePerson("gate"); !p.End.IsZero() {
			t.Fatalf("the motion goes on, and the event ended: %+v", p.Event)
		}
		h.still(m, time.Now())
		if p := h.onePerson("gate"); p.End.IsZero() {
			t.Fatal("the event outlasts its episode")
		}
		h.still(h.motion("gate"), time.Now())
		if len(before.began) != 1 || h.tries != 1 {
			t.Fatalf("without the licence: %d episodes, %d starts", len(before.began), h.tries)
		}

		h.set(func() { h.allowed = true })
		pass(10 * time.Second)
		m = h.motion("gate")
		h.found(m, time.Now(), 0.7, "")
		h.still(m, time.Now())
		if h.tries != 2 || len(h.persons("gate")) != 2 {
			t.Fatalf("with it again: %d starts, %+v", h.tries, h.persons("gate"))
		}
	})
}

// Where the detector cannot run (root without its user, Windows) the Hive
// says so once and goes on without.
func TestARefusedDetectorIsLoggedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, func(h *house) { h.refuse = fmt.Errorf("start: %w", detect.ErrNoUser) })
		pass(time.Hour)
		h.still(h.motion("gate"), time.Now())
		if h.tries != 1 || h.Ready() {
			t.Fatalf("%d tries, ready = %v", h.tries, h.Ready())
		}
		if n := strings.Count(h.log.String(), detect.ErrNoUser.Error()); n != 1 {
			t.Fatalf("logged %d times:\n%s", n, &h.log)
		}
		if strings.Contains(h.log.String(), "level=WARN") {
			t.Errorf("a hive that no package gave the dedicated user is as expected, not worth a warning:\n%s", &h.log)
		}
		if e := h.kind(detect.KindDegraded); len(e) != 0 {
			t.Errorf("nothing was there that could degrade: %+v", e)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, func(h *house) { h.refuse = detect.ErrUser })
		if !strings.Contains(h.log.String(), "level=WARN") {
			t.Errorf("any other refusal is worth a warning:\n%s", &h.log)
		}
	})
}

// A user that is not for the sidecar alone is the owner's to put right, so it
// is a Hive event too; it ends with the Hive, whose next start looks again.
func TestARefusedUserDegradesDetection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, func(h *house) { h.refuse = fmt.Errorf("%w: it has a shell", detect.ErrUserRefused) })
		pass(time.Hour)
		e := h.kind(detect.KindDegraded)
		if h.tries != 1 || len(e) != 1 || string(e[0].Data) != `{"reason":"user_refused"}` || !e[0].End.IsZero() {
			t.Fatalf("%d tries, %+v", h.tries, e)
		}
		h.stop()
		if e := h.kind(detect.KindDegraded); len(e) != 1 || e[0].End.IsZero() {
			t.Fatalf("after the stop: %+v", e)
		}
	})
}

// The capability waits for a sidecar that passed its start.
func TestReadyWaitsForTheSidecar(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, nil)
		d := h.detector()
		d.mu.Lock()
		d.ready = false
		d.mu.Unlock()
		if h.Ready() {
			t.Fatal("ready with a sidecar that is still loading")
		}
		d.mu.Lock()
		d.ready = true
		d.mu.Unlock()
		if !h.Ready() {
			t.Fatal("not ready")
		}
	})
}

// A Camera whose analysed Stream keeps no keyframes is left to motion; one
// that is analysed on its main stream may send larger pictures.
func TestTheAnalysedStreamDecides(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, func(h *house) { h.noRing = true })
		h.still(h.motion("gate"), time.Now())
		if n := len(h.detector().began); n != 0 {
			t.Fatalf("%d episodes without keyframes", n)
		}
		h.set(func() { h.noRing, h.stream = false, "main" })
		m := h.motion("gate")
		h.found(m, time.Now(), 0.6, "p")
		if b := h.detector().began; len(b) != 1 || !b[0].Full {
			t.Fatalf("%+v", b)
		}
		if h.puts[0].stream != "main" {
			t.Fatalf("stored beside %s", h.puts[0].stream)
		}
	})
}

// The motion hub and the detector never wait for the archive disk: Observe
// returns at once, Found with its context, and a stop after a few seconds.
func TestNobodyWaitsForAHungDisk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hang := make(chan struct{})
		h := newHouse(t, func(h *house) { h.hang = hang })
		m := h.motion("gate")
		began := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		h.detector().sink.Found(ctx, detect.Decision{Camera: "gate", Episode: m.ID, At: time.Now(), Class: "person", Score: 0.6, Picture: []byte("p")})
		if d := time.Since(began); d != time.Second {
			t.Fatalf("Found returned after %v, its context ended after 1s", d)
		}
		h.still(m, time.Now())
		h.still(h.motion("yard"), time.Now())
		if d := time.Since(began); d != time.Second {
			t.Fatalf("Observe waited %v", d-time.Second)
		}
		h.stop()
		if d := time.Since(began); d > 10*time.Second {
			t.Fatalf("the stop took %v", d)
		}
		close(hang)
		synctest.Wait()
	})
}

// A write the store refused is made good, without another Decision.
// The best picture waits for its Event when the store fails, also past the
// end of the episode.
func TestAPictureWaitsForItsEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, func(h *house) { h.failStore = errors.New("database is locked") })
		m := h.motion("gate")
		h.found(m, time.Now(), 0.6, "first")
		pass(3 * time.Second)
		best := time.Now()
		h.found(m, best, 0.9, "best")
		pass(3 * time.Second)
		h.found(m, time.Now(), 0.7, "worse")
		h.still(m, time.Now())
		if len(h.puts) != 0 {
			t.Fatalf("pictures of no Event: %+v", h.puts)
		}
		h.set(func() { h.failStore = nil })
		pass(time.Minute)
		p := h.onePerson("gate")
		if want := (put{"gate", "sub", best, p.ID, "best"}); len(h.puts) != 1 || h.puts[0] != want {
			t.Fatalf("stored %+v, want only %+v", h.puts, want)
		}
	})
}

func TestAFailedWriteIsRepeated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, nil)
		locked := errors.New("database is locked")
		m := h.motion("gate")
		seen := time.Now()
		h.set(func() { h.failStore = locked })
		h.found(m, seen, 0.6, "")
		pass(3 * time.Second)
		h.found(m, time.Now(), 0.8, "")
		if got := h.persons("gate"); len(got) != 0 {
			t.Fatalf("%+v", got)
		}
		h.set(func() { h.failStore = nil })
		pass(time.Minute)
		if p := h.onePerson("gate"); !near(p.At, seen) || p.data.Confidence != 0.8 {
			t.Fatalf("made good: %+v %+v", p.Event, p.data)
		}
		end := time.Now()
		h.set(func() { h.failStore = locked })
		h.still(m, end)
		pass(time.Hour)
		if p := h.onePerson("gate"); !p.End.IsZero() {
			t.Fatalf("%+v", p.Event)
		}
		h.set(func() { h.failStore = nil })
		pass(time.Minute)
		if p := h.onePerson("gate"); !near(p.End, end) {
			t.Fatalf("the end was not made good: %+v", p.Event)
		}
	})
}

// ADR-0025, decision 2: an episode of a Camera whose keyframes do not serve
// is judged from its snapshots, and its Event stands on the analysed Stream.
func TestAnEpisodeIsJudgedFromTheSourceItsCameraHas(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, func(h *house) {
			h.noRing = true
			h.snapshot = func(context.Context) ([]byte, error) { return []byte("now"), nil }
		})
		m := h.motion("gate")
		b := h.detector().began
		if len(b) != 1 || b[0].ID != m.ID || b[0].Keyframes != nil || b[0].Snapshot == nil {
			t.Fatalf("the detector was given %+v", b)
		}
		if p, err := b[0].Snapshot(t.Context()); string(p) != "now" || err != nil {
			t.Errorf("snapshot %q, %v", p, err)
		}
		h.found(m, time.Now(), 0.6, "person")
		if len(h.puts) != 1 || h.puts[0].stream != "sub" {
			t.Errorf("pictures %+v", h.puts)
		}
	})
}

// What Sources asks: a codec counts as missing only when a detector says so.
func TestRunsAndDecodesAreTheDetectors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, nil)
		if !h.Runs() || !h.Decodes(pull.H264) || h.Decodes(pull.H265) {
			t.Errorf("runs %v, h264 %v, h265 %v", h.Runs(), h.Decodes(pull.H264), h.Decodes(pull.H265))
		}
		h.detector().pauses = true
		if h.Runs() {
			t.Error("runs in a pause")
		}
		h.set(func() { h.allowed = false })
		pass(10 * time.Second)
		if h.Runs() || !h.Decodes(pull.H265) {
			t.Errorf("without a detector: runs %v, h265 %v", h.Runs(), h.Decodes(pull.H265))
		}
	})
}
