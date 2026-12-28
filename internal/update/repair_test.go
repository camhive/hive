package update_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/camhive/hive/internal/update"
)

// ADR-0018, amendment 2026-12-26, point 7: an old version that does not work
// never says which cameras record, and must not keep itself from the version
// that repairs it. That one is kept without comparing cameras, and says so.

func TestAHiveThatKeepsCrashingGetsItsRepair(t *testing.T) {
	const settle = 400 * time.Millisecond
	for name, lives := range map[string]time.Duration{"at once": 0, "each time after a while": 250 * time.Millisecond} {
		for _, security := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				hives := &fakeHives{crashing: map[string]bool{"0.1.4": lives == 0}, lives: lives,
					says: map[string]update.Health{"0.1.4": listed(rec("a")), "0.1.5": listed(offline("a", "no_video"))}}
				start := time.Now()
				_, vs, r := updating(t, hives, update.Target{Security: security}, func(c *update.SupervisorConfig) { c.Settle = settle })
				eventually(t, func() bool { return len(r.of("update.applied")) == 1 })
				if d := r.of("update.applied")[0]; d["not_compared"] != "crashing" || d["from"] != "0.1.4" || d["to"] != "0.1.5" {
					t.Fatalf("applied %v", d)
				}
				// Not before it has gone on for as long as a hive gets, and three times.
				if took, n := time.Since(start), count(hives, "0.1.4"); took < settle || n < 3 || lives > 0 && n != 3 {
					t.Fatalf("after %v and %d starts", took, n)
				}
				time.Sleep(50 * time.Millisecond) // the pause before a restart, and more
				if cur, _ := vs.Current(); cur.String() != "0.1.5" || count(hives, "0.1.5") != 1 || len(r.of("update.rolled_back")) != 0 {
					t.Fatalf("current %v, started %v, reported %v", cur, hives.started, r.kind)
				}
			})
		}
	}
}

// A hive that stumbles at a start, however often, and then runs is no such case:
// its cameras decide.
func TestAHiveThatStumblesAndThenRunsIsComparedAsAnyOther(t *testing.T) {
	for _, stumbles := range []int{2, 5} {
		hives := &fakeHives{stumbles: stumbles, says: map[string]update.Health{"0.1.4": listed(rec("a")), "0.1.5": listed(offline("a", "no_video"))}}
		s, _, r := updating(t, hives, update.Target{}, func(c *update.SupervisorConfig) { c.Settle = 400 * time.Millisecond })
		eventually(t, func() bool { return count(hives, "0.1.4") == stumbles+1 })
		s.AskNow(t.Context()) // too early, whatever happened before
		if off := r.of("update.put_off"); len(off) != 1 || off[0]["reason"] != "starting" || count(hives, "0.1.5") != 0 {
			t.Fatalf("%d stumbles: reported %v %v", stumbles, r.kind, off)
		}
		eventually(t, func() bool { return len(r.of("update.rolled_back")) == 1 })
		if len(r.of("update.applied")) != 0 {
			t.Fatalf("%d stumbles: reported %v", stumbles, r.kind)
		}
	}
}

// A crash loop asks for the update again and again, but not at every crash.
func TestACrashLoopDoesNotFloodTheChannel(t *testing.T) {
	const settle = 100 * time.Millisecond
	hives := &fakeHives{crashing: map[string]bool{"0.1.4": true}}
	var checks atomic.Int64
	start := time.Now()
	updating(t, hives, update.Target{}, func(c *update.SupervisorConfig) {
		c.Settle = settle
		c.Policy = func() update.Policy {
			checks.Add(1)
			return update.Policy{Mode: update.Automatic, Window: update.AllDay, Source: &fakeSource{err: errors.New("offline")}}
		}
	})
	eventually(t, func() bool { return count(hives, "0.1.4") > 40 })
	if n, most := checks.Load(), 2+int64(time.Since(start)/settle); n < 2 || n > most {
		t.Fatalf("%d checks, want 2 to %d", n, most)
	}
}

// Runs that last long enough and end are no crash loop, also when nothing was
// heard of the hive.
func TestRunsLongerThanTheCheckAreNoCrashLoop(t *testing.T) {
	hives := &fakeHives{broken: map[string]bool{"0.1.4": true}, lives: 80 * time.Millisecond}
	_, _, r := updating(t, hives, update.Target{}, func(c *update.SupervisorConfig) { c.Settle = 40 * time.Millisecond })
	eventually(t, func() bool { return count(hives, "0.1.4") > 6 })
	if len(r.of("update.applied")) != 0 || count(hives, "0.1.5") != 0 {
		t.Fatalf("reported %v", r.kind)
	}
}

// While it starts a hive may be silent as long as it likes.
func TestSilenceDuringTheStartIsNotHeldAgainstAHive(t *testing.T) {
	hives := &fakeHives{broken: map[string]bool{"0.1.4": true}}
	_, _, r := updating(t, hives, update.Target{}, func(c *update.SupervisorConfig) {
		c.Settle, c.Look = 500*time.Millisecond, 10*time.Millisecond
	})
	eventually(t, func() bool { return len(r.of("update.put_off")) == 1 }) // when the start is over
	if d := r.of("update.put_off")[0]; d["reason"] != "no_answer" || count(hives, "0.1.5") != 0 {
		t.Fatalf("reported %v %v", r.kind, d)
	}
}

func TestASilentHiveGetsItsRepairAfterTwoHoursOfLooks(t *testing.T) {
	const look = 5 * time.Millisecond
	hives := &fakeHives{broken: map[string]bool{"0.1.4": true}, says: map[string]update.Health{"0.1.5": listed(offline("a", "no_video"))}}
	var fetched time.Time
	src := &slowSource{fakeSource{target: update.Target{Version: v(t, "0.1.5"), Rollout: 100}}, func() { fetched = time.Now() }}
	start := time.Now()
	s, vs, r := updating(t, hives, update.Target{}, func(c *update.SupervisorConfig) {
		c.Look = look
		c.Policy = func() update.Policy { return update.Policy{Mode: update.Automatic, Window: update.AllDay, Source: src} }
	})
	for range 30 { // asking does not make it shorter
		s.AskNow(t.Context())
	}
	if time.Since(start) < 24*look && len(r.of("update.applied")) != 0 {
		t.Fatalf("reported %v", r.kind)
	}
	eventually(t, func() bool { s.CheckNow(t.Context()); return len(r.of("update.applied")) == 1 })
	if d := r.of("update.applied")[0]; d["not_compared"] != "no_answer" {
		t.Fatalf("applied %v", d)
	}
	if took := fetched.Sub(start); took < 23*look { // a ticker may be a little early
		t.Fatalf("after %v", took)
	}
	if cur, _ := vs.Current(); cur.String() != "0.1.5" {
		t.Fatalf("current %v, reported %v", cur, r.kind)
	}
}

// A hive that waits for its data disk records nothing, and that the disk is
// missing is its own judgement. After a day of that it gets the update, by
// itself; an answer lost on the way does not make the day longer.
func TestAHiveThatWaitsForItsDiskGetsItsUpdateAfterADayOfLooks(t *testing.T) {
	const look = 2 * time.Millisecond
	for name, tc := range map[string]struct{ silent, security bool }{"always": {}, "with gaps": {silent: true}, "a security release": {security: true}} {
		t.Run(name, func(t *testing.T) {
			hives := &fakeHives{says: map[string]update.Health{"0.1.4": {WaitsForDisk: true}, "0.1.5": {WaitsForDisk: true}}}
			var asked atomic.Int64
			start := time.Now()
			_, vs, r := updating(t, hives, update.Target{Security: tc.security}, func(c *update.SupervisorConfig) {
				c.Look = look
				if tc.silent { // also at a check: the next one comes in an hour
					c.CheckEvery = 20 * time.Millisecond
				}
				c.Health = func(ctx context.Context) (update.Health, error) {
					if n := asked.Add(1); tc.silent && n > 1 && n%10 == 0 {
						return update.Health{}, errors.New("no answer")
					}
					return hives.Health(ctx)
				}
			})
			eventually(t, func() bool { return len(r.of("update.applied")) == 1 })
			if d := r.of("update.applied")[0]; d["not_compared"] != "waits_for_disk" {
				t.Fatalf("applied %v", d)
			}
			// The check of the new version took 100 ms of it.
			if took := time.Since(start) - 100*time.Millisecond; took < 287*look {
				t.Fatalf("after %v", took)
			}
			if off := r.of("update.put_off"); len(off) == 0 || off[0]["reason"] != "disk" {
				t.Fatalf("reported %v %v", r.kind, off)
			}
			if cur, _ := vs.Current(); cur.String() != "0.1.5" {
				t.Fatalf("current %v", cur)
			}
		})
	}
}

// What was held against the old version is not held against the new one: it falls
// silent, or waits for its disk, right after it was kept, before anybody looked.
func TestAKeptVersionStartsWithACleanSlate(t *testing.T) {
	disk := update.Health{WaitsForDisk: true}
	for reason, hives := range map[string]*fakeHives{
		"no_answer": {broken: map[string]bool{"0.1.4": true}},
		"disk":      {says: map[string]update.Health{"0.1.4": disk, "0.1.5": disk}},
	} {
		t.Run(reason, func(t *testing.T) {
			first := &fakeSource{target: update.Target{Version: v(t, "0.1.5"), Rollout: 100}}
			newer := &fakeSource{target: update.Target{Version: v(t, "0.1.6"), Rollout: 100}}
			var kept atomic.Bool
			r := &told{}
			s, _, _ := updating(t, hives, update.Target{}, func(c *update.SupervisorConfig) {
				c.Look = 3 * time.Millisecond
				c.Report = func(kind string, data map[string]any) { // before Run does anything else
					if kind == "update.applied" {
						hives.mu.Lock()
						hives.broken = map[string]bool{"0.1.5": reason == "no_answer"}
						hives.mu.Unlock()
						kept.Store(true)
					}
					r.report(kind, data)
				}
				c.Policy = func() update.Policy {
					if kept.Load() {
						return update.Policy{Mode: update.Automatic, Window: update.AllDay, Source: newer}
					}
					return update.Policy{Mode: update.Automatic, Window: update.AllDay, Source: first}
				}
			})
			eventually(t, func() bool { s.CheckNow(t.Context()); return kept.Load() })
			s.AskNow(t.Context())
			off := r.of("update.put_off")
			if last := off[len(off)-1]; last["offered"] != "0.1.6" || last["reason"] != reason || count(hives, "0.1.6") != 0 {
				t.Fatalf("reported %v, last put off %v", r.kind, last)
			}
		})
	}
}

// One answer in between and the looks count from the start again. That it waits
// for its disk ends a silence too; only another answer ends that waiting.
func TestAHiveThatAnswersNowAndThenIsNotGivenUp(t *testing.T) {
	waits, silent := update.Health{WaitsForDisk: true}, errors.New("no answer")
	for name, tc := range map[string]struct {
		every  int64 // the look that is answered differently
		then   update.Health
		other  update.Health
		err    error
		reason string
	}{
		"silent, but for an answer now and then":          {20, listed(rec("a")), update.Health{}, silent, "no_answer"},
		"silent, but for waiting for its disk":            {20, waits, update.Health{}, silent, "no_answer"},
		"waits for its disk, which is there now and then": {200, listed(rec("a")), waits, nil, "disk"},
	} {
		t.Run(name, func(t *testing.T) {
			hives := &fakeHives{}
			src := &fakeSource{target: update.Target{Version: v(t, "0.1.5"), Rollout: 100}}
			var looks atomic.Int64
			s, _, r := updating(t, hives, update.Target{}, func(c *update.SupervisorConfig) {
				c.Look = 2 * time.Millisecond
				c.Policy = func() update.Policy { return update.Policy{Mode: update.Manual, Window: update.AllDay, Source: src} }
				c.Health = func(context.Context) (update.Health, error) {
					h, err := tc.other, tc.err
					if looks.Add(1)%tc.every == 0 {
						h, err = tc.then, nil
					}
					h.Version = v(t, "0.1.4")
					return h, err
				}
			})
			eventually(t, func() bool { n := looks.Load(); return n > 3*tc.every && n%tc.every > 0 && n%tc.every < tc.every/2 })
			s.AskNow(t.Context())
			if off := r.of("update.put_off"); len(off) != 1 || off[0]["reason"] != tc.reason || count(hives, "0.1.5") != 0 {
				t.Fatalf("after %d looks: reported %v %v", looks.Load(), r.kind, off)
			}
		})
	}
}

// Without cameras to compare the new version has to stay up for the whole
// check and answer at its end. One that does not is taken back and not tried
// again, or a broken release would go round for ever.
func TestARepairThatDoesNotWorkEitherIsTakenBackOnce(t *testing.T) {
	const check = 100 * time.Millisecond
	for name, tc := range map[string]*fakeHives{
		"it crashes at once":        {crashing: map[string]bool{"0.1.4": true, "0.1.5": true}},
		"it crashes after a while":  {crashing: map[string]bool{"0.1.4": true}, turnAt: 4, turn: func(h *fakeHives) { h.last.exit <- errors.New("crashed") }},
		"it never answers":          {crashing: map[string]bool{"0.1.4": true}, broken: map[string]bool{"0.1.5": true}},
		"it falls silent":           {crashing: map[string]bool{"0.1.4": true}, turnAt: 4, turn: func(h *fakeHives) { h.broken = map[string]bool{"0.1.5": true} }},
		"it answers as another one": {crashing: map[string]bool{"0.1.4": true}, poses: "0.1.4"},
	} {
		t.Run(name, func(t *testing.T) {
			s, vs, r := updating(t, tc, update.Target{}, func(c *update.SupervisorConfig) { c.Settle, c.HealthTimeout = check, check })
			eventually(t, func() bool { return len(r.of("update.rolled_back")) == 1 })
			if d := r.of("update.rolled_back")[0]; d["cameras"] != nil {
				t.Fatalf("rolled back %v", d)
			}
			had := count(tc, "0.1.4")
			eventually(t, func() bool { return count(tc, "0.1.4") > had+15 }) // it crashes on, past the next decision
			s.AskNow(t.Context())
			if f := vs.Failed(); len(f) != 1 || f[0].String() != "0.1.5" || count(tc, "0.1.5") != 1 || slices.Contains(r.kind, "update.applied") {
				t.Fatalf("failed %v, started %v, reported %v", f, tc.started, r.kind)
			}
		})
	}
}
