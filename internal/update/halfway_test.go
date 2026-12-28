package update_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/camhive/hive/internal/update"
)

// A change of the store writes two files (#301). These tests stop it after each of
// its writes: the disk takes no more, or the updater ends.

// failingDisk takes so many writes more once it is limited, and then none; once:
// only the next one fails.
type failingDisk struct {
	mu      sync.Mutex
	limited bool
	once    bool
	takes   int
	refused int
	after   func(file string) // each write that was taken
}

func (d *failingDisk) under(vs *update.Versions) {
	vs.Intercept(func(file string, write func() error) error {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.limited && d.takes == 0 {
			d.refused++
			d.limited = !d.once
			return errors.New("no space left on device")
		}
		d.takes--
		err := write()
		if d.after != nil {
			d.after(file)
		}
		return err
	})
}

func (d *failingDisk) limit(takes int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.limited, d.takes, d.refused = true, takes, 0
}

func (d *failingDisk) repair() (refused int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.limited = false
	return d.refused
}

// remembered is what an updater that starts on dir finds.
func remembered(dir string) string {
	s := update.OpenVersions(dir)
	cur, err := s.Current()
	held, ok := s.Held()
	return fmt.Sprintln("current", cur, err, "failed", s.Failed(), "held", held, ok)
}

// twoStored makes a store in which 0.1.5 replaced 0.1.4, and 0.1.6 waits.
func twoStored(t *testing.T) (*update.Versions, string) {
	t.Helper()
	dir := t.TempDir()
	s := update.OpenVersions(dir)
	for _, ver := range []string{"0.1.4", "0.1.5", "0.1.6"} {
		src := t.TempDir()
		if err := errors.Join(writeBundle(src, ver), s.Add(v(t, ver), src)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(s.Switch(v(t, "0.1.4")), s.Switch(v(t, "0.1.5"))); err != nil {
		t.Fatal(err)
	}
	return s, dir
}

// packaged is the directory of a package of ver.
func packaged(t *testing.T, ver string) string {
	t.Helper()
	dir := t.TempDir()
	if err := writeBundle(dir, ver); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Which version runs and what is remembered of the others change at one moment:
// after every single write the two files say what they said before or what they say
// in the end, and a change that reports an error has changed nothing, whatever the
// disk still takes.
func TestAChangeIsWholeAfterEveryWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*update.Versions) error
		back   error // of a going back after it
	}{
		"switch":   {func(s *update.Versions) error { return s.Switch(v(t, "0.1.6")) }, nil},
		"rollback": {func(s *update.Versions) error { _, err := s.Rollback(); return err }, update.ErrNoVersion},
		"hold":     {func(s *update.Versions) error { _, err := s.Hold(); return err }, update.ErrNoVersion},
		"package":  {func(s *update.Versions) error { return s.Seed(v(t, "0.1.6"), packaged(t, "0.1.6")) }, nil},
	} {
		whole, wholeDir := twoStored(t)
		if err := tc.change(whole); err != nil {
			t.Fatal(err)
		}
		after := remembered(wholeDir)
		for _, once := range []bool{false, true} {
			for takes, refused := 0, 1; refused > 0; takes++ {
				s, dir := twoStored(t)
				before := remembered(dir)
				d := &failingDisk{once: once, after: func(file string) {
					if now := remembered(dir); now != before && now != after {
						t.Errorf("%s, %d writes: after %s: %s", name, takes, file, now)
					}
				}}
				d.under(s)
				d.limit(takes)
				err := tc.change(s)
				refused = d.repair()
				want := after
				if err != nil {
					want = before
				}
				if now := remembered(dir); now != want {
					t.Errorf("%s, %d writes, %v: %s", name, takes, err, now)
				}
				if err != nil { // it can be tried again
					if err := tc.change(s); err != nil || remembered(dir) != after {
						t.Errorf("%s, %d writes, again: %v, %s", name, takes, err, remembered(dir))
					}
				}
				if _, err := update.OpenVersions(dir).Rollback(); !errors.Is(err, tc.back) {
					t.Errorf("%s, %d writes: going back from there: %v", name, takes, err)
				}
				if takes > 9 {
					t.Fatalf("%s: writes without an end", name)
				}
			}
		}
	}
}

// halfBack runs an updater whose version 0.1.5 has to go back, as life and crashes
// say, on a disk that takes so many writes more from then on. It ends it there, or,
// repaired, so long after the disk is well again.
func halfBack(t *testing.T, h *standing, takes int, repaired time.Duration) string {
	t.Helper()
	src, seed, dir := offered(t), t.TempDir(), t.TempDir()
	src.on.Store(true)
	vs := update.OpenVersions(dir)
	if err := errors.Join(writeBundle(seed, "0.1.4"), vs.Seed(v(t, "0.1.4"), seed)); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		d, r := &failingDisk{}, &told{}
		s, _, _ := supervisorWith(t, h.fakeHives, src, func(c *update.SupervisorConfig) {
			c.Versions = vs
			c.Health, c.Pulse, c.Report = h.Health, h.Pulse, r.report
			c.HealthTimeout, c.Settle, c.Poll, c.Restart = 0, 0, 0, 0
			c.Runner = runnerFunc(func(ctx context.Context, ver update.Version, path string) (update.Process, error) {
				if ver.String() == "0.1.5" && !slices.Contains(h.startedVersions(), "0.1.5") {
					d.limit(takes)
				}
				return h.Start(ctx, ver, path)
			})
			d.under(vs)
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		for len(r.of("update.not_rolled_back"))+len(r.of("update.rolled_back")) == 0 {
			time.Sleep(time.Second)
		}
		if repaired > 0 {
			d.repair()
			time.Sleep(repaired)
		}
		cancel()
		<-done
	})
	return dir
}

func aDay(*told) { time.Sleep(24 * time.Hour) }

// startedOn runs the next updater on a store: the versions it started, one after the
// other, and what it reported.
func startedOn(t *testing.T, vs *update.Versions, h *standing, offers bool, during func(*told)) ([]string, *told) {
	t.Helper()
	started, r, _ := loggedOn(t, vs, h, offers, during)
	return started, r
}

// loggedOn is startedOn with the warnings of the updater's log.
func loggedOn(t *testing.T, vs *update.Versions, h *standing, offers bool, during func(*told)) ([]string, *told, string) {
	t.Helper()
	src, r, out := offered(t), &told{}, &lockedBuffer{}
	src.on.Store(offers)
	h.mu.Lock()
	h.started, h.running = nil, ""
	h.mu.Unlock()
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := supervisorWith(t, h.fakeHives, src, func(c *update.SupervisorConfig) {
			c.Versions, c.Logger = vs, slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelWarn}))
			c.Health, c.Pulse, c.Report = h.Health, h.Pulse, r.report
			c.HealthTimeout, c.Settle, c.Poll, c.Restart = 0, 0, 0, 0
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		during(r)
		cancel()
		<-done
	})
	return slices.Compact(h.startedVersions()), r, out.String()
}

// goingBack are hives whose 0.1.5 has to go back.
func goingBack() map[string]*standing {
	hives := map[string]*standing{}
	lost := map[string]update.Health{"0.1.4": listed(rec("a")), "0.1.5": listed(offline("a", ""))} // fails its check
	for name, life := range map[string]time.Duration{"silent": time.Minute, "ended by itself": 0, "hangs after a while": 7 * time.Minute} {
		hives[name] = &standing{fakeHives: &fakeHives{crashing: map[string]bool{"0.1.5": life == 0}}, life: func(ver string, _ int) time.Duration {
			if ver == "0.1.5" {
				return life
			}
			return 0
		}}
	}
	hives["silent"].says = lost
	return hives
}

// A disk that fills up between the two files changes nothing either: when it takes
// writes again, it is the version that did not run well that has failed.
func TestAGoingBackOnADiskThatFillsUp(t *testing.T) {
	for name, h := range goingBack() {
		for takes := range 2 {
			h.started, h.running = nil, ""
			dir := halfBack(t, h, takes, 24*time.Hour)
			started := h.startedVersions()
			if got := fmt.Sprint(slices.Compact(started)); got != "[0.1.4 0.1.5 0.1.4]" || fmt.Sprint(update.OpenVersions(dir).Failed()) != "[0.1.5]" {
				t.Errorf("%s, %d writes: started %v, failed %v", name, takes, got, update.OpenVersions(dir).Failed())
			}
		}
	}
}

// An updater that ends while it goes back leaves the going back undone, to be
// finished, or done. The next one finishes it before it starts anything, and the
// version left does not come again. Only when nothing at all could be written does
// nobody know of it, and that version runs on.
func TestAnUpdaterThatEndsWhileItGoesBack(t *testing.T) {
	for name, h := range goingBack() {
		for takes, want := range []struct {
			runs       string
			rolledBack int
			failed     string
		}{
			0: {"[0.1.5]", 0, "[]"},
			1: {"[0.1.4]", 1, "[0.1.5]"},
			2: {"[0.1.4]", 0, "[0.1.5]"}, // it was done; what was said of it ended with the updater
			3: {"[0.1.4]", 0, "[0.1.5]"},
		} {
			h.started, h.running = nil, ""
			dir := halfBack(t, h, takes, 0)
			started, r := startedOn(t, update.OpenVersions(dir), h, true, aDay)
			back := r.of("update.rolled_back")
			if got := fmt.Sprint(started); got != want.runs || len(back) != want.rolledBack || fmt.Sprint(update.OpenVersions(dir).Failed()) != want.failed {
				t.Errorf("%s, %d writes: started %v, failed %v, reported %v", name, takes, got, update.OpenVersions(dir).Failed(), r.kinds())
			}
			if off := r.of("update.not_rolled_back"); len(off) != 0 {
				t.Errorf("%s, %d writes: %v", name, takes, off)
			}
			if len(back) == 1 && (back[0]["from"] != "0.1.4" || back[0]["to"] != "0.1.5") {
				t.Errorf("%s, %d writes: %v", name, takes, back)
			}
		}
	}
}

// Updaters up to v0.1.13 wrote `current` first. What a power cut between their two
// files left: the version before runs, and nothing says that the other one failed.
// It is offered once more, checked once more, and fails for good.
func TestAGoingBackCutInHalfByAnOlderUpdater(t *testing.T) {
	_, dir := twoStored(t)
	for file, says := range map[string]string{"current": "0.1.4\n", "update-state.json": `{"previous":"0.1.4"}`} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(says), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := &standing{fakeHives: &fakeHives{crashing: map[string]bool{"0.1.5": true}}, life: always(0)}
	started, r := startedOn(t, update.OpenVersions(dir), h, true, aDay)
	if fmt.Sprint(started) != "[0.1.4 0.1.5 0.1.4]" || fmt.Sprint(update.OpenVersions(dir).Failed()) != "[0.1.5]" || !slices.Equal(r.kinds(), []string{"update.rolled_back"}) {
		t.Fatalf("started %v, failed %v, reported %v", started, update.OpenVersions(dir).Failed(), r.kinds())
	}
}

// What an updater finds undone it does as any going back: told once when it cannot be
// written still, tried until it is, and then told as done.
func TestAGoingBackThatTheNextUpdaterCannotWriteEither(t *testing.T) {
	h := goingBack()["ended by itself"]
	dir := halfBack(t, h, 1, 0)
	vs, d := update.OpenVersions(dir), &failingDisk{}
	d.under(vs)
	d.limit(0)
	started, r := startedOn(t, vs, h, true, func(r *told) {
		time.Sleep(3 * time.Hour)
		if off := r.of("update.not_rolled_back"); len(off) != 1 || off[0]["reason"] != "not_written" || off[0]["from"] != "0.1.4" || off[0]["to"] != "0.1.5" || len(r.kinds()) != 1 {
			t.Errorf("reported %v, %v", r.kinds(), off)
		}
		if got := fmt.Sprint(slices.Compact(h.startedVersions())); got != "[0.1.5]" {
			t.Errorf("started %v", got)
		}
		d.repair()
		time.Sleep(31 * time.Second)
	})
	if fmt.Sprint(started) != "[0.1.5 0.1.4]" || !slices.Equal(r.kinds(), []string{"update.not_rolled_back", "update.rolled_back"}) || fmt.Sprint(vs.Failed()) != "[0.1.5]" {
		t.Errorf("started %v, failed %v, reported %v", started, vs.Failed(), r.kinds())
	}
}

// Only a going back that can be done is finished. Everything else that was not
// done the next updater leaves as it is: the version that ran, runs.
func TestWhatTheNextUpdaterDoesNotFinish(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*update.Versions) error
		then   func(*update.Versions) error
		runs   string
	}{
		"an update": {change: func(s *update.Versions) error { return s.Switch(v(t, "0.1.6")) }, runs: "[0.1.5]"},
		"a going back to a version that is gone": {
			change: func(s *update.Versions) error { _, err := s.Rollback(); return err },
			then:   func(s *update.Versions) error { return os.RemoveAll(filepath.Dir(s.File(v(t, "0.1.4"), "hive"))) },
			runs:   "[0.1.5]",
		},
		"a going back before a newer package": {
			change: func(s *update.Versions) error { _, err := s.Rollback(); return err },
			then:   func(s *update.Versions) error { return s.Switch(v(t, "0.1.6")) },
			runs:   "[0.1.6]",
		},
	} {
		vs, dir := twoStored(t)
		d := &failingDisk{}
		d.under(vs)
		d.limit(1)
		if err := tc.change(vs); err == nil {
			t.Fatalf("%s: no error", name)
		}
		d.repair()
		if tc.then != nil {
			if err := tc.then(vs); err != nil {
				t.Fatal(err)
			}
		}
		h := &standing{fakeHives: &fakeHives{}, life: always(0)}
		started, r := startedOn(t, update.OpenVersions(dir), h, false, aDay)
		if fmt.Sprint(started) != tc.runs || len(r.kinds()) != 0 || len(vs.Failed()) != 0 {
			t.Errorf("%s: started %v, failed %v, reported %v", name, started, vs.Failed(), r.kinds())
		}
	}
}

// Updaters before this one read update-state.json too: once a change is done, it is
// what they would have written. And a try that finds the first file as it wants it
// does not write it again: there are 2880 in a day.
func TestTheStateFileOfAChange(t *testing.T) {
	vs, dir := twoStored(t)
	written := map[string]int{}
	broken := true
	vs.Intercept(func(file string, write func() error) error {
		written[file]++
		if broken && file == "current" {
			return errors.New("no space left on device")
		}
		return write()
	})
	for range 5 {
		if _, err := vs.Hold(); err == nil {
			t.Fatal("no error")
		}
	}
	if written["update-state.json"] != 1 || written["current"] != 5 {
		t.Errorf("written %v", written)
	}
	broken = false
	if _, err := vs.Hold(); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "update-state.json")); err != nil || string(raw) != `{"held":"0.1.5"}` {
		t.Errorf("%s, %v", raw, err)
	}
}

// What is finished is what was begun: a version that was to be held is not failed.
func TestAGoingBackIsFinishedAsItWasMeant(t *testing.T) {
	vs, dir := twoStored(t)
	d := &failingDisk{}
	d.under(vs)
	d.limit(1)
	if _, err := vs.Hold(); err == nil {
		t.Fatal("no error")
	}
	next := update.OpenVersions(dir)
	if cur, prev, _, ok := next.Unfinished(); !ok || cur.String() != "0.1.5" || prev.String() != "0.1.4" {
		t.Fatalf("from %v to %v, %v", cur, prev, ok)
	}
	h := &standing{fakeHives: &fakeHives{}, life: always(0)}
	if started, _ := startedOn(t, next, h, false, func(*told) { time.Sleep(30 * time.Minute) }); fmt.Sprint(started) != "[0.1.4]" { // before it decides
		t.Errorf("started %v", started)
	}
	if held, ok := next.Held(); !ok || held.String() != "0.1.5" || len(next.Failed()) != 0 {
		t.Errorf("held %v, %v, failed %v", held, ok, next.Failed())
	}
	if _, _, _, ok := next.Unfinished(); ok {
		t.Error("unfinished still")
	}
}

// A change whose last write failed is what the next one builds on, also when that
// one fails.
func TestAChangeAfterOneWithoutItsLastWrite(t *testing.T) {
	vs, dir := twoStored(t)
	d := &failingDisk{}
	d.under(vs)
	d.limit(2)
	if _, err := vs.Rollback(); err != nil {
		t.Fatal(err)
	}
	done := remembered(dir)
	d.limit(1)
	if err := vs.Switch(v(t, "0.1.6")); err == nil {
		t.Fatal("no error")
	}
	if now := remembered(dir); now != done || fmt.Sprint(vs.Failed()) != "[0.1.5]" {
		t.Errorf("%s, not %s", now, done)
	}
}

// Nor is a file that cannot be replaced taken for written.
func TestAFileThatCannotBeReplaced(t *testing.T) {
	vs, dir := twoStored(t)
	file := filepath.Join(dir, "update-state.json")
	if err := errors.Join(os.Remove(file), os.Mkdir(file, 0o700)); err != nil {
		t.Fatal(err)
	}
	if err := vs.Switch(v(t, "0.1.6")); err == nil {
		t.Error("no error")
	}
	if cur, err := vs.Current(); err != nil || cur.String() != "0.1.5" {
		t.Errorf("current %v, %v", cur, err)
	}
}

// stateOf is update-state.json of the store in dir.
func stateOf(t *testing.T, dir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "update-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

const droppedNext = "is not carried on" // what the log says of it

// What stands in `next` is finished only when it is what this updater writes when it
// goes back from the version that runs. Anything else is not acted on, the log names
// it, and it is gone afterwards: the version that ran, runs, and nothing is reported.
func TestANextThatNoGoingBackWroteIsDropped(t *testing.T) {
	for name, tc := range map[string]struct{ current, state, left string }{
		"no version marked": {"0.1.4", `{"previous":"0.1.6","next":{"version":"0.1.6"}}`, `{"previous":"0.1.6"}`},
		"it would forget what failed": {"0.1.4", `{"previous":"0.1.6","failed":["0.1.6"],"next":{"version":"0.1.6"}}`,
			`{"previous":"0.1.6","failed":["0.1.6"]}`},
		"from a version that is not the one that runs": {"0.1.6", `{"previous":"0.1.4","next":{"version":"0.1.4","failed":["0.1.5"]}}`, `{"previous":"0.1.4"}`},
		"it would forget another one that failed": {"0.1.5", `{"previous":"0.1.4","failed":["0.1.6"],"next":{"version":"0.1.4","failed":["0.1.5"]}}`,
			`{"previous":"0.1.4","failed":["0.1.6"]}`},
		"it names a version before":      {"0.1.5", `{"previous":"0.1.4","next":{"version":"0.1.4","previous":"0.1.6","failed":["0.1.5"]}}`, `{"previous":"0.1.4"}`},
		"it clears besides":              {"0.1.5", `{"previous":"0.1.4","next":{"version":"0.1.4","held":"0.1.5","cleared":["0.1.5"]}}`, `{"previous":"0.1.4"}`},
		"it holds and fails":             {"0.1.5", `{"previous":"0.1.4","next":{"version":"0.1.4","held":"0.1.5","failed":["0.1.5"]}}`, `{"previous":"0.1.4"}`},
		"to another than the one before": {"0.1.5", `{"previous":"0.1.4","next":{"version":"0.1.6","failed":["0.1.5"]}}`, `{"previous":"0.1.4"}`},
		"no version":                     {"0.1.5", `{"previous":"0.1.4","next":{"failed":["0.1.5"]}}`, `{"previous":"0.1.4"}`},
		"no version, none before":        {"0.1.5", `{"next":{"failed":["0.1.5"]}}`, `{}`},
		"empty":                          {"0.1.5", `{"previous":"0.1.4","next":{}}`, `{"previous":"0.1.4"}`},
		"an update":                      {"0.1.5", `{"previous":"0.1.4","next":{"version":"0.1.6","previous":"0.1.5"}}`, `{"previous":"0.1.4"}`},
	} {
		for _, full := range []bool{false, true} { // the disk takes nothing, for this updater
			_, dir := twoStored(t)
			for file, says := range map[string]string{"current": tc.current + "\n", "update-state.json": tc.state} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(says), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			vs, d := update.OpenVersions(dir), &failingDisk{}
			d.under(vs)
			want := tc.left
			if full {
				d.limit(0)
				want = tc.state
			}
			h := &standing{fakeHives: &fakeHives{}, life: always(0)}
			started, r, log := loggedOn(t, vs, h, false, aDay)
			if fmt.Sprint(started) != "["+tc.current+"]" || len(r.kinds()) != 0 || strings.Count(log, droppedNext) != 1 {
				t.Errorf("%s, full %v: started %v, reported %v, log: %s", name, full, started, r.kinds(), log)
			}
			if got := stateOf(t, dir); got != want {
				t.Errorf("%s, full %v: left %s", name, full, got)
			}
		}
	}
}

// What a going back does write is finished, also to a version that failed here once
// and that the owner installed by hand since. One that is done lacks only its last
// write, which the next updater makes, and says nothing.
func TestANextThatAGoingBackWroteIsNot(t *testing.T) {
	for name, tc := range map[string]struct {
		current, state, left string
		back                 int
	}{
		"to one that failed once":   {"0.1.5", `{"previous":"0.1.4","failed":["0.1.4"],"next":{"version":"0.1.4","failed":["0.1.4","0.1.5"]}}`, `{"failed":["0.1.4","0.1.5"]}`, 1},
		"from one that failed once": {"0.1.5", `{"previous":"0.1.4","failed":["0.1.5"],"next":{"version":"0.1.4","failed":["0.1.5"]}}`, `{"failed":["0.1.5"]}`, 1},
		"a third time":              {"0.1.5", `{"previous":"0.1.4","cleared":["0.1.5","0.1.5"],"next":{"version":"0.1.4","failed":["0.1.5"],"cleared":["0.1.5","0.1.5"]}}`, `{"failed":["0.1.5"],"cleared":["0.1.5","0.1.5"]}`, 1},
		"done":                      {"0.1.4", `{"previous":"0.1.4","next":{"version":"0.1.4","failed":["0.1.5"]}}`, `{"failed":["0.1.5"]}`, 0},
		"done, and it marks the version that runs": {"0.1.4", `{"previous":"0.1.4","next":{"version":"0.1.4","failed":["0.1.4"]}}`, `{"failed":["0.1.4"]}`, 0},
	} {
		_, dir := twoStored(t)
		for file, says := range map[string]string{"current": tc.current + "\n", "update-state.json": tc.state} {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(says), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		h := &standing{fakeHives: &fakeHives{}, life: always(0)}
		started, r, log := loggedOn(t, update.OpenVersions(dir), h, false, aDay)
		if fmt.Sprint(started) != "[0.1.4]" || len(r.of("update.rolled_back")) != tc.back || len(r.kinds()) != tc.back || strings.Contains(log, droppedNext) {
			t.Errorf("%s: started %v, reported %v, log: %s", name, started, r.kinds(), log)
		}
		if got := stateOf(t, dir); got != tc.left {
			t.Errorf("%s: left %s", name, got)
		}
	}
}

// A newer package is taken over at the updater's start, by the same three writes. It
// is stopped before each of them, or one of them fails, or it is still being copied.
// Then the same updater goes on, or the next one starts with that package or with an
// older one: the version that ran runs, or the packaged one with the version that ran
// to go back to, and nothing is reported, failed or left over.
func TestANewerPackageStoppedOnTheWay(t *testing.T) {
	const copying = -1
	for _, once := range []bool{false, true} {
		for takes := copying; takes <= 3; takes++ {
			for then, seed := range map[string]string{"the same updater": "", "the same package": "0.1.6", "an older package": "0.1.4"} {
				name := fmt.Sprintf("%d writes, one fails %v, then %s", takes, once, then)
				vs, dir := twoStored(t)
				if err := os.RemoveAll(filepath.Dir(vs.File(v(t, "0.1.6"), "hive"))); err != nil {
					t.Fatal(err)
				}
				d := &failingDisk{once: once}
				d.under(vs)
				d.limit(max(takes, 0))
				var err error
				if takes == copying {
					err = errors.Join(writeBundle(filepath.Join(dir, "versions", "0.1.6.partial"), "0.1"), errors.New("ended"))
				} else {
					err = vs.Seed(v(t, "0.1.6"), packaged(t, "0.1.6"))
				}
				if (err == nil) != (takes >= 2) {
					t.Errorf("%s: %v", name, err)
				}
				d.repair()
				if seed != "" {
					vs = update.OpenVersions(dir)
					if err := vs.Seed(v(t, seed), packaged(t, seed)); err != nil {
						t.Fatal(err)
					}
				}
				runs, before, left := "0.1.5", "0.1.4", `{"previous":"0.1.4"}`
				if takes >= 2 || seed == "0.1.6" {
					runs, before, left = "0.1.6", "0.1.5", `{"previous":"0.1.5"}`
				}
				h := &standing{fakeHives: &fakeHives{}, life: always(0)}
				started, r := startedOn(t, vs, h, false, aDay)
				if fmt.Sprint(started) != "["+runs+"]" || len(r.kinds()) != 0 || len(vs.Failed()) != 0 {
					t.Errorf("%s: started %v, failed %v, reported %v", name, started, vs.Failed(), r.kinds())
				}
				if got := stateOf(t, dir); got != left {
					t.Errorf("%s: left %s", name, got)
				}
				if back, err := vs.Rollback(); err != nil || back.String() != before {
					t.Errorf("%s: goes back to %v, %v", name, back, err)
				}
			}
		}
	}
}
