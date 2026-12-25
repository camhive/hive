package main

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/camhive/hive/internal/hiveconfig"
	"github.com/camhive/hive/internal/update"
	"github.com/camhive/hive/internal/update/journal"
	"github.com/camhive/hive/internal/version"
)

func bundle(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	for _, n := range update.BundleFiles {
		if err := os.WriteFile(filepath.Join(d, n), []byte(n), 0o755); err != nil { //nolint:gosec // test executables
			t.Fatal(err)
		}
	}
	return d
}

// The packaged bundle next to the executable becomes the first version in
// a private store; a release build checks the default channel with the
// built-in root.
func TestAssembleSeedsThePackagedBundleIntoAPrivateStore(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	paths := hiveconfig.DefaultPathsFor(runtime.GOOS, os.Getenv).WithDataDir(t.TempDir())
	dir := filepath.Join(t.TempDir(), "updater")
	sup, err := assemble(log, paths, dir, bundle(t), version.Info{Version: "0.1.5", Date: "2026-11-13"})
	if err != nil || sup == nil {
		t.Fatal(err)
	}
	if cur, _ := update.OpenVersions(dir).Current(); cur.String() != "0.1.5" {
		t.Fatalf("current = %v", cur)
	}
	if st, _ := os.Stat(dir); runtime.GOOS != "windows" && st.Mode().Perm() != 0o700 {
		t.Fatalf("store mode = %v", st.Mode().Perm())
	}
	if v, _ := journal.Announced(dir); v != "0.1.5" { // reads hive.yaml at every check (#82)
		t.Fatalf("announced = %q", v)
	}
	if !strings.Contains(logs.String(), "url=https://updates.dev.camhive.app/stable") {
		t.Fatalf("logs = %s", logs.String())
	}
}

func TestDevelopmentBuildRunsWithoutUpdates(t *testing.T) {
	var logs bytes.Buffer
	paths := hiveconfig.DefaultPathsFor(runtime.GOOS, os.Getenv).WithDataDir(t.TempDir())
	dir := filepath.Join(t.TempDir(), "updater")
	if _, err := assemble(slog.New(slog.NewTextHandler(&logs, nil)), paths, dir, bundle(t), version.Info{}); err != nil {
		t.Fatal(err)
	}
	if cur, _ := update.OpenVersions(dir).Current(); cur.String() != "0.0.0-dev" || !strings.Contains(logs.String(), "development build") {
		t.Fatalf("current = %v, logs = %s", cur, logs.String())
	}
}

func TestAssembleRefusesAPackageWithoutItsFiles(t *testing.T) {
	paths := hiveconfig.DefaultPathsFor(runtime.GOOS, os.Getenv).WithDataDir(t.TempDir())
	if _, err := assemble(slog.New(slog.DiscardHandler), paths, filepath.Join(t.TempDir(), "u"), t.TempDir(), version.Info{Version: "0.1.5"}); err == nil {
		t.Fatal("seeded from an empty directory")
	}
}

// #204: a package whose files are not what its bundle.json says (three
// files of a new archive put over an old one, a disk that lost a block) is
// not installed, and the version stored before keeps recording.
func TestAPackageThatDoesNotMatchItsManifestLeavesTheStoredVersionRunning(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	paths := hiveconfig.DefaultPathsFor(runtime.GOOS, os.Getenv).WithDataDir(t.TempDir())
	dir := filepath.Join(t.TempDir(), "updater")
	if _, err := assemble(log, paths, dir, bundle(t), version.Info{Version: "0.1.5"}); err != nil {
		t.Fatal(err)
	}
	spoilt := bundle(t)
	if err := os.WriteFile(filepath.Join(spoilt, update.ManifestName), []byte(`{"files":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sup, err := assemble(log, paths, dir, spoilt, version.Info{Version: "0.1.6"})
	if err != nil || sup == nil {
		t.Fatalf("no hive runs: %v", err)
	}
	if cur, _ := update.OpenVersions(dir).Current(); cur.String() != "0.1.5" || !strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("current = %v, logs = %s", cur, logs.String())
	}
	// The owner sees it in the hive's activity, by a kind the app knows.
	told, err := journal.Drain(dir)
	if err != nil || len(told) != 1 || told[0].Kind != "update.integrity_failed" || told[0].Data["version"] != "0.1.6" {
		t.Fatalf("journal = %+v, %v", told, err)
	}

	short := bundle(t)
	if err := os.Remove(filepath.Join(short, update.BundleFiles[1])); err != nil {
		t.Fatal(err)
	}
	if _, err := assemble(log, paths, dir, short, version.Info{Version: "0.1.6"}); err != nil {
		t.Fatal(err)
	}
	if told, _ := journal.Drain(dir); len(told) != 1 {
		t.Fatalf("a file is missing: journal = %+v", told)
	}

	// Nothing stored that could run instead: say so and stop.
	if err := os.WriteFile(update.OpenVersions(dir).File(mustVersion(t, "0.1.5"), update.BundleFiles[0]), []byte("changed"), 0o755); err != nil { //nolint:gosec // test
		t.Fatal(err)
	}
	if _, err := assemble(log, paths, dir, spoilt, version.Info{Version: "0.1.6"}); !errors.Is(err, update.ErrBundle) {
		t.Fatalf("assembled with nothing to run: %v", err)
	}
}

// A package that could not be copied (a full disk, no permission) is whole:
// the log says why, and the activity does not speak of changed files.
func TestAPackageThatCouldNotBeCopiedIsNotReportedAsChanged(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a directory's mode stops nobody here")
	}
	paths := hiveconfig.DefaultPathsFor(runtime.GOOS, os.Getenv).WithDataDir(t.TempDir())
	dir := filepath.Join(t.TempDir(), "updater")
	log := slog.New(slog.DiscardHandler)
	if _, err := assemble(log, paths, dir, bundle(t), version.Info{Version: "0.1.5"}); err != nil {
		t.Fatal(err)
	}
	full := filepath.Join(dir, "versions")
	if err := os.Chmod(full, 0o500); err != nil { //nolint:gosec // a directory
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(full, 0o700) }() //nolint:gosec // a directory
	if _, err := assemble(log, paths, dir, bundle(t), version.Info{Version: "0.1.6"}); err != nil {
		t.Fatal(err)
	}
	if told, err := journal.Drain(dir); err != nil || len(told) != 0 {
		t.Fatalf("journal = %+v, %v", told, err)
	}
}

func mustVersion(t *testing.T, s string) update.Version {
	t.Helper()
	v, err := update.ParseVersion(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestVersionCommand(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"version"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "hive-updater") {
		t.Fatalf("%d %q", code, out.String())
	}
	if code := run([]string{"bogus"}, &out, &errb); code != 2 {
		t.Fatalf("unknown command: %d", code)
	}
}

func TestDataPathsFollowCAMHIVE_DATA_DIR(t *testing.T) {
	def := hiveconfig.DefaultPathsFor("linux", func(string) string { return "" })
	if got := dataPaths(def, ""); got != def {
		t.Fatalf("no override: %+v", got)
	}
	if got := dataPaths(def, "/media/usb/camhive"); got.Config != filepath.Join("/media/usb/camhive", "hive.yaml") {
		t.Fatalf("override: %+v", got)
	}
}

// The updater tells the hive it starts whether it updates it (#82).
func TestLaunchVerdict(t *testing.T) {
	for _, c := range []struct {
		release, source bool
		want            string
	}{{true, true, "on"}, {false, true, "dev_build"}, {false, false, "dev_build"}, {true, false, "no_root"}} {
		if got := launchVerdict(c.release, c.source); got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
}
