package update_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/camhive/hive/internal/testports"
	"github.com/camhive/hive/internal/update"
)

// buildHive compiles the real hive with a release version.
func buildHive(t *testing.T, dir, ver string) {
	t.Helper()
	ld := "-X github.com/camhive/hive/internal/version.version=" + ver + " -X github.com/camhive/hive/internal/version.date=2026-11-13"
	cmd := exec.Command("go", "build", "-ldflags", ld, "-o", filepath.Join(dir, "hive"), "github.com/camhive/hive/cmd/hive")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build hive %s: %v\n%s", ver, err, out)
	}
}

// standIns writes a mediamtx that never serves (the engine is not under
// test) and an updater placeholder.
func standIns(t *testing.T, dir string) {
	t.Helper()
	for name, body := range map[string]string{"mediamtx": "#!/bin/sh\nexec sleep 3600\n", "hive-updater": "#!/bin/sh\nexit 0\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil { //nolint:gosec // test executables
			t.Fatal(err)
		}
	}
}

// tarDir packs the bundle in dir; with extra files (#204) it carries a
// manifest of everything.
func tarDir(t *testing.T, dir string, extra ...update.BundleFile) []byte {
	t.Helper()
	files := make([]update.BundleFile, 0, len(update.BundleFiles)+len(extra))
	for _, n := range update.BundleFiles {
		files = append(files, update.BundleFile{Name: n, Role: update.Executable})
	}
	files = append(files, extra...)
	entries := make([]entry, 0, len(files)+1)
	for i, f := range files {
		body := read(t, filepath.Join(dir, f.Name))
		files[i].SHA256 = sum(body)
		entries = append(entries, entry{name: "bundle/" + f.Name, body: body})
	}
	if len(extra) > 0 {
		raw, err := update.NewManifest(runtime.GOOS, files)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, entry{name: "bundle/" + update.ManifestName, body: string(raw)})
	}
	return tarOf(t, entries)
}

// ADR-0005/0018 done-when: a real hive updates over signed metadata, and a
// broken build rolls back on its own, within the health timeout. The first
// update brings a sidecar and its model in a bundle with a manifest (#204).
func TestRealHiveUpdatesAndABrokenBuildRollsBack(t *testing.T) {
	if testing.Short() || runtime.GOOS == "windows" {
		t.Skip("integration test (builds the hive; shell stand-ins)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	ports := testports.Get(t, 4) // the engine's too: on their defaults a hive of this machine may answer
	port := ports[0]
	data := t.TempDir()
	if err := os.WriteFile(filepath.Join(data, "hive.yaml"), fmt.Appendf(nil,
		"listen_addr: 127.0.0.1:%d\ntls_listen_addr: \"\"\nengine_api_port: %d\nengine_webrtc_port: %d\nengine_webrtc_udp_port: %d\n",
		port, ports[1], ports[2], ports[3]), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CAMHIVE_DATA_DIR", data)
	t.Setenv("CAMHIVE_UPDATER_DIR", t.TempDir()) // the hive reads the journal there

	v90, v91, v92 := t.TempDir(), t.TempDir(), t.TempDir()
	buildHive(t, v90, "0.1.90")
	buildHive(t, v91, "0.1.91")
	standIns(t, v90)
	standIns(t, v91)
	standIns(t, v92)
	if err := os.WriteFile(filepath.Join(v92, "hive"), []byte("#!/bin/sh\necho broken >&2\nexit 1\n"), 0o755); err != nil { //nolint:gosec // test
		t.Fatal(err)
	}

	store := t.TempDir()
	versions := update.OpenVersions(store)
	if err := versions.Seed(v(t, "0.1.90"), v90); err != nil {
		t.Fatal(err)
	}
	repo := newRepo(t)
	platform := update.Platform()
	for name, body := range map[string]string{sidecar: "#!/bin/sh\nexit 0\n", model: "7767517\n"} {
		if err := os.WriteFile(filepath.Join(v91, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	repo.release(t, platform, "0.1.91", tarDir(t, v91,
		update.BundleFile{Name: sidecar, Role: update.Executable}, update.BundleFile{Name: model, Role: update.Data}), nil)

	var mu sync.Mutex
	var events []string
	var logs bytes.Buffer // the supervisor's own account, shown when the test fails
	all := update.AllDay
	src := &update.SourceChannel{Source: repo.source(t), Platform: platform}
	sup := update.NewSupervisor(update.SupervisorConfig{
		Versions: versions, Runner: update.ExecRunner{Stdout: io.Discard, Stderr: io.Discard, Grace: 10 * time.Second},
		Health: update.HTTPHealth("http://127.0.0.1:"+strconv.Itoa(port), &http.Client{Timeout: time.Second}),
		Policy: func() update.Policy {
			return update.Policy{Mode: update.Automatic, Window: all, Source: src}
		},
		Hive: "hv_e2e", Updater: v(t, "0.1.90"),
		Logger:     slog.New(slog.NewTextHandler(lockedWriter{&mu, &logs}, nil)),
		CheckEvery: time.Hour, HealthTimeout: 60 * time.Second, Poll: 250 * time.Millisecond, Restart: time.Second, Settle: 5 * time.Second,
		Report: func(kind string, _ map[string]any) { mu.Lock(); events = append(events, kind); mu.Unlock() },
	})
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { sup.Run(runCtx); close(done) }()
	defer func() { stop(); <-done }()

	health := update.HTTPHealth("http://127.0.0.1:"+strconv.Itoa(port), &http.Client{Timeout: time.Second})
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		for !cond() {
			if ctx.Err() != nil {
				mu.Lock()
				defer mu.Unlock()
				t.Fatalf("%s: timed out; events %v\nsupervisor log:\n%s", what, events, logs.String())
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	running := func(ver string) func() bool {
		return func() bool { h, err := health(ctx); return err == nil && h.Version.String() == ver }
	}
	waitFor("0.1.91 applied", running("0.1.91"))
	waitFor("applied reported", func() bool { mu.Lock(); defer mu.Unlock(); return len(events) == 1 && events[0] == "update.applied" })

	if files, err := update.Files(filepath.Dir(versions.File(v(t, "0.1.91"), "hive"))); err != nil || len(files) != 5 {
		t.Fatalf("installed files = %+v, %v", files, err)
	}
	for name, exec := range map[string]bool{sidecar: true, model: false} {
		if st, err := os.Stat(versions.File(v(t, "0.1.91"), name)); err != nil || (st.Mode().Perm()&0o111 != 0) != exec {
			t.Fatalf("%s: %v, %v", name, st, err)
		}
	}

	repo.release(t, platform, "0.1.92", tarDir(t, v92), nil)
	started := time.Now()
	sup.CheckNow(ctx)
	waitFor("rolled back", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) == 2 && events[1] == "update.rolled_back"
	})
	waitFor("0.1.91 back", running("0.1.91"))
	if took := time.Since(started); took > 90*time.Second {
		t.Fatalf("rollback took %v", took)
	}
	if cur, _ := versions.Current(); cur.String() != "0.1.91" {
		t.Fatalf("current = %v", cur)
	}
	if f := versions.Failed(); len(f) != 1 || f[0].String() != "0.1.92" {
		t.Fatalf("failed = %v", f)
	}
}

// lockedWriter serialises the supervisor's log with the test's reads of it.
type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
