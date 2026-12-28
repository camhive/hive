package update_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/camhive/hive/internal/update"
)

// listed is what a Hive that lists its cameras answers. Of the two rules it has
// only the other one than ruledOut.
func listed(cams ...update.Camera) update.Health {
	return ruled([]string{"login_downgrade"}, cams...)
}

// ruled is the same of one with these rules; nil: it does not say.
func ruled(rules []string, cams ...update.Camera) update.Health {
	h := update.Health{Rules: rules, Cameras: append([]update.Camera{}, cams...)}
	for _, c := range cams {
		if c.State == update.CameraRecording {
			h.Recording++
		}
	}
	return h
}

func rec(id string) update.Camera { return update.Camera{ID: id, State: update.CameraRecording} }
func ruledOut(id string) update.Camera {
	return update.Camera{ID: id, State: update.CameraRefused, Reason: "redirect", Rule: "redirect"}
}
func offline(id, reason string) update.Camera {
	return update.Camera{ID: id, State: update.CameraOffline, Reason: reason}
}

// ADR-0018, amendment 2026-12-26 (#252): the new version is kept when every
// camera that recorded before records, or is one that it refuses by a rule that
// the old version did not have. The report of a rollback is what the hive reads from the journal: JSON.
func TestAnUpdateIsJudgedByTheCamerasThatRecordedBefore(t *testing.T) {
	const applied, back = "update.applied", "update.rolled_back"
	count := func(n int) update.Health { return update.Health{Recording: n} } // up to v0.1.13: no list
	both := []string{"login_downgrade", "redirect"}
	const sameRule = `[{"camera":"b","reason":"redirect","same_rule":true}]`
	downgraded := update.Camera{ID: "b", State: update.CameraRefused, Reason: "login_downgrade", Rule: "login_downgrade"}
	stricter := update.Camera{ID: "a", State: update.CameraRefused, Reason: "redirect", Rule: "redirect-2"}
	nameless := update.Camera{ID: "a", State: update.CameraRefused, Reason: "redirect"}
	for name, tc := range map[string]struct {
		before, after update.Health
		want          string
		cameras       string // of the report
	}{
		"all record":                         {listed(rec("a"), rec("b")), listed(rec("a"), rec("b")), applied, ""},
		"one is refused":                     {listed(rec("a"), rec("b")), listed(rec("a"), ruledOut("b")), applied, ""},
		"the only one is refused":            {listed(rec("a")), listed(ruledOut("a")), applied, ""},
		"refused by a rule of both":          {ruled(both, rec("a"), rec("b")), ruled(both, rec("a"), ruledOut("b")), back, sameRule},
		"refused, nothing records any more":  {ruled(both, rec("b")), ruled(both, ruledOut("b")), back, sameRule},
		"one rule is new, one of both":       {listed(rec("a"), rec("b")), ruled(both, ruledOut("a"), downgraded), back, `[{"camera":"b","reason":"login_downgrade","same_rule":true}]`},
		"the rule got stricter and new name": {ruled(both, rec("a")), listed(stricter), applied, ""},
		"the old one has no rules":           {ruled([]string{}, rec("a")), listed(ruledOut("a")), applied, ""},
		"the old one does not say its rules": {ruled(nil, rec("a")), listed(ruledOut("a")), back, `[{"camera":"a","reason":"redirect"}]`},
		"refused, and not by which rule":     {listed(rec("a")), listed(nameless), back, `[{"camera":"a","reason":"redirect"}]`},
		"neither says anything of rules":     {ruled(nil, rec("a")), ruled(nil, nameless), back, `[{"camera":"a","reason":"redirect"}]`},
		"broken, with a rule beside it":      {listed(rec("a")), listed(update.Camera{ID: "a", State: update.CameraOffline, Reason: "no_video", Rule: "redirect"}), back, `[{"camera":"a","reason":"no_video"}]`},
		"broken, with a rule of both":        {ruled(both, rec("a")), listed(update.Camera{ID: "a", State: update.CameraOffline, Reason: "no_video", Rule: "redirect"}), back, `[{"camera":"a","reason":"no_video"}]`},

		"one is broken":                   {listed(rec("a"), rec("b")), listed(rec("a"), offline("b", "no_video")), back, `[{"camera":"b","reason":"no_video"}]`},
		"one is broken, one is refused":   {listed(rec("a"), rec("b")), listed(ruledOut("a"), offline("b", "login_refused")), back, `[{"camera":"b","reason":"login_refused"}]`},
		"it does not say why":             {listed(rec("a")), listed(offline("a", "")), back, `[{"camera":"a"}]`},
		"it does not know the camera":     {listed(rec("a"), rec("b")), listed(rec("b")), back, `[{"camera":"a"}]`},
		"it knows no camera at all":       {listed(rec("a")), listed(), back, `[{"camera":"a"}]`},
		"a state of a later version":      {listed(rec("a")), listed(update.Camera{ID: "a", State: "resting"}), back, `[{"camera":"a"}]`},
		"off before, off now":             {listed(rec("a"), offline("b", "unreachable")), listed(rec("a"), offline("b", "unreachable")), applied, ""},
		"another came back in its place":  {listed(rec("a"), offline("b", "unreachable")), listed(offline("a", "no_video"), rec("b")), back, `[{"camera":"a","reason":"no_video"}]`},
		"another is refused in its place": {listed(rec("a"), ruledOut("b")), listed(offline("a", "no_video"), ruledOut("b")), back, `[{"camera":"a","reason":"no_video"}]`},
		"nothing recorded before":         {listed(offline("a", "unreachable")), listed(offline("a", "unreachable")), applied, ""},

		"old hive, as many record":           {count(2), listed(rec("a"), rec("b")), applied, ""},
		"old hive, one is broken":            {count(2), listed(rec("a"), offline("b", "no_video")), back, ""},
		"old hive, refused may be off since": {count(2), listed(rec("a"), ruledOut("b")), back, ""},
		"new hive lists none, as many":       {listed(rec("a")), count(1), applied, ""},
		"new hive waits for its disk":        {listed(rec("a")), count(0), back, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hives := &fakeHives{says: map[string]update.Health{"0.1.4": tc.before, "0.1.5": tc.after}}
			kind, cameras, vs := updateOnce(t, hives)
			if kind != tc.want || cameras != tc.cameras {
				t.Fatalf("reported %s %s, want %s %s", kind, cameras, tc.want, tc.cameras)
			}
			runs := map[string]string{applied: "0.1.5", back: "0.1.4"}[tc.want]
			if cur, _ := vs.Current(); cur.String() != runs {
				t.Fatalf("runs %v, not %s", cur, runs)
			}
		})
	}
}

// A version that dies or never answers was not taken back for its cameras.
func TestARollbackNamesNoCamerasWhenTheyWereNotTheCause(t *testing.T) {
	both := map[string]update.Health{"0.1.4": listed(rec("a")), "0.1.5": listed(offline("a", ""))}
	for name, hives := range map[string]*fakeHives{
		"never answers": {says: both, broken: map[string]bool{"0.1.5": true}},
		"dies":          {says: both, crashing: map[string]bool{"0.1.5": true}},
		"dies later":    {says: both, turnAt: 3, turn: func(h *fakeHives) { h.last.exit <- errors.New("crashed") }},
		// What it said before that is no longer known to be so.
		"falls silent":    {says: both, turnAt: 3, turn: func(h *fakeHives) { h.broken = map[string]bool{"0.1.5": true} }},
		"becomes another": {says: both, turnAt: 3, turn: func(h *fakeHives) { h.poses = "0.1.4" }},
		"is another":      {says: map[string]update.Health{"0.1.4": listed(rec("a")), "0.1.5": listed(rec("a"))}, poses: "0.1.4"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if kind, cameras, _ := updateOnce(t, hives); kind != "update.rolled_back" || cameras != "" {
				t.Fatalf("reported %s %s", kind, cameras)
			}
		})
	}
}

// Who reads the journal after a rollback is the version gone back to, and one
// up to v0.1.13 hands an entry to the cloud as it is. Only a hive that lists its
// cameras is known to leave them out (ADR-0015, decision 5): the report names
// cameras only when the answer of that very version listed them.
func TestARollbackNamesCamerasOnlyToAVersionThatListsThem(t *testing.T) {
	list, count := listed(rec("a")), update.Health{Recording: 1}
	for name, tc := range map[string]struct {
		first, then update.Health // what 0.1.4 answers; the first time another version does
		another     bool
		want        string
	}{
		"it lists them":                           {list, list, false, `[{"camera":"a","reason":"no_video"}]`},
		"it gives the count":                      {count, count, false, ""},
		"another listed them, it gives the count": {list, count, true, ""},
		"another gave the count, it lists them":   {count, list, true, `[{"camera":"a","reason":"no_video"}]`},
	} {
		t.Run(name, func(t *testing.T) {
			hives := &fakeHives{says: map[string]update.Health{"0.1.4": tc.first, "0.1.5": listed(offline("a", "no_video"))}}
			if tc.another {
				hives.before = "0.1.14"
			}
			s, _, r := updating(t, hives, update.Target{}, nil)
			s.CheckNow(t.Context())
			hives.mu.Lock()
			hives.before = ""
			hives.says["0.1.4"] = tc.then
			hives.mu.Unlock()
			s.CheckNow(t.Context())
			back := r.of("update.rolled_back")
			if len(back) != 1 {
				t.Fatalf("reported %v", r.kind)
			}
			got := ""
			if back[0]["cameras"] != nil {
				raw, _ := json.Marshal(back[0]["cameras"])
				got = string(raw)
			}
			if got != tc.want {
				t.Fatalf("named %s, want %s", got, tc.want)
			}
		})
	}
}

// Nor was one that the service was stopped under.
func TestAStopDuringTheHealthCheckBlamesNoCamera(t *testing.T) {
	hives := &fakeHives{says: map[string]update.Health{"0.1.4": listed(rec("a")), "0.1.5": listed(offline("a", "no_video"))}}
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	var answers int
	var report map[string]any
	s, _, _ := supervisorWith(t, hives, &fakeSource{target: update.Target{Version: v(t, "0.1.5"), Rollout: 100}}, func(c *update.SupervisorConfig) {
		c.HealthTimeout = time.Minute
		c.Health = func(ctx context.Context) (update.Health, error) {
			if hives.runningVersion() == "0.1.5" {
				if answers++; answers == 3 {
					stop()
				}
			}
			return hives.Health(ctx)
		}
		c.Report = func(_ string, data map[string]any) { report = data; stop() }
	})
	s.Run(ctx) // all of it in this goroutine
	if answers != 3 || report == nil || report["cameras"] != nil {
		t.Fatalf("after %d answers: %v", answers, report)
	}
}

// A camera lost to a rule is in the service log, and only then.
func TestAKeptVersionLogsTheCamerasItRefuses(t *testing.T) {
	for after, want := range map[*update.Camera]bool{new(ruledOut("cam_a")): true, new(rec("cam_a")): false} {
		var log bytes.Buffer
		hives := &fakeHives{says: map[string]update.Health{"0.1.4": listed(rec("cam_a")), "0.1.5": listed(*after)}}
		ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		reported := ""
		s, _, _ := supervisorWith(t, hives, &fakeSource{target: update.Target{Version: v(t, "0.1.5"), Rollout: 100}}, func(c *update.SupervisorConfig) {
			c.Logger = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelWarn}))
			c.Report = func(kind string, _ map[string]any) { reported = kind; stop() }
		})
		s.Run(ctx)
		if reported != "update.applied" {
			t.Fatalf("%s: reported %q", after.State, reported)
		}
		if got := strings.Contains(log.String(), "cam_a"); got != want || !want && log.Len() > 0 {
			t.Errorf("%s: logged %q", after.State, log.String())
		}
	}
}

// updateOnce offers 0.1.5 to a hive on 0.1.4 and returns the first report and
// its cameras as they are written to the journal.
func updateOnce(t *testing.T, hives *fakeHives) (kind, cameras string, vs *update.Versions) {
	t.Helper()
	var mu sync.Mutex
	src := &fakeSource{target: update.Target{Version: v(t, "0.1.5"), Rollout: 100}}
	s, vs, _ := supervisorWith(t, hives, src, func(c *update.SupervisorConfig) {
		c.HealthTimeout = 100 * time.Millisecond
		c.Report = func(k string, data map[string]any) {
			raw, _ := json.Marshal(data)
			var d struct{ Cameras json.RawMessage }
			_ = json.Unmarshal(raw, &d)
			mu.Lock()
			defer mu.Unlock()
			if kind == "" {
				kind, cameras = k, string(d.Cameras)
			}
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return kind != "" })
	cancel()
	<-done
	return kind, cameras, vs
}
