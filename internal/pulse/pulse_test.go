package pulse_test

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/camhive/hive/internal/pulse"
)

// A part that has not taken a step for Limit stands still, whatever the others
// do; its next step ends that.
func TestAPartWithoutAStepStandsStill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := pulse.New()
		a, b := p.Part("a"), p.Part("b")
		time.Sleep(5 * time.Minute)
		b.Step()
		if s := p.State(); s.Stalled != "" {
			t.Fatalf("at the limit: %+v", s)
		}
		time.Sleep(time.Second)
		b.Step()
		if s := p.State(); s.Stalled != "a" || s.For != 5*time.Minute+time.Second {
			t.Fatalf("past the limit: %+v", s)
		}
		a.Step()
		if s := p.State(); s.Stalled != "" || s.For != 0 {
			t.Fatalf("after a step: %+v", s)
		}
	})
}

// Of several the one that has stood still for longest is named: the others may
// only wait for it.
func TestTheOneThatStoodStillFirstIsNamed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := pulse.New()
		a, _, c := p.Part("a"), p.Part("b"), p.Part("c")
		time.Sleep(time.Second)
		a.Step()
		c.Step()
		time.Sleep(2 * pulse.Limit)
		if s := p.State(); s.Stalled != "b" {
			t.Fatalf("%+v", s)
		}
	})
}

// While a long task runs a part may take longer, but not for ever: the task may
// hang itself.
func TestALongTaskIsAnExcuseWithAnEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := pulse.New()
		p.Part("a")
		endSeal, endFirst, endSecond := p.Task("seal"), p.Task("export"), p.Task("export")
		time.Sleep(30 * time.Minute)
		if s := p.State(); s.Stalled != "" || !slices.Equal(s.Busy, []string{"export", "seal"}) {
			t.Fatalf("busy: %+v", s)
		}
		endFirst()
		endFirst() // again: nothing
		endSeal()
		if s := p.State(); s.Stalled != "" || !slices.Equal(s.Busy, []string{"export"}) {
			t.Fatalf("one export left: %+v", s)
		}
		time.Sleep(time.Second)
		if s := p.State(); s.Stalled != "a" || len(s.Busy) != 0 {
			t.Fatalf("busy for too long: %+v", s)
		}
		endSecond()
		if s := p.State(); s.Stalled != "a" || len(s.Busy) != 0 {
			t.Fatalf("no task: %+v", s)
		}
	})
}

// A task that hangs, or takes a day, is no excuse for what stands still later; one
// that began since is.
func TestATaskIsAnExcuseForHalfAnHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := pulse.New()
		a := p.Part("a")
		p.Task("export") // never ends
		time.Sleep(10 * time.Hour)
		a.Step()
		time.Sleep(6 * time.Minute)
		if s := p.State(); s.Stalled != "a" || len(s.Busy) != 0 {
			t.Fatalf("a task that hangs: %+v", s)
		}
		defer p.Task("seal")()
		if s := p.State(); s.Stalled != "" || !slices.Equal(s.Busy, []string{"seal"}) {
			t.Fatalf("one that has just begun: %+v", s)
		}
	})
}

// A hive without a video engine has parts that nobody steps for.
func TestANilPartTakesSteps(*testing.T) {
	var part *pulse.Part
	part.Step()
}
