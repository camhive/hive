package ingest_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/camhive/hive/internal/ingest"
	"github.com/camhive/hive/internal/video"
)

// The real engine is all that the loop looks for.
var _ interface {
	ingest.Asked
	ingest.Taking
	ingest.Supervised
} = (*video.MediaMTX)(nil)

// takingEngine answers the loop's question at once and says what it does with each
// source, as MediaMTX does.
type takingEngine struct {
	*askedEngine
	addHangs func(key string) bool         // adding it runs into its limit
	uptake   func(key string) video.Uptake // of a source that it has
	removing error                         // RemoveSource fails with it
	failed   map[string]video.SourceUptake // sources that it did not add
	removed  []string
	look     time.Duration // how long the next look at the uptakes takes
}

func keyOf(cam video.CameraID, s video.Stream) string { return string(cam) + "/" + string(s) }

func (e *takingEngine) Start(ctx context.Context) error {
	e.mu.Lock()
	e.failed = map[string]video.SourceUptake{}
	e.mu.Unlock()
	return e.askedEngine.Start(ctx)
}

func (e *takingEngine) AddSource(ctx context.Context, s video.Source) error {
	key := keyOf(s.Camera, s.Stream)
	e.mu.Lock()
	hangs := e.addHangs != nil && e.addHangs(key)
	delete(e.failed, key)
	if hangs {
		e.failed[key] = video.SourceUptake{Camera: s.Camera, Stream: s.Stream, Uptake: video.Refused}
	}
	e.mu.Unlock()
	if hangs {
		return after(5*time.Second, errors.New("deadline exceeded"))(ctx)
	}
	return e.askedEngine.AddSource(ctx, s)
}

func (e *takingEngine) RemoveSource(ctx context.Context, c video.CameraID, s video.Stream) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.removed = append(e.removed, keyOf(c, s))
	delete(e.failed, keyOf(c, s))
	if e.removing != nil {
		return e.removing
	}
	return e.fakeEngine.RemoveSource(ctx, c, s)
}

func (e *takingEngine) Uptakes() []video.SourceUptake {
	e.mu.Lock()
	look := e.look
	e.look = 0
	e.mu.Unlock()
	time.Sleep(look) // without the lock: who waits for that keeps the fake clock from moving
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]video.SourceUptake, 0, len(e.keys())+len(e.failed))
	for _, key := range e.keys() {
		cam, stream, _ := strings.Cut(key, "/")
		out = append(out, video.SourceUptake{Camera: video.CameraID(cam), Stream: video.Stream(stream), Uptake: e.uptake(key)})
	}
	for _, f := range e.failed {
		out = append(out, f)
	}
	return out
}

func (e *takingEngine) change(f func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f()
}

func (e *takingEngine) removals(key string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(slices.DeleteFunc(slices.Clone(e.removed), func(k string) bool { return k != key }))
}

func always(u video.Uptake) func(string) video.Uptake { return func(string) video.Uptake { return u } }

func every(string) bool { return true }

// oneRefused is an engine that refuses the first source it is asked about while when says
// so, and says rest of the others; name is that source.
func oneRefused(name *string, rest video.Uptake, when func() bool) func(string) video.Uptake {
	return func(key string) video.Uptake {
		if *name == "" {
			*name = key
		}
		switch {
		case key != *name:
			return rest
		case when():
			return video.Refused
		}
		return video.Taken
	}
}

// watchTaking runs a loop over an engine that set prepared before its first start.
func watchTaking(t *testing.T, cams int, set func(*takingEngine)) (*watched, *takingEngine) {
	t.Helper()
	e := &takingEngine{askedEngine: &askedEngine{fakeEngine: newFakeEngine(), answer: atOnce}, uptake: always(video.Taken)}
	set(e)
	return watchEngine(t, cams, e, e.askedEngine), e
}

// #294: an engine that answers and takes no camera is ended and started again like one
// that hangs, five minutes after the first refusal, whether it does not add the sources
// or leaves the streams without an answer. One restart does it.
func TestAnEngineThatTakesNoCameraIsStartedAgain(t *testing.T) {
	for name, fault := range map[string]func(*takingEngine){
		"adds no source":  func(e *takingEngine) { e.addHangs = every },
		"takes no stream": func(e *takingEngine) { e.uptake = always(video.Refused) },
		"one stream comes from its camera, the others are offline": func(e *takingEngine) {
			e.uptake = oneRefused(new(string), video.Untold, func() bool { return true })
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, e := watchTaking(t, 20, fault)
				time.Sleep(4*time.Minute + 50*time.Second)
				if e.startCount() != 1 || w.Down() != nil {
					t.Fatalf("too early: %d starts, down %v", e.startCount(), w.Down())
				}
				for n := 0; w.Down() == nil && n < 300; n++ {
					time.Sleep(100 * time.Millisecond)
				}
				if w.Down() == nil || !strings.Contains(w.Down().Error(), "takes no camera") {
					t.Fatalf("before the restart: down %v", w.Down())
				}
				if h := w.Hangs(); h.Silent.IsZero() || h.Why != ingest.NoCamera {
					t.Fatalf("Hangs: %+v", h)
				}
				e.change(func() { e.addHangs, e.uptake = nil, always(video.Taken) })
				time.Sleep(10 * time.Second) // an add that hangs still
				synctest.Wait()
				told := w.told()
				if e.startCount() != 2 || w.Down() != nil || len(e.keys()) != 40 || len(told) != 1 {
					t.Fatalf("after it: %d starts, down %v, %d sources, told %+v", e.startCount(), w.Down(), len(e.keys()), told)
				}
				if told[0].Why != ingest.NoCamera || told[0].Silent < 4*time.Minute+50*time.Second || told[0].Silent > 5*time.Minute+10*time.Second {
					t.Fatalf("told: %+v", told)
				}
				time.Sleep(3 * time.Hour)
				if e.startCount() != 2 || !w.Hangs().Silent.IsZero() || w.Hangs().Why != "" {
					t.Fatalf("later: %d starts, %+v", e.startCount(), w.Hangs())
				}
				e.change(func() { e.uptake = always(video.Refused) })
				time.Sleep(16 * time.Minute)
				if n := w.log.count("starting it again"); n != 4 { // each, also with the same words
					t.Fatalf("%d of 4 restarts are in the log", n)
				}
			})
		})
	}
}

// Both troubles share the three restarts of an hour. Then the engine is left alone and
// Down says why, until it takes a camera: that all cameras are gone as well does not mean
// that anything is recorded.
func TestTheRestartsForBothTroublesAreLimitedTogether(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, e := watchTaking(t, 3, func(e *takingEngine) { e.uptake = always(video.Refused) })
		time.Sleep(11 * time.Minute)
		if n := e.startCount(); n != 3 {
			t.Fatalf("%d starts", n)
		}
		e.set(silent)
		time.Sleep(80 * time.Second)
		e.set(atOnce)
		time.Sleep(20 * time.Minute)
		told := w.told()
		if e.startCount() != 4 || len(told) != 3 || told[1].Why != ingest.NoCamera || told[2].Why != ingest.NoAnswer {
			t.Fatalf("%d starts, told %+v", e.startCount(), told)
		}
		if d := w.Down(); d == nil || !strings.Contains(d.Error(), "takes no camera since "+w.Hangs().Silent.Format("15:04:05")+"; it was started again 3 times within an hour") {
			t.Fatalf("down: %v", d)
		}
		if s := w.pulse.State(); s.Stalled != "" {
			t.Fatalf("the loop: %+v", s)
		}
		e.change(func() { e.uptake = always(video.Untold) })
		time.Sleep(time.Minute)
		if w.Down() == nil {
			t.Fatal("the cameras are gone as well, and the hive says that it records")
		}
		e.set(silent) // now it hangs as well
		time.Sleep(80 * time.Second)
		if d := w.Down(); d == nil || !strings.Contains(d.Error(), "does not answer") || w.Hangs().Why != ingest.NoAnswer {
			t.Fatalf("down: %v, %+v", d, w.Hangs())
		}
		e.set(atOnce)
		e.change(func() { e.uptake = always(video.Taken) })
		time.Sleep(20 * time.Second)
		if w.Down() != nil || !w.Hangs().Silent.IsZero() || e.startCount() != 4 {
			t.Fatalf("it takes cameras again: down %v, %+v, %d starts", w.Down(), w.Hangs(), e.startCount())
		}
	})
}

// The last camera is gone from the hive: there is nothing left that the engine could take.
func TestAHiveWithoutCamerasBlamesNoEngine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, e := watchTaking(t, 1, func(e *takingEngine) { e.addHangs = every })
		time.Sleep(25 * time.Minute)
		if w.Down() == nil {
			t.Fatal("four engines that took no camera, and down is nil")
		}
		w.store.set()
		w.Notify()
		time.Sleep(time.Minute)
		if n := e.startCount(); w.Down() != nil || n != 4 {
			t.Fatalf("down %v, %d starts", w.Down(), n)
		}
	})
}

// Nothing of this ends an engine: cameras that are not there, whatever else is wrong with
// them; an engine that refuses for less than five minutes; a hive that stood still.
func TestAnEngineIsNotBlamedForItsCameras(t *testing.T) {
	for name, fault := range map[string]func(*takingEngine){
		"all cameras offline": func(e *takingEngine) { e.uptake = always(video.Untold) },
		"refused for 4 minutes of 5": func(e *takingEngine) {
			began := time.Now()
			e.uptake = func(string) video.Uptake {
				if time.Since(began)%(5*time.Minute) < 4*time.Minute {
					return video.Refused
				}
				return video.Untold
			}
		},
		"refused for 4 minutes of 5, and taken in the fifth": func(e *takingEngine) {
			began := time.Now()
			e.uptake = func(string) video.Uptake {
				if time.Since(began)%(5*time.Minute) < 4*time.Minute {
					return video.Refused
				}
				return video.Taken
			}
		},
		"the hive stands still for an hour at a time": func(e *takingEngine) {
			n := 0
			e.uptake = func(string) video.Uptake {
				if n++; n%20 == 0 {
					return video.Taken
				}
				e.look = time.Hour
				return video.Refused
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, e := watchTaking(t, 1, fault)
				w.store.set(cam(t, "c0", true, false)) // one source
				time.Sleep(12 * time.Hour)
				if e.startCount() != 1 || w.Down() != nil || len(w.told()) != 0 {
					t.Fatalf("%d starts, down %v, told %v", e.startCount(), w.Down(), w.told())
				}
			})
		})
	}
}

// #294: one path that does not come back while the others record is deleted and added
// again after five minutes; the engine is left alone, for its restart would end the
// recordings of all.
func TestOnePathThatHangsIsAddedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stuck, one := false, ""
		w, e := watchTaking(t, 4, func(e *takingEngine) {
			e.uptake = oneRefused(&one, video.Taken, func() bool { return stuck && len(e.removed) == 0 })
		})
		time.Sleep(time.Hour + time.Second) // between two questions
		e.change(func() { stuck = true })
		time.Sleep(4*time.Minute + 50*time.Second)
		if n := e.removals(one); n != 0 {
			t.Fatalf("too early: deleted %d times", n)
		}
		time.Sleep(20 * time.Second)
		if n := e.removals(one); n != 1 || len(e.removed) != 1 || len(e.keys()) != 8 {
			t.Fatalf("deleted %v, sources %v", e.removed, e.keys())
		}
		time.Sleep(3 * time.Hour)
		if e.startCount() != 1 || w.Down() != nil || len(e.removed) != 1 {
			t.Fatalf("%d starts, down %v, deleted %v", e.startCount(), w.Down(), e.removed)
		}
	})
}

// Thirty refusals in a row, no more and no fewer, whether for one path or for the engine.
func TestTheThirtiethRefusalCounts(t *testing.T) {
	one := ""
	for name, tc := range map[string]struct {
		uptake func(string) video.Uptake
		done   func(w *watched, e *takingEngine) bool
	}{
		"of every camera": {always(video.Refused), func(w *watched, _ *takingEngine) bool { return len(w.told()) == 1 }},
		"of one":          {oneRefused(&one, video.Taken, func() bool { return true }), func(_ *watched, e *takingEngine) bool { return e.removals(one) == 1 }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, e := watchTaking(t, 4, func(e *takingEngine) { e.uptake = tc.uptake })
				questions := func() (n int) { e.change(func() { n = e.asked }); return n }
				time.Sleep(time.Second) // between two questions
				for questions() < 29 {
					time.Sleep(10 * time.Second)
				}
				if tc.done(w, e) {
					t.Fatal("given up at the 29th")
				}
				time.Sleep(10 * time.Second)
				if n := questions(); n != 30 || !tc.done(w, e) {
					t.Fatalf("not given up after %d", n)
				}
			})
		})
	}
}

// One that never comes back costs the others nothing, however long it lasts and whether
// the engine lets it be deleted or not.
func TestOnePathThatNeverComesBackRestartsNothing(t *testing.T) {
	for name, removing := range map[string]error{"deleted": nil, "not deleted": errors.New("it does not answer")} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				one := ""
				w, e := watchTaking(t, 4, func(e *takingEngine) {
					e.removing = removing
					e.uptake = oneRefused(&one, video.Taken, func() bool { return true })
				})
				time.Sleep(3*time.Hour + time.Second) // not in the middle of the last one
				if e.startCount() != 1 || w.Down() != nil || len(w.told()) != 0 {
					t.Fatalf("%d starts, down %v, told %v", e.startCount(), w.Down(), w.told())
				}
				if n := e.removals(one); n < 30 || n > 36 || len(e.removed) != n || len(e.keys()) != 8 {
					t.Fatalf("deleted %d times (%d in all), sources %v", n, len(e.removed), e.keys())
				}
			})
		})
	}
}

// What the engine did with a call that failed is not known: a camera that is back before
// its path could be deleted is added again, and a source that was perhaps added is deleted.
func TestAFailedCallIsMadeGood(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, e := watchTaking(t, 1, func(e *takingEngine) { e.removing = errors.New("it does not answer") })
		on := some(t, 1)
		w.store.set(on...)
		w.Notify()
		time.Sleep(time.Second)
		added := func() int { e.mu.Lock(); defer e.mu.Unlock(); return e.added }
		before := added()
		w.store.set()
		w.Notify()
		time.Sleep(time.Second)
		w.store.set(on...)
		w.Notify()
		time.Sleep(time.Second)
		if n := added() - before; n != 2 {
			t.Errorf("the camera is back: %d of 2 sources added", n)
		}
		late := cam(t, "late", true, false)
		one := string(late.ID) + "/main"
		e.change(func() { e.removing, e.addHangs, e.removed = nil, func(key string) bool { return key == one }, nil })
		w.store.set(append(slices.Clone(on), late)...)
		w.Notify()
		time.Sleep(6 * time.Second)
		w.store.set(on...)
		w.Notify()
		time.Sleep(time.Second)
		if n := e.removals(one); n != 1 {
			t.Errorf("the source that was not added: deleted %d times", n)
		}
	})
}
