package objects_test

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/camhive/hive/internal/objects"
)

// wantTold: Options.Person and Unwatched were called as often as this.
func (h *house) wantTold(persons, unwatched int) {
	h.t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	p := 0
	for _, x := range h.told {
		if x.person.ID != 0 {
			p++
		}
	}
	if p != persons || len(h.told)-p != unwatched {
		h.t.Fatalf("told of %d persons and %d unwatched episodes, want %d and %d: %+v", p, len(h.told)-p, persons, unwatched, h.told)
	}
}

// #226: an episode's person is told once, when its Event is first written,
// with its id, its motion, and nothing of what was seen.
func TestAPersonIsToldOnceWithItsMotionAndWithoutItsData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, nil)
		m := h.motion("gate")
		synctest.Wait()
		h.wantTold(0, 0)
		h.set(func() { h.failStore = errors.New("database is locked") })
		h.found(m, m.At, 0.6, "first")
		h.wantTold(0, 0)
		h.set(func() { h.failStore = nil })
		pass(time.Minute)
		h.found(m, time.Now(), 0.9, "best")
		h.still(m, time.Now())
		h.wantTold(1, 0)
		got, p := h.told[0], h.onePerson("gate")
		if e := got.person; e.ID != p.ID || e.Camera != "gate" || e.Kind != objects.KindPerson || !near(e.At, p.At) || e.Data != nil {
			t.Errorf("told of %+v, the event is %+v", e, p.Event)
		}
		if got.motion.ID != m.ID || !got.motion.At.Equal(m.At) || !got.motion.End.IsZero() {
			t.Errorf("of the motion %+v, want %+v as it began", got.motion, m)
		}
		again := h.motion("gate")
		h.found(again, time.Now(), 0.6, "")
		h.wantTold(2, 0)
	})
}

// An episode the detector gave up on is taken back, but not one with a
// person, and not one that was never promised.
func TestAnUnwatchedEpisodeIsToldUnlessAPersonWasFound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, nil)
		d := h.detector()
		m := h.motion("gate")
		d.unwatched(m.ID)
		synctest.Wait()
		h.wantTold(0, 1)
		if got := h.told[0].motion; got.ID != m.ID || got.Kind != "motion" || !got.End.IsZero() {
			t.Errorf("unwatched: %+v, want the motion as it began", got)
		}
		d.unwatched(m.ID)
		h.found(m, time.Now(), 0.6, "") // a late answer: a person is told anyway
		h.wantTold(1, 1)

		yard := h.motion("yard")
		h.found(yard, time.Now(), 0.6, "")
		d.unwatched(yard.ID)
		synctest.Wait()
		h.wantTold(2, 1)

		d.mu.Lock()
		d.pauses = true
		d.mu.Unlock()
		if h.Watches("gate") {
			t.Error("watches in a pause")
		}
		late := h.motion("late")
		d.unwatched(late.ID)
		synctest.Wait()
		h.wantTold(2, 1)
	})
}

// Watches is a promise about an episode that begins now: a detector that
// runs, and keyframes of the Camera for it. One that is gone when the
// episode comes is taken back.
func TestWatchesNeedsADetectorAndKeyframes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHouse(t, nil)
		if !h.Watches("gate") {
			t.Error("a detector and keyframes: not watched")
		}
		m := h.motion("gate")
		h.still(m, time.Now())
		h.set(func() { h.noRing = true })
		if h.Watches("gate") {
			t.Error("watched without keyframes")
		}
		h.Observe(m, true)
		h.wantTold(0, 1)
		h.Observe(m, false)
		h.wantTold(0, 1)
		h.set(func() { h.noRing, h.allowed = false, false })
		pass(10 * time.Second)
		if h.Watches("gate") {
			t.Error("watched without the licence")
		}
		h.Observe(m, true)
		h.wantTold(0, 2)
	})
}
