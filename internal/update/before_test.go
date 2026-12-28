package update_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/camhive/hive/internal/update"
)

// told collects what the supervisor reports.
type told struct {
	mu   sync.Mutex
	kind []string
	data []map[string]any
}

func (r *told) report(kind string, data map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.kind, r.data = append(r.kind, kind), append(r.data, data)
}

// of are the reports of a kind, so far.
func (r *told) of(kind string) (out []map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, k := range r.kind {
		if k == kind {
			out = append(out, r.data[i])
		}
	}
	return out
}

// updating runs a supervisor on 0.1.4 that is offered 0.1.5 until the test ends.
func updating(t *testing.T, hives *fakeHives, target update.Target, with func(*update.SupervisorConfig)) (*update.Supervisor, *update.Versions, *told) {
	t.Helper()
	target.Version, target.Rollout = v(t, "0.1.5"), 100
	r := &told{}
	s, vs, _ := supervisorWith(t, hives, &fakeSource{target: target}, func(c *update.SupervisorConfig) {
		c.HealthTimeout, c.Report = 100*time.Millisecond, r.report
		if with != nil {
			with(c)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return s, vs, r
}

// ADR-0018, amendment 2026-12-26, point 6: a new version is judged by what the
// old one says, so without an answer that says which cameras record there is no
// update. In every case here the new version records nothing, and stayed before.
func TestNoUpdateBeforeTheOldHiveCanSayWhichCamerasRecord(t *testing.T) {
	broken := listed(offline("a", "no_video"))
	for name, tc := range map[string]struct {
		hives  *fakeHives
		settle time.Duration
	}{
		"it is silent":                        {&fakeHives{broken: map[string]bool{"0.1.4": true}}, 1},
		"another answers":                     {&fakeHives{before: "0.1.3"}, 1},
		"it waits for its disk":               {&fakeHives{says: map[string]update.Health{"0.1.4": {WaitsForDisk: true}}}, 1},
		"it has just started":                 {&fakeHives{says: map[string]update.Health{"0.1.4": listed(offline("a", ""))}}, time.Hour},
		"it has no list and has just started": {&fakeHives{says: map[string]update.Health{"0.1.4": {}}}, time.Hour},
	} {
		for _, security := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, security %v", name, security), func(t *testing.T) {
				hives := &fakeHives{says: map[string]update.Health{"0.1.4": tc.hives.says["0.1.4"], "0.1.5": broken}, broken: tc.hives.broken, before: tc.hives.before}
				s, vs, r := updating(t, hives, update.Target{Security: security}, func(c *update.SupervisorConfig) { c.Settle = tc.settle })
				s.CheckNow(t.Context())
				s.AskNow(t.Context())
				if cur, _ := vs.Current(); cur.String() != "0.1.4" || count(hives, "0.1.5") != 0 || count(hives, "0.1.4") != 1 || len(vs.Failed()) != 0 {
					t.Fatalf("current %v, started %v, reported %v", cur, hives.started, r.kind)
				}
			})
		}
	}
}

// A camera that the old hive has not tried yet puts the update off, for a while:
// the disk may just have come back. One that is never tried does not hold
// updates back for good.
func TestAnUntriedCameraPutsAnUpdateOffOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		later         update.Camera // what the old hive says of it at the second try
		want, without string
	}{
		"then it records":    {rec("a"), "update.rolled_back", "update.applied"},
		"it is never tried":  {offline("a", ""), "update.applied", "update.rolled_back"},
		"it is out of reach": {offline("a", "unreachable"), "update.applied", "update.rolled_back"},
	} {
		t.Run(name, func(t *testing.T) {
			hives := &fakeHives{says: map[string]update.Health{"0.1.4": listed(tc.later), "0.1.5": listed(offline("a", "no_video"))}}
			src := &fakeSource{target: update.Target{Version: v(t, "0.1.5"), Rollout: 100}}
			checks := 0
			_, _, r := updating(t, hives, update.Target{}, func(c *update.SupervisorConfig) {
				c.Policy = func() update.Policy {
					checks++
					return update.Policy{Mode: update.Automatic, Window: update.AllDay, Source: src}
				}
				c.Health = func(ctx context.Context) (update.Health, error) {
					h, err := hives.Health(ctx)
					if checks == 1 && hives.runningVersion() == "0.1.4" {
						h = listed(offline("a", ""))
						h.Version = v(t, "0.1.4")
					}
					return h, err
				}
			})
			eventually(t, func() bool { return len(r.of(tc.want)) == 1 })
			if len(r.of(tc.without)) != 0 || len(r.of("update.put_off")) != 0 { // nobody asked: the service log has it
				t.Fatalf("reported %v", r.kind)
			}
		})
	}
}

// One that it tried and does not reach is an answer.
func TestACameraOutOfReachPutsNothingOff(t *testing.T) {
	hives := &fakeHives{says: map[string]update.Health{"0.1.4": listed(offline("a", "unreachable")), "0.1.5": listed(offline("a", "unreachable"))}}
	var log bytes.Buffer // written by Run alone, which CheckNow waits for
	s, _, r := updating(t, hives, update.Target{}, func(c *update.SupervisorConfig) { c.Logger = slog.New(slog.NewTextHandler(&log, nil)) })
	s.CheckNow(t.Context())
	if len(r.of("update.applied")) != 1 || strings.Contains(log.String(), "put off") {
		t.Fatalf("reported %v\n%s", r.kind, log.String())
	}
}

// Who asks for an update right after a start is told that the hive has just
// started and when it goes on, and need not ask again.
func TestAnUpdateAskedForTooEarlyIsPutOffAndThenInstalled(t *testing.T) {
	const settle = 400 * time.Millisecond
	hives := &fakeHives{}
	src := &fakeSource{target: update.Target{Version: v(t, "0.1.5"), Rollout: 100}}
	newer := &fakeSource{target: update.Target{Version: v(t, "0.1.6"), Rollout: 100}}
	var next atomic.Bool
	start := time.Now()
	s, vs, r := updating(t, hives, update.Target{}, func(c *update.SupervisorConfig) {
		c.Settle, c.HealthTimeout = 0, settle // the default: as long as a new version gets
		c.Policy = func() update.Policy {
			if next.Load() {
				return update.Policy{Mode: update.Manual, Window: update.AllDay, Source: newer}
			}
			return update.Policy{Mode: update.Manual, Window: update.AllDay, Source: src}
		}
	})
	s.AskNow(t.Context())
	off := r.of("update.put_off")
	if len(off) != 1 || off[0]["running"] != "0.1.4" || off[0]["offered"] != "0.1.5" || off[0]["reason"] != "starting" {
		t.Fatalf("reported %v %v", r.kind, off)
	}
	if until, err := time.Parse(time.RFC3339Nano, fmt.Sprint(off[0]["until"])); err != nil || until.Before(start.Add(settle)) || until.After(time.Now().Add(settle)) {
		t.Fatalf("until %v, %v", off[0]["until"], err)
	}
	s.CheckNow(t.Context()) // one that nobody asked for does not forget it
	eventually(t, func() bool { return len(r.of("update.applied")) == 1 })
	if took := time.Since(start); took < settle {
		t.Fatalf("installed after %v", took)
	}
	time.Sleep(settle) // what was asked for is done: the next version waits to be asked for
	next.Store(true)
	s.CheckNow(t.Context())
	if cur, _ := vs.Current(); cur.String() != "0.1.5" {
		t.Fatalf("installed %v, which nobody asked for", cur)
	}
}

// The five minutes are those of the process that runs: a hive that crashed has
// just started.
func TestACrashStartsTheWaitAnew(t *testing.T) {
	hives := &fakeHives{}
	s, _, r := updating(t, hives, update.Target{}, func(c *update.SupervisorConfig) { c.Settle = time.Hour })
	s.AskNow(t.Context())
	hives.crash()
	eventually(t, func() bool { return count(hives, "0.1.4") == 2 && hives.runningVersion() == "0.1.4" })
	again := time.Now()
	s.AskNow(t.Context())
	off := r.of("update.put_off")
	if len(off) != 2 {
		t.Fatalf("reported %v", r.kind)
	}
	first, _ := time.Parse(time.RFC3339Nano, fmt.Sprint(off[0]["until"]))
	second, _ := time.Parse(time.RFC3339Nano, fmt.Sprint(off[1]["until"]))
	if second.Sub(first) < 10*time.Millisecond || second.Before(again.Add(time.Hour-time.Second)) { // the pause before a restart
		t.Fatalf("until %v, after the crash until %v", first, second)
	}
}

// A hive that does not answer is news, once per version; who asks is always told.
// When it answers again the next check installs.
func TestASilentHiveIsReportedOnceAndUpdatedWhenItAnswers(t *testing.T) {
	hives := &fakeHives{broken: map[string]bool{"0.1.4": true}}
	s, _, r := updating(t, hives, update.Target{}, nil)
	s.CheckNow(t.Context())
	s.CheckNow(t.Context())
	if off := r.of("update.put_off"); len(off) != 1 || off[0]["reason"] != "no_answer" {
		t.Fatalf("reported %v %v", r.kind, off)
	}
	s.AskNow(t.Context())
	if off := r.of("update.put_off"); len(off) != 2 {
		t.Fatalf("who asked was not told: %v", r.kind)
	}
	hives.mu.Lock()
	hives.broken = nil
	hives.mu.Unlock()
	s.CheckNow(t.Context())
	if len(r.of("update.applied")) != 1 {
		t.Fatalf("reported %v", r.kind)
	}
}

// So is one that waits for its data disk, until when at the latest too: nobody
// else tells the owner why no update comes. Asked for once, it is told once.
func TestAHiveThatWaitsForItsDiskIsReportedOnce(t *testing.T) {
	for _, asks := range []bool{false, true} {
		hives := &fakeHives{says: map[string]update.Health{"0.1.4": {WaitsForDisk: true}}}
		s, _, r := updating(t, hives, update.Target{}, func(c *update.SupervisorConfig) { c.Look = time.Minute })
		s.CheckNow(t.Context())
		want := 1
		if asks {
			s.AskNow(t.Context())
			want = 2
		}
		s.CheckNow(t.Context())
		s.CheckNow(t.Context())
		off := r.of("update.put_off")
		if len(off) != want || off[0]["reason"] != "disk" || off[0]["offered"] != "0.1.5" {
			t.Fatalf("asked %v: reported %v %v", asks, r.kind, off)
		}
		day := 288 * time.Minute // of looks
		if until, err := time.Parse(time.RFC3339Nano, fmt.Sprint(off[0]["until"])); err != nil || time.Until(until) > day || time.Until(until) < day-time.Minute {
			t.Fatalf("until %v, %v", off[0]["until"], err)
		}
	}
}

// slowSource lets something happen while the update is downloaded.
type slowSource struct {
	fakeSource
	meanwhile func()
}

func (f *slowSource) Fetch(ctx context.Context, dst string) error {
	f.meanwhile()
	return f.fakeSource.Fetch(ctx, dst)
}

// The answer that counts is the one right before the switch.
func TestAHiveThatFallsSilentDuringTheDownloadIsNotUpdated(t *testing.T) {
	hives := &fakeHives{}
	src := &slowSource{fakeSource{target: update.Target{Version: v(t, "0.1.5"), Rollout: 100}}, func() {
		hives.mu.Lock()
		defer hives.mu.Unlock()
		hives.broken = map[string]bool{"0.1.4": true}
	}}
	s, _, r := updating(t, hives, update.Target{}, func(c *update.SupervisorConfig) {
		c.Policy = func() update.Policy { return update.Policy{Mode: update.Automatic, Window: update.AllDay, Source: src} }
	})
	s.CheckNow(t.Context())
	if len(r.of("update.put_off")) != 1 || count(hives, "0.1.5") != 0 || hives.stopped != 0 {
		t.Fatalf("reported %v, started %v, stopped %d", r.kind, hives.started, hives.stopped)
	}
}

// Without an answer there is no download either: it would be one every hour.
func TestASilentHiveDownloadsNothing(t *testing.T) {
	fetched := 0
	src := &slowSource{fakeSource{target: update.Target{Version: v(t, "0.1.5"), Rollout: 100}}, func() { fetched++ }}
	s, _, _ := updating(t, &fakeHives{broken: map[string]bool{"0.1.4": true}}, update.Target{}, func(c *update.SupervisorConfig) {
		c.Policy = func() update.Policy { return update.Policy{Mode: update.Automatic, Window: update.AllDay, Source: src} }
	})
	s.CheckNow(t.Context())
	if fetched != 0 {
		t.Fatalf("downloaded %d times", fetched)
	}
}
