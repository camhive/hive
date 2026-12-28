package update_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/camhive/hive/internal/update"
)

// standing are fake hives that stand still some time after a start, as life
// says; the supervisor runs with its real times, on the clock of a bubble.
type standing struct {
	*fakeHives
	life  func(ver string, start int) time.Duration // 0: for ever
	part  string                                    // it answers, and says that this stands still; "": it is silent
	busy  []string                                  // what it says while it moves
	takes time.Duration                             // for an answer
}

func (h *standing) still() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.running == "" {
		return true
	}
	d := h.life(h.running, len(h.started))
	return d > 0 && time.Since(h.since) >= d
}

func (h *standing) Pulse(ctx context.Context) (update.Pulse, error) {
	if h.takes > 0 {
		time.Sleep(h.takes)
	}
	switch {
	case !h.still():
		return update.Pulse{Busy: h.busy}, nil
	case h.part != "":
		return update.Pulse{Stalled: h.part, Seconds: 301, Busy: h.busy}, nil
	}
	select {
	case <-time.After(10 * time.Second):
	case <-ctx.Done():
	}
	return update.Pulse{}, errors.New("no answer")
}

func (h *standing) Health(ctx context.Context) (update.Health, error) {
	if h.part == "" && h.still() {
		return update.Health{}, errors.New("no answer")
	}
	return h.fakeHives.Health(ctx)
}

// kinds are all reports, so far.
func (r *told) kinds() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.kind)
}

// lockedBuffer collects what a child writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// always is a life that is the same after every start.
func always(d time.Duration) func(string, int) time.Duration {
	return func(string, int) time.Duration { return d }
}

// watching runs a supervisor with its real times in a bubble; src nil: no update.
func watching(t *testing.T, h *standing, src update.Channel, during func(*update.Versions, *told)) {
	t.Helper()
	if h.fakeHives == nil {
		h.fakeHives = &fakeHives{}
	}
	synctest.Test(t, func(t *testing.T) {
		r := &told{}
		s, vs, _ := supervisorWith(t, h.fakeHives, src, func(c *update.SupervisorConfig) {
			c.Health, c.Pulse, c.Report = h.Health, h.Pulse, r.report
			c.HealthTimeout, c.Settle, c.Poll, c.Restart = 0, 0, 0, 0
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		defer func() { cancel(); <-done }()
		during(vs, r)
	})
}

func (h *fakeHives) counts() (starts, aborted, stopped int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.started), h.aborted, h.stopped
}

// ADR-0018, amendment 2026-12-27: a hive that worked and then stands still is
// ended and started again within minutes, and the report says why.
func TestAHiveThatStandsStillIsRestarted(t *testing.T) {
	once := func(_ string, start int) time.Duration {
		if start == 1 {
			return 20 * time.Minute
		}
		return 0
	}
	for part, want := range map[string]map[string]any{
		"":       {"version": "0.1.4", "why": "no_answer", "killed": false},
		"health": {"version": "0.1.4", "why": "stalled", "part": "health", "killed": false},
	} {
		h := &standing{life: once, part: part}
		watching(t, h, nil, func(_ *update.Versions, r *told) {
			time.Sleep(21 * time.Minute)
			if starts, _, _ := h.counts(); starts != 1 {
				t.Fatalf("%q: ended after a minute", part)
			}
			time.Sleep(42 * time.Second) // the fourth question goes out at 21:30
			if starts, _, _ := h.counts(); starts != 2 {
				t.Fatalf("%q: not started again at once", part)
			}
			time.Sleep(24 * time.Hour)
			if starts, aborted, stopped := h.counts(); starts != 2 || aborted != 1 || stopped != 0 {
				t.Fatalf("%q: %d starts, %d ended for standing still, %d stopped", part, starts, aborted, stopped)
			}
			got := r.of("watchdog.restarted")
			if len(got) != 1 || len(r.kinds()) != 1 {
				t.Fatalf("%q: reported %v", part, r.kinds())
			}
			silent := got[0]["silent_s"].(int)
			delete(got[0], "silent_s")
			if len(got[0]) != len(want) || silent < 90 || silent > 330 || part == "" && silent > 150 {
				t.Errorf("%q: %v after %d s", part, got[0], silent)
			}
			for k, v := range want {
				if got[0][k] != v {
					t.Errorf("%q: %s = %v, want %v", part, k, got[0][k], v)
				}
			}
		})
	}
}

// One that works is left alone, however slowly it answers within the bound, and
// so is one whose silence cannot be told from work.
func TestAHiveThatMayWorkIsNotRestarted(t *testing.T) {
	var asked atomic.Int32
	for name, tc := range map[string]struct {
		hive  standing
		pulse update.PulseFunc // instead of the hive's
	}{
		"slow":                {hive: standing{life: always(0), takes: 9900 * time.Millisecond}},
		"on a long task":      {hive: standing{life: always(0), busy: []string{"export"}}},
		"silent from a start": {hive: standing{life: always(1)}},
		"silent three times in four": {pulse: func(context.Context) (update.Pulse, error) {
			if asked.Add(1)%4 == 0 {
				return update.Pulse{}, nil
			}
			return update.Pulse{}, errors.New("no answer")
		}},
		"without /livez": {pulse: func(context.Context) (update.Pulse, error) { return update.Pulse{}, update.ErrNoPulse }},
		"waits for its disk, then answers elsewhere": {pulse: func(context.Context) (update.Pulse, error) {
			if asked.Add(1) < 100 {
				return update.Pulse{}, update.ErrNoPulse
			}
			return update.Pulse{}, errors.New("connection refused")
		}},
	} {
		asked.Store(0)
		h := tc.hive
		if h.life == nil {
			h.life = always(0)
		}
		h.fakeHives = &fakeHives{}
		synctest.Test(t, func(t *testing.T) {
			pulse := h.Pulse
			if tc.pulse != nil {
				pulse = tc.pulse
			}
			r := &told{}
			s, _, _ := supervisorWith(t, h.fakeHives, nil, func(c *update.SupervisorConfig) {
				c.Pulse, c.Report, c.Settle, c.HealthTimeout = pulse, r.report, 0, 0
			})
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); s.Run(ctx) }()
			time.Sleep(24 * time.Hour)
			if starts, aborted, _ := h.counts(); starts != 1 || aborted != 0 || len(r.kinds()) != 0 {
				t.Errorf("%s: %d starts, reported %v", name, starts, r.kinds())
			}
			cancel()
			<-done
		})
	}
}

// A hive that named a long task before it fell silent gets ten minutes: a small
// computer may be too busy to answer at all.
func TestSilenceDuringALongTaskGetsLonger(t *testing.T) {
	h := &standing{life: always(20 * time.Minute), busy: []string{"seal"}}
	watching(t, h, nil, func(*update.Versions, *told) {
		time.Sleep(29 * time.Minute)
		if starts, _, _ := h.counts(); starts != 1 {
			t.Fatal("ended after nine minutes")
		}
		time.Sleep(2 * time.Minute)
		if starts, _, _ := h.counts(); starts != 2 {
			t.Fatal("not ended after eleven")
		}
	})
}

// One that answers is not too busy to answer: that a part of it stands still counts
// as at any other time.
func TestALongTaskIsNoExcuseForAPartThatStandsStill(t *testing.T) {
	h := &standing{life: always(20 * time.Minute), busy: []string{"export"}, part: "health"}
	watching(t, h, nil, func(*update.Versions, *told) {
		time.Sleep(22 * time.Minute)
		if starts, _, _ := h.counts(); starts != 2 {
			t.Fatalf("%d starts", starts)
		}
	})
}

// A hive whose first answer is already that a part stands still has answered: its
// next silence means something.
func TestAFirstAnswerThatSaysStalledCounts(t *testing.T) {
	h := &standing{life: always(1), part: "ingest"}
	watching(t, h, nil, func(_ *update.Versions, r *told) {
		time.Sleep(8 * time.Minute)
		if got := r.of("watchdog.restarted"); len(got) != 1 || got[0]["part"] != "ingest" || got[0]["silent_s"] != 301 {
			t.Fatalf("reported %v: %v", r.kinds(), got)
		}
	})
}

// Nothing is ended in the first five minutes, also what stood still in them.
func TestAStartIsLeftAloneForFiveMinutes(t *testing.T) {
	h := &standing{life: always(40 * time.Second)}
	watching(t, h, nil, func(*update.Versions, *told) {
		time.Sleep(6 * time.Minute) // the silence counts from the fifth
		if starts, _, _ := h.counts(); starts != 1 {
			t.Fatal("ended too early")
		}
		time.Sleep(90 * time.Second)
		if starts, _, _ := h.counts(); starts != 2 {
			t.Fatal("not ended")
		}
	})
}

// Three restarts in an hour, no more in any hour; then the hive is left alone,
// which is told, until the first of them is an hour old.
func TestRestartsAreLimited(t *testing.T) {
	h := &standing{life: always(time.Minute)}
	watching(t, h, nil, func(_ *update.Versions, r *told) {
		time.Sleep(59 * time.Minute)
		if starts, _, _ := h.counts(); starts != 4 || len(r.of("watchdog.restarted")) != 3 {
			t.Fatalf("%d starts in the first hour", starts)
		}
		if gave := r.of("watchdog.gave_up"); len(gave) != 1 || gave[0]["restarts"] != 3 || gave[0]["version"] != "0.1.4" || gave[0]["why"] != "no_answer" {
			t.Fatalf("reported %v", r.kinds())
		}
		starts := 4
		for range 23 {
			time.Sleep(time.Hour)
			now, _, _ := h.counts()
			if now-starts < 1 || now-starts > 3 {
				t.Fatalf("%d restarts in an hour", now-starts)
			}
			starts = now
		}
		if n := len(r.of("watchdog.gave_up")); n < 20 {
			t.Fatalf("told %d times in a day: a hive that moved in between was not given up before", n)
		}
	})
}

// switchable offers its target once on is set.
type switchable struct {
	fakeSource
	on    atomic.Bool
	newer atomic.Pointer[fakeSource] // offered from then on
}

func (s *switchable) now() *fakeSource {
	if n := s.newer.Load(); n != nil {
		return n
	}
	return &s.fakeSource
}

func (s *switchable) Fetch(ctx context.Context, dst string) error { return s.now().Fetch(ctx, dst) }

func (s *switchable) release(ver update.Version) {
	s.newer.Store(&fakeSource{target: update.Target{Version: ver, Rollout: 100}})
}

func (s *switchable) Check(ctx context.Context) (update.Target, error) {
	if !s.on.Load() {
		return update.Target{}, errors.New("offline")
	}
	return s.now().Check(ctx)
}

func offered(t *testing.T) *switchable {
	return &switchable{fakeSource: fakeSource{target: update.Target{Version: v(t, "0.1.5"), Rollout: 100}}}
}

// Point 6: restarts must not keep a version that hangs for ever from the one
// that repairs it. Once they are used up it counts as one that does not answer,
// and the updater looks for an update then, not at the next hour.
func TestAVersionThatHangsAgainAndAgainIsReplaced(t *testing.T) {
	src := offered(t)
	src.on.Store(true)
	h := &standing{life: func(ver string, _ int) time.Duration {
		if ver == "0.1.4" {
			return time.Minute
		}
		return 0
	}}
	watching(t, h, src, func(vs *update.Versions, r *told) {
		time.Sleep(45 * time.Minute)
		if got := r.of("update.applied"); len(got) != 1 || got[0]["not_compared"] != "no_answer" || len(r.of("watchdog.restarted")) != 3 {
			t.Fatalf("reported %v", r.kinds())
		}
		time.Sleep(24 * time.Hour)
		if starts, _, _ := h.counts(); starts != 5 || len(vs.Failed()) != 0 {
			t.Fatalf("%d starts", starts)
		}
	})
}

// A restart by the watchdog is no crash of the version: updates go on being
// compared by their cameras.
func TestARestartIsNoCrashOfTheVersion(t *testing.T) {
	src := offered(t)
	h := &standing{fakeHives: &fakeHives{says: map[string]update.Health{"0.1.4": listed(rec("a")), "0.1.5": listed(offline("a", "no_video"))}},
		life: func(ver string, start int) time.Duration {
			if start <= 3 {
				return 30 * time.Minute
			}
			return 0
		}}
	watching(t, h, src, func(_ *update.Versions, r *told) {
		time.Sleep(110 * time.Minute)
		if n := len(r.of("watchdog.restarted")); n != 3 {
			t.Fatalf("%d restarts", n)
		}
		src.on.Store(true)
		time.Sleep(2 * time.Hour)
		if len(r.of("update.rolled_back")) != 1 || len(r.of("update.applied")) != 0 {
			t.Fatalf("reported %v", r.kinds())
		}
	})
}

// Point 7: a new version that hangs in its health check goes back as ever, and
// the watchdog keeps out of it.
func TestANewVersionThatHangsInItsCheckGoesBack(t *testing.T) {
	src := offered(t)
	src.on.Store(true)
	h := &standing{fakeHives: &fakeHives{says: map[string]update.Health{"0.1.4": listed(rec("a")), "0.1.5": listed(offline("a", ""))}},
		life: func(ver string, _ int) time.Duration {
			if ver == "0.1.5" {
				return time.Minute
			}
			return 0
		}}
	watching(t, h, src, func(vs *update.Versions, r *told) {
		time.Sleep(time.Hour)
		if len(r.kinds()) != 1 || r.kinds()[0] != "update.rolled_back" || len(vs.Failed()) != 1 || h.runningVersion() != "0.1.4" {
			t.Fatalf("reported %v, failed %v", r.kinds(), vs.Failed())
		}
	})
}

// One that passes its check and hangs later is restarted three times, not for
// ever: the fourth time it goes back, however long it lasts between them within
// the hour. A hang that comes later than that is not the update's.
func TestANewVersionThatKeepsHangingGoesBack(t *testing.T) {
	for name, tc := range map[string]struct {
		life time.Duration
		back bool
	}{
		"after two minutes": {2 * time.Minute, true},
		"after 50 minutes":  {50 * time.Minute, true},
		"after 70 minutes":  {70 * time.Minute, false},
	} {
		src := offered(t)
		src.on.Store(true)
		h := &standing{life: func(ver string, _ int) time.Duration {
			if ver == "0.1.5" {
				return tc.life
			}
			return 0
		}}
		watching(t, h, src, func(vs *update.Versions, r *told) {
			time.Sleep(6 * time.Hour)
			back := r.of("update.rolled_back")
			if tc.back != (len(back) == 1) || tc.back != (h.runningVersion() == "0.1.4") || tc.back != (len(vs.Failed()) == 1) {
				t.Fatalf("%s: reported %v, failed %v", name, r.kinds(), vs.Failed())
			}
			if tc.back && (back[0]["from"] != "0.1.4" || back[0]["to"] != "0.1.5" || len(r.of("watchdog.restarted")) != 3) {
				t.Fatalf("%s: %v, %v", name, r.kinds(), back)
			}
			if _, aborted, _ := h.counts(); tc.back && aborted != 4 {
				t.Fatalf("%s: %d said what they were doing", name, aborted)
			}
		})
	}
}

// A machine that hangs takes every version with it (a disk that stops answering):
// the new version is not failed for that at once. It comes again when the hive works.
// A machine that goes on hanging fails it the third time, or the two would take turns
// for as long as it does.
func TestAMachineThatHangsFailsNoVersionAtOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		life         time.Duration
		repairs      bool
		back, failed int
		runs         string
	}{
		"soon after every start, until it is repaired":  {2 * time.Minute, true, 1, 0, "0.1.5"},
		"while a version answers for a while, for ever": {20 * time.Minute, false, 3, 1, "0.1.4"},
	} {
		src := offered(t)
		src.on.Store(true)
		var sick atomic.Bool
		h := &standing{life: func(string, int) time.Duration {
			if sick.Load() {
				return tc.life
			}
			return 0
		}}
		watching(t, h, src, func(vs *update.Versions, r *told) {
			time.Sleep(15 * time.Minute)
			sick.Store(true)
			time.Sleep(24 * time.Hour)
			if tc.repairs {
				if len(r.of("update.applied")) != 1 {
					t.Fatalf("%s: installed on a hive that does not work: %v", name, r.kinds())
				}
				sick.Store(false)
				time.Sleep(3 * time.Hour)
			}
			applied := tc.back
			if tc.repairs {
				applied++
			}
			if len(vs.Failed()) != tc.failed || len(r.of("update.applied")) != applied || len(r.of("update.rolled_back")) != tc.back || h.runningVersion() != tc.runs {
				t.Fatalf("%s: failed %v, runs %s, reported %v", name, vs.Failed(), h.runningVersion(), r.kinds())
			}
		})
	}
}

// A version that hangs is gone for good in the end, however often the one before it
// hangs by chance just when it is to show that it does not.
func TestAVersionThatKeepsHangingFailsWhateverTheOldOneDoes(t *testing.T) {
	for chances := range 4 {
		src := offered(t)
		src.on.Store(true)
		byChance := map[int]bool{} // starts of 0.1.4 right after 0.1.5
		h := &standing{fakeHives: &fakeHives{}}
		h.life = func(ver string, start int) time.Duration {
			if ver == "0.1.5" {
				return 2 * time.Minute
			}
			if start > 1 && h.started[start-2] == "0.1.5" && len(byChance) < chances {
				byChance[start] = true
			}
			if byChance[start] {
				return 20 * time.Minute
			}
			return 0
		}
		watching(t, h, src, func(vs *update.Versions, r *told) {
			time.Sleep(12 * time.Hour)
			if len(vs.Failed()) != 1 || h.runningVersion() != "0.1.4" || len(r.of("update.rolled_back")) != min(chances, 2)+1 {
				t.Fatalf("%d hangs by chance: failed %v, runs %s, reported %v", chances, vs.Failed(), h.runningVersion(), r.kinds())
			}
			starts, _, _ := h.counts()
			time.Sleep(12 * time.Hour)
			if now, _, _ := h.counts(); now != starts {
				t.Fatalf("%d hangs by chance: %d starts more", chances, now-starts)
			}
		})
	}
}

// Nor one that was to repair a version that hangs, and hangs in its check as that
// one does.
func TestARepairThatHangsWithTheMachineComesAgain(t *testing.T) {
	src := offered(t)
	src.on.Store(true)
	var sick atomic.Bool
	sick.Store(true)
	h := &standing{life: func(string, int) time.Duration {
		if sick.Load() {
			return time.Minute
		}
		return 0
	}}
	watching(t, h, src, func(vs *update.Versions, r *told) {
		time.Sleep(24 * time.Hour)
		if len(vs.Failed()) != 0 || len(r.of("update.rolled_back")) != 1 || len(r.of("update.applied")) != 0 {
			t.Fatalf("failed %v, reported %v", vs.Failed(), r.kinds())
		}
		if off := r.of("update.put_off"); len(off) != 2 || off[0]["reason"] != "no_answer" || off[1]["reason"] != "held" { // before the repair came, and why it does not again
			t.Fatalf("put off: %v", off)
		}
		sick.Store(false)
		time.Sleep(3 * time.Hour)
		if len(vs.Failed()) != 0 || len(r.of("update.applied")) != 1 || h.runningVersion() != "0.1.5" {
			t.Fatalf("failed %v, reported %v", vs.Failed(), r.kinds())
		}
	})
}

// Also when the machine works again just as the hive goes back: the two hung alike.
func TestARepairThatHungAlikeIsNotFailedLater(t *testing.T) {
	src := offered(t)
	src.on.Store(true)
	h := &standing{fakeHives: &fakeHives{}}
	h.life = func(ver string, start int) time.Duration { // 0.1.4 and three restarts, 0.1.5, then all is well
		if start <= 5 {
			return time.Minute
		}
		return 0
	}
	watching(t, h, src, func(vs *update.Versions, r *told) {
		time.Sleep(12 * time.Hour)
		if len(vs.Failed()) != 0 || len(r.of("update.rolled_back")) != 1 || h.runningVersion() != "0.1.5" {
			t.Fatalf("failed %v, runs %s, reported %v", vs.Failed(), h.runningVersion(), r.kinds())
		}
	})
}

// A newer version ends the question of the one held: nothing is left to compare.
func TestANewerVersionEndsTheHold(t *testing.T) {
	src := &switchable{fakeSource: fakeSource{target: update.Target{Version: v(t, "0.1.6"), Rollout: 100}}}
	src.on.Store(true)
	h := &standing{fakeHives: &fakeHives{}, life: always(0)}
	synctest.Test(t, func(t *testing.T) {
		out := &lockedBuffer{}
		s, vs, _ := supervisorWith(t, h.fakeHives, src, func(c *update.SupervisorConfig) {
			c.Health, c.Pulse, c.Logger = h.Health, h.Pulse, slog.New(slog.NewTextHandler(out, nil))
			c.HealthTimeout, c.Settle, c.Poll, c.Restart = 0, 0, 0, 0
			hung(t, c.Versions)
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		time.Sleep(3 * time.Hour)
		if _, held := vs.Held(); held || h.runningVersion() != "0.1.6" || len(vs.Failed()) != 0 || strings.Contains(out.String(), "is judged") {
			t.Fatalf("held %v, runs %s, failed %v", held, h.runningVersion(), vs.Failed())
		}
		cancel()
		<-done
	})
}

// One that crashes in its check has shown a fault of its own.
func TestARepairThatCrashesFails(t *testing.T) {
	src := offered(t)
	src.on.Store(true)
	h := &standing{fakeHives: &fakeHives{crashing: map[string]bool{"0.1.5": true}}, life: always(time.Minute)}
	watching(t, h, src, func(vs *update.Versions, r *told) {
		time.Sleep(3 * time.Hour)
		if len(vs.Failed()) != 1 || len(r.of("update.rolled_back")) != 1 {
			t.Fatalf("failed %v, reported %v", vs.Failed(), r.kinds())
		}
	})
}

// What the new version missed is not held against the version before it: its hour
// begins as it does.
func TestTheVersionGoneBackToStartsAfresh(t *testing.T) {
	src := offered(t)
	src.on.Store(true)
	h := &standing{fakeHives: &fakeHives{}, life: func(ver string, _ int) time.Duration {
		if ver == "0.1.5" {
			return 7 * time.Minute
		}
		return 0
	}}
	synctest.Test(t, func(t *testing.T) {
		var back time.Time
		s, vs, _ := supervisorWith(t, h.fakeHives, src, func(c *update.SupervisorConfig) {
			c.Pulse, c.HealthTimeout, c.Settle, c.Poll, c.Restart = h.Pulse, 0, 0, 0, 0
			c.Health = func(ctx context.Context) (update.Health, error) {
				if len(h.startedVersions()) == 5 { // the last 0.1.5
					return update.Health{}, errors.New("no answer")
				}
				return h.Health(ctx)
			}
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		for back.IsZero() {
			time.Sleep(time.Second)
			if _, held := vs.Held(); held {
				back = time.Now()
			}
		}
		time.Sleep(61 * time.Minute)
		if len(vs.Failed()) != 1 {
			t.Fatalf("not judged %v after it went back", time.Since(back))
		}
		cancel()
		<-done
	})
}

// In manual mode the owner hears again of a version that was cleared, and when they
// ask for it too early, that it waits.
func TestAClearedVersionIsOfferedToTheOwnerAgain(t *testing.T) {
	src := offered(t)
	src.on.Store(true)
	var sick atomic.Bool
	h := &standing{fakeHives: &fakeHives{}, life: func(string, int) time.Duration {
		if sick.Load() {
			return 2 * time.Minute
		}
		return 0
	}}
	synctest.Test(t, func(t *testing.T) {
		r := &told{}
		s, _, _ := supervisorWith(t, h.fakeHives, src, func(c *update.SupervisorConfig) {
			c.Health, c.Pulse, c.Report = h.Health, h.Pulse, r.report
			c.HealthTimeout, c.Settle, c.Poll, c.Restart = 0, 0, 0, 0
			c.Policy = func() update.Policy { return update.Policy{Mode: update.Manual, Window: update.AllDay, Source: src} }
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		time.Sleep(10 * time.Minute)
		s.AskNow(ctx)
		sick.Store(true)
		time.Sleep(6 * time.Hour)
		if len(r.of("update.applied")) != 1 || len(r.of("update.rolled_back")) != 1 || len(r.of("update.available")) != 2 {
			t.Fatalf("reported %v", r.kinds())
		}
		sick.Store(false)
		time.Sleep(3 * time.Hour)
		h.crash()
		time.Sleep(time.Minute)
		s.AskNow(ctx)
		if off := r.of("update.put_off"); len(off) != 1 || off[0]["reason"] != "starting" {
			t.Fatalf("put off: %v", off)
		}
		time.Sleep(10 * time.Minute)
		if h.runningVersion() != "0.1.5" {
			t.Fatalf("runs %s, reported %v", h.runningVersion(), r.kinds())
		}
		cancel()
		<-done
	})
}

// The version gone back to decides on the one that hung: an hour of moving, over all
// its starts, and that one failed; a hang by the same measure, and it did not. What
// says nothing of hangs only stops the clock. It holds over a restart of the updater,
// and until then the version held is not offered.
func TestTheVersionGoneBackToDecides(t *testing.T) {
	silent := func(context.Context) (update.Health, error) { return update.Health{}, errors.New("no answer") }
	noPulse := func(context.Context) (update.Pulse, error) { return update.Pulse{}, update.ErrNoPulse }
	const open, failed, cleared = "held", "failed", "cleared"
	for name, tc := range map[string]struct {
		hive        standing
		pulse       update.PulseFunc
		health      update.HealthFunc
		mute, again time.Duration // no answer to a look from the one to the other
		crash       time.Duration // it ends by itself then
		want        string
		by          time.Duration // two minutes before, it was still held
	}{
		"it works":                       {want: failed, by: 61 * time.Minute},
		"it works, without /livez":       {pulse: noPulse, want: failed, by: 61 * time.Minute},
		"it ends once":                   {crash: 48 * time.Minute, want: failed, by: 62 * time.Minute},
		"it ends every 48 minutes":       {hive: standing{fakeHives: &fakeHives{lives: 48 * time.Minute}}, want: failed, by: 62 * time.Minute},
		"it ends every 5 minutes":        {hive: standing{fakeHives: &fakeHives{lives: 5 * time.Minute}}, want: failed, by: 65 * time.Minute},
		"it misses a look near the end":  {mute: 54 * time.Minute, again: 56 * time.Minute, want: failed, by: 66 * time.Minute},
		"it hangs":                       {hive: standing{life: always(30 * time.Minute)}, want: cleared, by: 32*time.Minute + 30*time.Second},
		"a part of it stands still":      {hive: standing{life: always(30 * time.Minute), part: "health"}, want: cleared, by: 32*time.Minute + 30*time.Second},
		"it hangs as its hour ends":      {hive: standing{life: always(59 * time.Minute)}, want: cleared, by: 61*time.Minute + 30*time.Second},
		"a part stands as its hour ends": {hive: standing{life: always(59 * time.Minute), part: "health"}, want: cleared, by: 61*time.Minute + 30*time.Second},
		"it falls silent, no /livez":     {pulse: noPulse, mute: 54 * time.Minute, again: 100 * time.Hour, want: open, by: 24 * time.Hour},
		"it is silent, without /livez":   {pulse: noPulse, health: silent, want: open, by: 24 * time.Hour},
		"it ends at once at every start": {hive: standing{fakeHives: &fakeHives{lives: 2 * time.Second}}, want: open, by: 24 * time.Hour},
		"it waits for its disk": {pulse: noPulse, health: func(context.Context) (update.Health, error) {
			return update.Health{Version: v(t, "0.1.4"), WaitsForDisk: true}, nil
		}, want: open, by: 24 * time.Hour},
	} {
		h := &tc.hive
		if h.life == nil {
			h.life = always(0)
		}
		if h.fakeHives == nil {
			h.fakeHives = &fakeHives{}
		}
		synctest.Test(t, func(t *testing.T) {
			src := offered(t)
			src.on.Store(true)
			out, t0 := &lockedBuffer{}, time.Now()
			s, vs, _ := supervisorWith(t, h.fakeHives, src, func(c *update.SupervisorConfig) {
				c.Logger = slog.New(slog.NewTextHandler(out, nil))
				c.Pulse = h.Pulse
				c.Health = func(ctx context.Context) (update.Health, error) {
					if at := time.Since(t0); at >= tc.mute && at < tc.again {
						return update.Health{}, errors.New("no answer")
					}
					return h.Health(ctx)
				}
				if tc.pulse != nil {
					c.Pulse = tc.pulse
				}
				if tc.health != nil {
					c.Health = tc.health
				}
				c.HealthTimeout, c.Settle, c.Poll, c.Restart = 0, 0, 0, 0
				hung(t, c.Versions) // before this updater was started
			})
			is := func() string {
				_, held := vs.Held()
				switch {
				case held && len(vs.Failed()) == 0 && vs.Cleared(v(t, "0.1.5")) == 0:
					return open
				case !held && len(vs.Failed()) == 1 && vs.Cleared(v(t, "0.1.5")) == 0:
					return failed
				case !held && len(vs.Failed()) == 0 && vs.Cleared(v(t, "0.1.5")) == 1:
					return cleared
				}
				return "neither"
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); s.Run(ctx) }()
			defer func() { cancel(); <-done }()
			if tc.crash > 0 {
				time.Sleep(tc.crash)
				h.crash()
			}
			time.Sleep(tc.by - tc.crash - 2*time.Minute)
			if got := is(); got != open || slices.Contains(h.startedVersions(), "0.1.5") {
				t.Fatalf("%s: %s two minutes before, started %v", name, got, h.startedVersions())
			}
			time.Sleep(2 * time.Minute)
			if got := is(); got != tc.want {
				t.Fatalf("%s: %s, want %s", name, got, tc.want)
			}
			if tc.want == failed {
				time.Sleep(3 * time.Hour)
				if n := strings.Count(out.String(), "is judged"); n != 1 || slices.Contains(h.startedVersions(), "0.1.5") {
					t.Errorf("%s: judged %d times, started %v", name, n, h.startedVersions())
				}
			}
		})
	}
}

// The owner hears why a version that is held is not installed: once by itself, and
// each time that they ask. When it is decided it is news no more.
func TestAVersionHeldSaysWhyItWaits(t *testing.T) {
	src := offered(t)
	src.on.Store(true)
	h := &standing{fakeHives: &fakeHives{}, life: always(0)}
	synctest.Test(t, func(t *testing.T) {
		r := &told{}
		s, _, _ := supervisorWith(t, h.fakeHives, src, func(c *update.SupervisorConfig) {
			c.Health, c.Pulse, c.Report = h.Health, h.Pulse, r.report
			c.HealthTimeout, c.Settle, c.Poll, c.Restart = 0, 0, 0, 0
			hung(t, c.Versions)
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		time.Sleep(40*time.Minute + time.Second)
		if off := r.of("update.put_off"); len(off) != 1 || off[0]["reason"] != "held" || off[0]["offered"] != "0.1.5" || off[0]["running"] != "0.1.4" {
			t.Fatalf("reported %v: %v", r.kinds(), off)
		}
		s.AskNow(ctx)
		off := r.of("update.put_off")
		if len(off) != 2 {
			t.Fatalf("asked: %v", off)
		}
		until, err := time.Parse(time.RFC3339Nano, off[1]["until"].(string))
		if left := time.Until(until); err != nil || left < 19*time.Minute || left > 21*time.Minute {
			t.Fatalf("until %v, %v from now, %v", off[1]["until"], left, err)
		}
		time.Sleep(18 * time.Minute)
		s.AskNow(ctx) // two minutes are left, if nothing comes between
		until, _ = time.Parse(time.RFC3339Nano, r.of("update.put_off")[2]["until"].(string))
		if left := time.Until(until); left < 4*time.Minute || left > 5*time.Minute {
			t.Fatalf("until %v from now", left)
		}
		time.Sleep(3 * time.Hour)
		s.AskNow(ctx)
		if n := len(r.of("update.put_off")); n != 3 || h.runningVersion() != "0.1.4" {
			t.Fatalf("reported %v, runs %s", r.kinds(), h.runningVersion())
		}
		cancel()
		<-done
	})
}

// Nor is it said of a version that was cleared that it comes after two hours of
// silence, as another would: it is no repair.
func TestAVersionClearedIsNotPromisedAsARepair(t *testing.T) {
	src := offered(t)
	src.on.Store(true)
	h := &standing{fakeHives: &fakeHives{}, life: always(0)}
	synctest.Test(t, func(t *testing.T) {
		r := &told{}
		s, _, _ := supervisorWith(t, h.fakeHives, src, func(c *update.SupervisorConfig) {
			c.Pulse, c.Report, c.HealthTimeout, c.Settle, c.Poll, c.Restart = h.Pulse, r.report, 0, 0, 0, 0
			c.Health = func(context.Context) (update.Health, error) { return update.Health{}, errors.New("no answer") }
			hung(t, c.Versions)
			if err := c.Versions.Judge(false); err != nil {
				t.Fatal(err)
			}
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		time.Sleep(10*time.Minute + time.Second)
		s.AskNow(ctx)
		if off := r.of("update.put_off"); len(off) != 2 || off[0]["reason"] != "held" || off[1]["reason"] != "held" { // by itself, and to who asked
			t.Fatalf("put off: %v", off)
		}
		time.Sleep(12 * time.Hour)
		if h.runningVersion() != "0.1.4" {
			t.Fatal("installed over a hive that does not answer")
		}
		cancel()
		<-done
	})
}

// A version held that is not for this Hive now is no news, or other news.
func TestAVersionHeldThatIsNotForThisHive(t *testing.T) {
	for want, target := range map[string]update.Target{
		"":                     {Version: v(t, "0.1.5"), Rollout: 0},
		"update.needs_package": {Version: v(t, "0.1.5"), Rollout: 100, MinUpdater: v(t, "9.0.0")},
	} {
		h := &standing{fakeHives: &fakeHives{}, life: always(0)}
		src := &switchable{fakeSource: fakeSource{target: target}}
		src.on.Store(true)
		synctest.Test(t, func(t *testing.T) {
			r := &told{}
			s, _, _ := supervisorWith(t, h.fakeHives, src, func(c *update.SupervisorConfig) {
				c.Health, c.Pulse, c.Report = h.Health, h.Pulse, r.report
				hung(t, c.Versions)
			})
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); s.Run(ctx) }()
			time.Sleep(30 * time.Minute)
			if got := strings.Join(r.kinds(), " "); got != want {
				t.Fatalf("reported %q, want %q", got, want)
			}
			cancel()
			<-done
		})
	}
}

// A verdict that cannot be written is none: the version stays held, and is decided
// when the disk takes it.
func TestAVerdictThatCannotBeWrittenComesLater(t *testing.T) {
	src := offered(t)
	src.on.Store(true)
	h := &standing{fakeHives: &fakeHives{}, life: always(0)}
	synctest.Test(t, func(t *testing.T) {
		s, vs, _ := supervisorWith(t, h.fakeHives, src, func(c *update.SupervisorConfig) {
			c.Health, c.Pulse = h.Health, h.Pulse
			c.HealthTimeout, c.Settle, c.Poll, c.Restart = 0, 0, 0, 0
			hung(t, c.Versions)
		})
		inTheWay := filepath.Join(filepath.Dir(vs.File(v(t, "0.1.4"), "")), "..", "update-state.json.tmp")
		if err := os.Mkdir(inTheWay, 0o700); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		time.Sleep(90 * time.Minute)
		s.AskNow(ctx)
		if _, held := vs.Held(); !held || h.runningVersion() != "0.1.4" {
			t.Fatalf("held %v, runs %s", held, h.runningVersion())
		}
		if err := os.Remove(inTheWay); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		if len(vs.Failed()) != 1 {
			t.Fatal("not decided")
		}
		cancel()
		<-done
	})
}

// hung leaves vs as an updater does that went back from 0.1.5 because it hung.
func hung(t *testing.T, vs *update.Versions) {
	t.Helper()
	dir := t.TempDir()
	if err := writeBundle(dir, "0.1.5"); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(vs.Add(v(t, "0.1.5"), dir), vs.Switch(v(t, "0.1.5"))); err != nil {
		t.Fatal(err)
	}
	if back, err := vs.Hold(); err != nil || back.String() != "0.1.4" {
		t.Fatalf("back to %v, %v", back, err)
	}
}

func (h *fakeHives) startedVersions() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.started)
}

// The version gone back to starts with a clean sheet: it is restarted as any, and
// there is nothing left to go back to. That it hung once clears the new one, which
// gets one more try and then fails: once may be chance.
func TestTheVersionGoneBackToIsWatchedAsAny(t *testing.T) {
	src := offered(t)
	src.on.Store(true)
	h := &standing{life: func(ver string, start int) time.Duration {
		switch {
		case ver == "0.1.5":
			return 7 * time.Minute
		case start == 6: // 0.1.4, four times 0.1.5, 0.1.4
			return 6 * time.Minute
		}
		return 0
	}}
	watching(t, h, src, func(vs *update.Versions, r *told) {
		time.Sleep(6 * time.Hour)
		got := r.of("watchdog.restarted")
		if len(got) != 7 || got[2]["version"] != "0.1.5" || got[3]["version"] != "0.1.4" || got[4]["version"] != "0.1.5" ||
			len(r.of("update.rolled_back")) != 2 || len(r.of("watchdog.gave_up")) != 0 || len(vs.Failed()) != 1 || h.runningVersion() != "0.1.4" {
			t.Fatalf("%v: %v", r.kinds(), got)
		}
	})
}

// Nor do the restarts of the version before count for the one that replaces it.
func TestANewVersionHasItsOwnRestarts(t *testing.T) {
	src := offered(t)
	src.on.Store(true)
	h := &standing{life: func(ver string, _ int) time.Duration {
		if ver == "0.1.4" {
			return time.Minute
		}
		return 6 * time.Minute
	}}
	watching(t, h, src, func(_ *update.Versions, r *told) {
		time.Sleep(50 * time.Minute)
		got, gave := r.of("watchdog.restarted"), r.of("watchdog.gave_up")
		if len(got) < 4 || got[3]["version"] != "0.1.5" || len(gave) != 1 || gave[0]["version"] != "0.1.4" {
			t.Fatalf("%v: %v", r.kinds(), got)
		}
	})
}

// A process that has not answered since the watchdog started it may be starting
// still: that the one before had answered says nothing of it.
func TestTheSilenceOfANewProcessIsItsOwn(t *testing.T) {
	h := &standing{life: func(_ string, start int) time.Duration {
		if start == 1 {
			return 20 * time.Minute
		}
		return 1 // silent from the start
	}}
	watching(t, h, nil, func(_ *update.Versions, r *told) {
		time.Sleep(6 * time.Hour)
		if starts, aborted, _ := h.counts(); starts != 2 || aborted != 1 {
			t.Fatalf("%d starts, reported %v", starts, r.kinds())
		}
	})
}

// The watchdog keeps out of an end that is not its own: the updater stops, or the
// hive that was silent ends by itself and waits for its next start.
func TestTheWatchdogKeepsOutOfOtherEnds(t *testing.T) {
	// The questions go out every half minute and take ten seconds each here. The
	// fourth after the twentieth minute goes out at 21:30.
	once := func(_ string, start int) time.Duration {
		if start == 1 {
			return 20 * time.Minute
		}
		return 0
	}
	h := &standing{life: once}
	watching(t, h, nil, func(*update.Versions, *told) { time.Sleep(21*time.Minute + 35*time.Second) })
	if starts, aborted, _ := h.counts(); starts != 1 || aborted != 0 {
		t.Fatalf("the updater stopped: %d starts, %d ended for standing still", starts, aborted)
	}
	for _, at := range []time.Duration{27 * time.Second, 33 * time.Second} { // before the fourth question, and while it is out
		h = &standing{life: once}
		watching(t, h, nil, func(_ *update.Versions, r *told) {
			time.Sleep(21*time.Minute + at)
			h.crash()
			time.Sleep(time.Hour)
			if starts, aborted, _ := h.counts(); starts != 2 || aborted != 0 || len(r.kinds()) != 0 {
				t.Fatalf("it ended by itself after %v: %d starts, reported %v", at, starts, r.kinds())
			}
		})
	}
}

// A process that the kernel cannot end is waited for, and the log says so; one
// that ends is not in the log for that.
func TestTheLogSaysThatAHiveCannotBeEnded(t *testing.T) {
	for clings, want := range map[time.Duration]bool{0: false, 50 * time.Second: false, 30 * time.Minute: true} {
		synctest.Test(t, func(t *testing.T) {
			h := &standing{fakeHives: &fakeHives{clings: clings}, life: func(_ string, start int) time.Duration {
				if start == 1 {
					return 20 * time.Minute
				}
				return 0
			}}
			out := &lockedBuffer{}
			s, _, _ := supervisorWith(t, h.fakeHives, nil, func(c *update.SupervisorConfig) {
				c.Pulse, c.Settle, c.Logger = h.Pulse, 0, slog.New(slog.NewTextHandler(out, nil))
			})
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); s.Run(ctx) }()
			time.Sleep(2 * time.Hour)
			if starts, _, _ := h.counts(); starts != 2 || strings.Contains(out.String(), "cannot be ended") != want || strings.Contains(out.String(), "is judged") {
				t.Fatalf("%v: %d starts, log: %s", clings, starts, out)
			}
			cancel()
			<-done
		})
	}
}

// Without a question to ask nothing is watched.
func TestNoPulseNoWatchdog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &fakeHives{}
		s, _, _ := supervisorWith(t, h, nil, func(c *update.SupervisorConfig) { c.Pulse = nil })
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		time.Sleep(time.Hour)
		if starts, _, _ := h.counts(); starts != 1 {
			t.Fatalf("%d starts", starts)
		}
		cancel()
		<-done
	})
}

// Recording with restarts is better than none: a version that came because the one
// before did not work is not taken back to that one for hanging. The owner is told
// once, and a newer version replaces it.
func TestARepairThatKeepsHangingStays(t *testing.T) {
	hangsAfter := func(d time.Duration, old time.Duration) func(string, int) time.Duration {
		return func(ver string, _ int) time.Duration {
			switch ver {
			case "0.1.5":
				return d
			case "0.1.4":
				return old
			}
			return 0
		}
	}
	for name, tc := range map[string]struct {
		hive   standing
		reason string
	}{
		"over one that crashed":            {standing{fakeHives: &fakeHives{crashing: map[string]bool{"0.1.4": true}}, life: hangsAfter(30*time.Minute, 0)}, "crashing"},
		"over one that was silent":         {standing{life: hangsAfter(30*time.Minute, 1)}, "no_answer"},
		"over one that hung, all too soon": {standing{life: hangsAfter(7*time.Minute, 2*time.Minute)}, "no_answer"},
	} {
		src := offered(t)
		src.on.Store(true)
		h := &tc.hive
		watching(t, h, src, func(vs *update.Versions, r *told) {
			time.Sleep(24 * time.Hour)
			stays := r.of("update.not_rolled_back")
			if len(stays) != 1 || stays[0]["reason"] != tc.reason || stays[0]["from"] != "0.1.4" || stays[0]["to"] != "0.1.5" || len(r.of("update.rolled_back")) != 0 {
				t.Fatalf("%s: %v of %v", name, stays, r.kinds())
			}
			if _, held := vs.Held(); held || len(vs.Failed()) != 0 || h.runningVersion() != "0.1.5" {
				t.Fatalf("%s: runs %s, failed %v, held %v", name, h.runningVersion(), vs.Failed(), held)
			}
			starts, _, _ := h.counts()
			time.Sleep(3 * time.Hour)
			if now, _, _ := h.counts(); now == starts || now-starts > 9 {
				t.Fatalf("%s: %d restarts in three hours", name, now-starts)
			}
			src.release(v(t, "0.1.6"))
			time.Sleep(12 * time.Hour)
			if h.runningVersion() != "0.1.6" {
				t.Fatalf("%s: runs %s", name, h.runningVersion())
			}
		})
	}
}

// One that only waited for its disk had nothing wrong with it: the way back stays
// open.
func TestAnUpdateOfAHiveWithoutItsDiskGoesBackWhenItHangs(t *testing.T) {
	src := offered(t)
	src.on.Store(true)
	h := &standing{fakeHives: &fakeHives{says: map[string]update.Health{"0.1.4": {WaitsForDisk: true}}}, life: func(ver string, _ int) time.Duration {
		if ver == "0.1.5" {
			return 30 * time.Minute
		}
		return 0
	}}
	watching(t, h, src, func(vs *update.Versions, r *told) {
		time.Sleep(48 * time.Hour)
		if n := r.of("update.applied"); len(n) != 1 || n[0]["not_compared"] != "waits_for_disk" || len(r.of("update.rolled_back")) != 1 || h.runningVersion() != "0.1.4" {
			t.Fatalf("runs %s, reported %v", h.runningVersion(), r.kinds())
		}
	})
}

// blocked makes a file of the store impossible to write until free.
func blocked(t *testing.T, vs *update.Versions, file string) (free func()) {
	t.Helper()
	dir := filepath.Join(filepath.Dir(vs.File(v(t, "0.1.4"), "")), "..", file+".tmp")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Error(err)
	}
	return func() {
		if err := os.Remove(dir); err != nil {
			t.Error(err)
		}
	}
}

// A going back that cannot be written has not happened: it is told as that, the
// version that runs is watched as before, no other is installed over it, and it is
// tried until it is written.
func TestGoingBackIsTriedUntilItIsWritten(t *testing.T) {
	for _, file := range []string{"current", "update-state.json"} {
		src := offered(t)
		src.on.Store(true)
		h := &standing{life: func(ver string, _ int) time.Duration {
			if ver == "0.1.5" {
				return 2 * time.Minute
			}
			return 0
		}}
		watching(t, h, src, func(vs *update.Versions, r *told) {
			time.Sleep(10 * time.Minute)
			free := blocked(t, vs, file)
			time.Sleep(time.Hour)
			src.release(v(t, "0.1.6"))
			time.Sleep(5 * time.Hour)
			if off := r.of("update.not_rolled_back"); len(off) != 1 || off[0]["reason"] != "not_written" || off[0]["from"] != "0.1.4" || off[0]["to"] != "0.1.5" || len(r.of("update.rolled_back")) != 0 {
				t.Fatalf("%s: %v of %v", file, off, r.kinds())
			}
			if starts, _, _ := h.counts(); h.runningVersion() != "0.1.5" || starts < 6 || starts > 2+3*7 || len(vs.Failed()) != 0 {
				t.Fatalf("%s: runs %s after %d starts, failed %v", file, h.runningVersion(), starts, vs.Failed())
			}
			free()
			time.Sleep(31 * time.Second)
			if v5, held := vs.Held(); !held || v5.String() != "0.1.5" || h.runningVersion() != "0.1.4" || len(r.of("update.rolled_back")) != 1 {
				t.Fatalf("%s: held %v, runs %s, reported %v", file, held, h.runningVersion(), r.kinds())
			}
			time.Sleep(3 * time.Hour)
			if h.runningVersion() != "0.1.6" || len(r.of("update.not_rolled_back")) != 1 {
				t.Fatalf("%s: runs %s, reported %v", file, h.runningVersion(), r.kinds())
			}
		})
	}
}

// The same after the health check, also of a repair that is cleared at once.
func TestGoingBackAfterTheCheckIsTriedUntilItIsWritten(t *testing.T) {
	for name, tc := range map[string]struct {
		crashes         bool // 0.1.5, at once
		old, new        time.Duration
		failed, cleared int
	}{
		"silent":               {new: time.Minute, failed: 1},
		"ended by itself":      {crashes: true, failed: 1},
		"a repair, silent too": {old: time.Minute, new: time.Minute, cleared: 1},
	} {
		for _, file := range []string{"current", "update-state.json"} {
			src := offered(t)
			src.on.Store(true)
			var vs *update.Versions
			var free func()
			var stuck atomic.Bool
			h := &standing{fakeHives: &fakeHives{crashing: map[string]bool{"0.1.5": tc.crashes},
				says: map[string]update.Health{"0.1.4": listed(rec("a")), "0.1.5": listed(offline("a", ""))}}, life: func(ver string, _ int) time.Duration {
				if ver == "0.1.5" {
					return tc.new
				}
				return tc.old
			}}
			synctest.Test(t, func(t *testing.T) {
				r := &told{}
				s, store, _ := supervisorWith(t, h.fakeHives, src, func(c *update.SupervisorConfig) {
					c.Pulse, c.Report = h.Pulse, r.report
					c.HealthTimeout, c.Settle, c.Poll, c.Restart = 0, 0, 0, 0
					c.Runner = runnerFunc(func(ctx context.Context, ver update.Version, path string) (update.Process, error) {
						if ver.String() == "0.1.5" && free == nil {
							free = blocked(t, vs, file)
							stuck.Store(true)
						}
						return h.Start(ctx, ver, path)
					})
					c.Health = h.Health
					c.Versions.Intercept(func(written string, write func() error) error {
						err := write()
						if cur, _ := vs.Current(); stuck.Load() && cur.String() != "0.1.5" { // not for a moment (#301)
							t.Errorf("%s, %s: current %v after a write of %s", name, file, cur, written)
						}
						return err
					})
				})
				vs = store
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan struct{})
				go func() { defer close(done); s.Run(ctx) }()
				time.Sleep(90 * time.Minute)
				if off := r.of("update.not_rolled_back"); len(off) != 1 || off[0]["reason"] != "not_written" || len(r.of("update.rolled_back")) != 0 || len(vs.Failed()) != 0 {
					t.Fatalf("%s, %s: %v of %v", name, file, off, r.kinds())
				}
				if cur, err := vs.Current(); err != nil || cur.String() != "0.1.5" {
					t.Fatalf("%s, %s: current %v, %v", name, file, cur, err)
				}
				if n := len(h.startedVersions()); n < 6 { // it runs on, and is watched as any
					t.Fatalf("%s, %s: %d starts", name, file, n)
				}
				time.Sleep(10 * time.Second) // between two probes
				stuck.Store(false)
				free()
				src.release(v(t, "0.1.6"))
				s.CheckNow(ctx) // goes back first, whatever is offered
				started := h.startedVersions()
				if started[len(started)-1] != "0.1.4" || len(vs.Failed()) != tc.failed || vs.Cleared(v(t, "0.1.5")) != tc.cleared || len(r.of("update.rolled_back")) != 1 {
					t.Fatalf("%s, %s: started %v, failed %v, reported %v", name, file, started, vs.Failed(), r.kinds())
				}
				h.crash() // once: what the version left did is not this one's
				time.Sleep(10 * time.Second)
				if slices.Contains(h.startedVersions(), "0.1.6") {
					t.Fatalf("%s, %s: updated as one that keeps stopping: %v", name, file, r.kinds())
				}
				s.AskNow(ctx) // nothing is left to go back to: who asks is answered again
				if k := r.kinds(); k[len(k)-1] != "update.put_off" {
					t.Fatalf("%s, %s: no answer: %v", name, file, r.kinds())
				}
				cancel()
				<-done
			})
		}
	}
}

// While it is tried, the version that failed its check decides nothing about the one
// that was held when it came.
func TestAGoingBackThatWaitsJudgesNothing(t *testing.T) {
	src := offered(t)
	src.release(v(t, "0.1.6"))
	src.on.Store(true)
	h := &standing{fakeHives: &fakeHives{says: map[string]update.Health{"0.1.4": listed(rec("a")), "0.1.6": listed(offline("a", ""))}}, life: always(0)}
	synctest.Test(t, func(t *testing.T) {
		out, r := &lockedBuffer{}, &told{}
		s, vs, _ := supervisorWith(t, h.fakeHives, src, func(c *update.SupervisorConfig) {
			c.Health, c.Pulse, c.Report, c.Logger = h.Health, h.Pulse, r.report, slog.New(slog.NewTextHandler(out, nil))
			c.HealthTimeout, c.Settle, c.Poll, c.Restart = 0, 0, 0, 0
			hung(t, c.Versions)
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		for h.runningVersion() != "0.1.6" {
			time.Sleep(time.Second)
		}
		free := blocked(t, vs, "update-state.json")
		time.Sleep(3 * time.Hour)
		if len(r.of("update.not_rolled_back")) != 1 || h.runningVersion() != "0.1.6" || strings.Contains(out.String(), "is judged") {
			t.Fatalf("runs %s, reported %v", h.runningVersion(), r.kinds())
		}
		if n := len(h.startedVersions()); n != 2 { // it answers, and its other cameras record
			t.Fatalf("%d starts", n)
		}
		free()
		time.Sleep(31 * time.Second)
		if got := vs.Failed(); len(got) != 1 || got[0].String() != "0.1.6" || h.runningVersion() != "0.1.4" {
			t.Fatalf("runs %s, failed %v", h.runningVersion(), got)
		}
		cancel()
		<-done
	})
}

// Nor is anything left to try when that version is found changed and its start went back.
func TestAChangedVersionTakesItsGoingBackWithIt(t *testing.T) {
	src := offered(t)
	src.on.Store(true)
	h := &standing{fakeHives: &fakeHives{says: map[string]update.Health{"0.1.4": listed(rec("a")), "0.1.5": listed(offline("a", ""))}}, life: always(0)}
	synctest.Test(t, func(t *testing.T) {
		r := &told{}
		s, vs, _ := supervisorWith(t, h.fakeHives, src, func(c *update.SupervisorConfig) {
			c.Health, c.Pulse, c.Report = h.Health, h.Pulse, r.report
			c.HealthTimeout, c.Settle, c.Poll, c.Restart = 0, 0, 0, 0
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		for h.runningVersion() != "0.1.5" {
			time.Sleep(time.Second)
		}
		free := blocked(t, vs, "update-state.json")
		time.Sleep(20*time.Minute + 10*time.Second)
		if len(r.of("update.not_rolled_back")) != 1 {
			t.Fatalf("reported %v", r.kinds())
		}
		if err := os.WriteFile(vs.File(v(t, "0.1.5"), "hive"), []byte("changed"), 0o600); err != nil {
			t.Fatal(err)
		}
		free()
		h.crash()
		for h.runningVersion() != "0.1.4" {
			time.Sleep(time.Second)
		}
		src.release(v(t, "0.1.6"))
		s.AskNow(ctx)
		if len(r.of("update.put_off")) != 1 || len(r.of("update.not_rolled_back")) != 1 || len(r.of("update.integrity_failed")) != 1 {
			t.Fatalf("started %v, reported %v", h.startedVersions(), r.kinds())
		}
		cancel()
		<-done
	})
}

type runnerFunc func(context.Context, update.Version, string) (update.Process, error)

func (f runnerFunc) Start(ctx context.Context, ver update.Version, path string) (update.Process, error) {
	return f(ctx, ver, path)
}

// With nothing to go back to the version stays, which is told once, and it does not
// keep newer ones away.
func TestNothingToGoBackTo(t *testing.T) {
	src := offered(t)
	src.on.Store(true)
	h := &standing{life: func(ver string, _ int) time.Duration {
		if ver == "0.1.5" {
			return 7 * time.Minute
		}
		return 0
	}}
	watching(t, h, src, func(vs *update.Versions, r *told) {
		time.Sleep(10 * time.Minute)
		if err := os.RemoveAll(filepath.Dir(vs.File(v(t, "0.1.4"), "hive"))); err != nil {
			t.Fatal(err)
		}
		time.Sleep(6 * time.Hour)
		if off := r.of("update.not_rolled_back"); len(off) != 1 || off[0]["reason"] != "no_version" || len(r.of("update.rolled_back")) != 0 || h.runningVersion() != "0.1.5" {
			t.Fatalf("%v of %v", off, r.kinds())
		}
		src.release(v(t, "0.1.6"))
		time.Sleep(6 * time.Hour)
		if h.runningVersion() != "0.1.6" {
			t.Fatalf("runs %s, reported %v", h.runningVersion(), r.kinds())
		}
	})
}

// The probation is of the version that was installed: when its files changed and the
// one before runs instead, that one is on none.
func TestAChangedVersionTakesItsProbationWithIt(t *testing.T) {
	src := offered(t)
	src.on.Store(true)
	h := &standing{life: func(ver string, _ int) time.Duration {
		if ver == "0.1.4" {
			return 6 * time.Minute
		}
		return 0
	}}
	watching(t, h, src, func(vs *update.Versions, r *told) {
		time.Sleep(5*time.Minute + 30*time.Second)
		if h.runningVersion() != "0.1.5" {
			t.Fatalf("runs %s", h.runningVersion())
		}
		if err := os.WriteFile(vs.File(v(t, "0.1.5"), "hive"), []byte("changed"), 0o600); err != nil {
			t.Fatal(err)
		}
		h.crash()
		time.Sleep(6 * time.Hour)
		if h.runningVersion() != "0.1.4" || len(r.of("update.not_rolled_back"))+len(r.of("update.rolled_back")) != 0 || len(r.of("watchdog.gave_up")) == 0 {
			t.Fatalf("runs %s, reported %v", h.runningVersion(), r.kinds())
		}
	})
}
