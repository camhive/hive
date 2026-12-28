package update_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/camhive/hive/internal/update"
)

// fakeHives runs "versions" as fake processes; a version listed in broken
// starts but never becomes healthy, one in crashing exits at once. says is
// what a version answers besides its version; two cameras recording without.
type fakeHives struct {
	mu       sync.Mutex
	started  []string
	running  string
	broken   map[string]bool
	crashing map[string]bool
	stumbles int           // so many starts of 0.1.4 crash at once, then it runs
	lives    time.Duration // 0.1.4 crashes after this; 0: never
	says     map[string]update.Health
	turnAt   int              // the answer of 0.1.5 at which turn happens to it; 0: never
	turn     func(*fakeHives) // holds the lock
	poses    string           // the version that 0.1.5 answers with, when not its own
	before   string           // the same for 0.1.4
	stopped  int
	aborted  int           // ended for standing still
	clings   time.Duration // how long it takes to end one that stands still
	since    time.Time     // the last start
	last     *fakeProc
}

// crash makes the running fake hive exit.
func (h *fakeHives) crash() {
	h.mu.Lock()
	p := h.last
	h.running = ""
	h.mu.Unlock()
	p.exit <- errors.New("killed")
}

type fakeProc struct {
	h    *fakeHives
	ver  string
	exit chan error
}

func (p *fakeProc) Wait() error { return <-p.exit }
func (p *fakeProc) Stop() error {
	p.h.mu.Lock()
	p.h.stopped++
	if p.h.running == p.ver {
		p.h.running = ""
	}
	p.h.mu.Unlock()
	select {
	case p.exit <- nil:
	default:
	}
	return nil
}

func (p *fakeProc) Abort() bool {
	time.Sleep(p.h.clings)
	p.h.mu.Lock()
	defer p.h.mu.Unlock()
	p.h.aborted++
	p.h.running = ""
	p.exit <- errors.New("quit")
	return true
}

func (h *fakeHives) Start(_ context.Context, v update.Version, _ string) (update.Process, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.started, h.since = append(h.started, v.String()), time.Now()
	p := &fakeProc{h: h, ver: v.String(), exit: make(chan error, 1)}
	h.last = p
	old := v.String() == "0.1.4"
	stumbles := old && h.stumbles > 0
	if stumbles {
		h.stumbles--
	}
	if h.crashing[v.String()] || stumbles {
		p.exit <- errors.New("crashed")
		return p, nil
	}
	if old && h.lives > 0 {
		time.AfterFunc(h.lives, func() {
			select {
			case p.exit <- errors.New("crashed"):
			default: // stopped before
			}
		})
	}
	h.running = v.String()
	return p, nil
}

func (h *fakeHives) Health(context.Context) (update.Health, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.running == "" || h.broken[h.running] {
		return update.Health{}, errors.New("no answer")
	}
	v, _ := update.ParseVersion(h.running)
	if h.turnAt > 0 && h.running == "0.1.5" {
		if h.turnAt--; h.turnAt == 0 {
			h.turn(h)
		}
	}
	said, ok := h.says[h.running]
	if !ok {
		said.Recording = 2
	}
	if h.poses != "" && h.running == "0.1.5" {
		v, _ = update.ParseVersion(h.poses)
	}
	if h.before != "" && h.running == "0.1.4" {
		v, _ = update.ParseVersion(h.before)
	}
	said.Version = v
	return said, nil
}

func (h *fakeHives) runningVersion() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.running
}

// fakeSource offers one bundle and writes its files when downloaded.
type fakeSource struct {
	target update.Target
	err    error
}

func (f *fakeSource) Check(context.Context) (update.Target, error) { return f.target, f.err }
func (f *fakeSource) Fetch(_ context.Context, dst string) error {
	return writeBundle(dst, f.target.Version.String())
}

func writeBundle(dst, tag string) error {
	if err := os.MkdirAll(dst, 0o750); err != nil {
		return err
	}
	for _, n := range update.BundleFiles {
		if err := os.WriteFile(filepath.Join(dst, n), []byte(tag), 0o755); err != nil { //nolint:gosec // test executables
			return err
		}
	}
	return nil
}

func supervisor(t *testing.T, hives *fakeHives, src *fakeSource) (*update.Supervisor, *update.Versions, func() []string) {
	t.Helper()
	return supervisorWith(t, hives, src, nil)
}

var _ update.Channel = (*fakeSource)(nil)

func supervisorWith(t *testing.T, hives *fakeHives, src update.Channel, with func(*update.SupervisorConfig)) (*update.Supervisor, *update.Versions, func() []string) {
	t.Helper()
	dir := t.TempDir()
	vs := update.OpenVersions(dir)
	seed := t.TempDir()
	if err := writeBundle(seed, "0.1.4"); err != nil {
		t.Fatal(err)
	}
	if err := vs.Seed(v(t, "0.1.4"), seed); err != nil {
		t.Fatal(err)
	}
	var events []string
	var mu sync.Mutex
	cfg := update.SupervisorConfig{
		Versions: vs, Runner: hives, Health: hives.Health,
		Policy: func() update.Policy { return update.Policy{Mode: update.Automatic, Window: update.AllDay, Source: src} },
		Hive:   "hv_1", Updater: v(t, "0.1.4"),
		CheckEvery: time.Hour, HealthTimeout: 300 * time.Millisecond, Poll: 10 * time.Millisecond, Restart: 10 * time.Millisecond,
		Settle: time.Nanosecond,
		Report: func(kind string, data map[string]any) { mu.Lock(); events = append(events, kind); mu.Unlock() },
	}
	if with != nil {
		with(&cfg)
	}
	s := update.NewSupervisor(cfg)
	return s, vs, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), events...) }
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestHealthyUpdateIsCommitted(t *testing.T) {
	hives := &fakeHives{}
	s, vs, events := supervisor(t, hives, &fakeSource{target: update.Target{Version: v(t, "0.1.5"), Rollout: 100}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	eventually(t, func() bool { return hives.runningVersion() == "0.1.5" })
	eventually(t, func() bool { cur, _ := vs.Current(); return cur.String() == "0.1.5" && len(events()) > 0 })
	if events()[0] != "update.applied" {
		t.Fatalf("events = %v", events())
	}
}

// ADR-0005/0018: a version that does not become healthy in time is rolled
// back, marked failed and not tried again.
func TestUnhealthyUpdateRollsBackAndIsNotRetried(t *testing.T) {
	hives := &fakeHives{broken: map[string]bool{"0.1.5": true}}
	s, vs, events := supervisor(t, hives, &fakeSource{target: update.Target{Version: v(t, "0.1.5"), Rollout: 100}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	eventually(t, func() bool { return len(events()) > 0 })
	eventually(t, func() bool { return hives.runningVersion() == "0.1.4" })
	if cur, _ := vs.Current(); cur.String() != "0.1.4" || events()[0] != "update.rolled_back" {
		t.Fatalf("current %v events %v", cur, events())
	}
	if f := vs.Failed(); len(f) != 1 || f[0].String() != "0.1.5" {
		t.Fatalf("failed = %v", f)
	}
	s.CheckNow(ctx)
	if n := count(hives, "0.1.5"); n != 1 {
		t.Fatalf("0.1.5 started %d times", n)
	}
}

// A version that keeps crashing right after the switch rolls back too.
func TestCrashingUpdateRollsBack(t *testing.T) {
	hives := &fakeHives{crashing: map[string]bool{"0.1.5": true}}
	s, vs, events := supervisor(t, hives, &fakeSource{target: update.Target{Version: v(t, "0.1.5"), Rollout: 100}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	eventually(t, func() bool { return len(events()) > 0 && hives.runningVersion() == "0.1.4" })
	if cur, _ := vs.Current(); cur.String() != "0.1.4" {
		t.Fatalf("current %v", cur)
	}
}

// The running hive is restarted when it dies, without any update.
func TestCrashedHiveIsRestarted(t *testing.T) {
	hives := &fakeHives{}
	s, _, _ := supervisor(t, hives, &fakeSource{err: errors.New("offline")})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	eventually(t, func() bool { return hives.runningVersion() == "0.1.4" })
	hives.crash()
	eventually(t, func() bool { return count(hives, "0.1.4") >= 2 })
	cancel()
}

func count(h *fakeHives, ver string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, s := range h.started {
		if s == ver {
			n++
		}
	}
	return n
}

// Manual mode installs only when the owner asks (`hive update`).
func TestManualModeInstallsOnlyWhenAsked(t *testing.T) {
	hives := &fakeHives{}
	src := &fakeSource{target: update.Target{Version: v(t, "0.1.5"), Rollout: 100}}
	s, vs, events := supervisorWith(t, hives, src, func(c *update.SupervisorConfig) {
		c.Policy = func() update.Policy { return update.Policy{Mode: update.Manual, Window: update.AllDay, Source: src} }
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	eventually(t, func() bool { e := events(); return len(e) > 0 && e[0] == "update.available" })
	s.CheckNow(ctx)
	if cur, _ := vs.Current(); cur.String() != "0.1.4" {
		t.Fatalf("installed without being asked: %v", cur)
	}
	s.AskNow(ctx)
	eventually(t, func() bool { return hives.runningVersion() == "0.1.5" })
}

// Without a channel (a dev build, or no trusted root) the updater only
// keeps the hive running.
func TestWithoutAChannelTheHiveJustRuns(t *testing.T) {
	hives := &fakeHives{}
	s, _, _ := supervisorWith(t, hives, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	eventually(t, func() bool { return hives.runningVersion() == "0.1.4" })
	s.CheckNow(ctx)
	s.AskNow(ctx)
}

// #82: the owner changes mode, window and channel in the app; the updater
// asks for its policy at every check, so the next check follows them
// without a restart.
func TestChangedSettingsApplyAtTheNextCheck(t *testing.T) {
	hives := &fakeHives{}
	stable := &fakeSource{target: update.Target{Version: v(t, "0.1.5"), Rollout: 100}}
	beta := &fakeSource{target: update.Target{Version: v(t, "0.1.6-beta.1"), Rollout: 100}}
	var mu sync.Mutex
	policy := update.Policy{Mode: update.Manual, Window: update.AllDay, Source: stable}
	set := func(change func(*update.Policy)) { mu.Lock(); change(&policy); mu.Unlock() }
	s, vs, events := supervisorWith(t, hives, nil, func(c *update.SupervisorConfig) {
		c.Policy = func() update.Policy { mu.Lock(); defer mu.Unlock(); return policy }
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	eventually(t, func() bool { e := events(); return len(e) > 0 && e[0] == "update.available" })

	night, _ := update.ParseWindow("02:00-02:01")
	set(func(p *update.Policy) { p.Mode, p.Window = update.Automatic, night })
	s.CheckNow(ctx)
	if cur, _ := vs.Current(); cur.String() != "0.1.4" && !night.Contains(time.Now()) {
		t.Fatalf("installed outside the new window: %v", cur)
	}

	set(func(p *update.Policy) { p.Window, p.Source = update.AllDay, beta })
	s.CheckNow(ctx)
	eventually(t, func() bool { return hives.runningVersion() == "0.1.6-beta.1" })
	if cur, _ := vs.Current(); cur.String() != "0.1.6-beta.1" {
		t.Fatalf("current = %v", cur)
	}
}

// In automatic mode a version waiting for the window is reported once, so
// the owner sees it waiting instead of "no update".
func TestAWaitingUpdateIsReportedOnce(t *testing.T) {
	hives := &fakeHives{}
	src := &fakeSource{target: update.Target{Version: v(t, "0.1.5"), Rollout: 100}}
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	night, _ := update.ParseWindow("02:00-05:00")
	s, vs, events := supervisorWith(t, hives, src, func(c *update.SupervisorConfig) {
		c.Policy = func() update.Policy { return update.Policy{Mode: update.Automatic, Window: night, Source: src} }
		c.Now = func() time.Time { return now }
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	eventually(t, func() bool { return len(events()) > 0 })
	s.CheckNow(ctx)
	if e := events(); len(e) != 1 || e[0] != "update.available" {
		t.Fatalf("events = %v", e)
	}
	if cur, _ := vs.Current(); cur.String() != "0.1.4" {
		t.Fatalf("installed outside the window: %v", cur)
	}
}
