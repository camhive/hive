package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/camsim"
	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/hiveapp"
	"github.com/camhive/hive/internal/hiveconfig"
	"github.com/camhive/hive/internal/recording"
	"github.com/camhive/hive/internal/testports"
	"github.com/camhive/hive/internal/video/enginetest"
)

// foreground is `hive run`, in a process group of its own that its engine
// shares, as at a terminal.
type foreground struct {
	t     *testing.T
	paths hiveconfig.Paths
	api   string // of the hive
	cmd   *exec.Cmd
	log   *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// dataDir makes the data directory of a hive with ports of its own.
func dataDir(t *testing.T) (paths hiveconfig.Paths, api string) {
	t.Helper()
	paths = hiveconfig.DefaultPaths().WithDataDir(t.TempDir())
	ports := testports.Get(t, 4)
	api = "127.0.0.1:" + strconv.Itoa(ports[0])
	cfg, err := yaml.Marshal(map[string]any{"listen_addr": api, "tls_listen_addr": "", "archive_dir": paths.Archive, "min_free_gb": 0, "updates": "manual",
		"engine_api_port": ports[1], "engine_webrtc_port": ports[2], "engine_webrtc_udp_port": ports[3]})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.Config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	return paths, api
}

func (f *foreground) engineDir() string { return filepath.Join(f.paths.Data, "engine") }

// start runs the hive with the engine first in this test's PATH.
func (f *foreground) start() {
	f.t.Helper()
	f.log = &syncBuffer{}
	f.cmd = exec.Command(os.Args[0], "run")
	f.cmd.Env = append(os.Environ(), hiveEnv+"=1", "CAMHIVE_DATA_DIR="+f.paths.Data, "CAMHIVE_UPDATER_DIR="+filepath.Join(f.paths.Data, "updater"))
	f.cmd.Stdout, f.cmd.Stderr = f.log, f.log
	f.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	f.cmd.WaitDelay = time.Second // an engine left behind holds none of the hive's output
	if err := f.cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	group := f.cmd.Process.Pid
	f.t.Cleanup(func() { _ = syscall.Kill(-group, syscall.SIGKILL) })
}

// stopped waits for the hive to end and checks that it was the last of its
// group.
func (f *foreground) stopped() {
	f.t.Helper()
	err := f.cmd.Wait()
	if !errors.Is(syscall.Kill(-f.cmd.Process.Pid, 0), syscall.ESRCH) {
		f.t.Error("the hive has ended before its engine")
	}
	if err != nil {
		f.t.Errorf("the hive ended with %v", err)
	}
	if f.t.Failed() {
		f.t.Logf("the hive's log:\n%s", f.log)
	}
}

func (f *foreground) until(what string, done func() bool) {
	f.t.Helper()
	for end := time.Now().Add(30 * time.Second); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			f.t.Fatalf("not within 30 s: %s\n%s", what, f.log)
		}
	}
}

func (f *foreground) said(text string) func() bool {
	return func() bool { return strings.Contains(f.log.String(), text) }
}

func (f *foreground) answers() bool {
	resp, err := http.Get("http://" + f.api + "/healthz")
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// withStandIn puts the stand-in for MediaMTX first in PATH.
func withStandIn(t *testing.T, behaviour string) {
	t.Helper()
	dir := t.TempDir()
	enginetest.Install(t, dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(enginetest.Env, behaviour)
}

// #233: the hive never exits before its engine, however far the engine is and
// whichever way it is stopped; and the engine gets its time to finish.
func TestAStoppedHiveEndsAfterItsEngine(t *testing.T) {
	term := func(f *foreground) error { return f.cmd.Process.Signal(syscall.SIGTERM) }
	ctrlC := func(f *foreground) error { return syscall.Kill(-f.cmd.Process.Pid, syscall.SIGINT) } // the terminal signals the whole group
	for _, c := range []struct {
		name, behaviour string
		stop            func(*foreground) error
	}{
		{"SIGTERM", "", term},
		{"Ctrl-C", "", ctrlC},
		{"SIGTERM while the engine starts", enginetest.Silent, term},
		{"an engine that ignores the signal", enginetest.Deaf, term},
	} {
		t.Run(c.name, func(t *testing.T) {
			withStandIn(t, c.behaviour)
			paths, api := dataDir(t)
			f := &foreground{t: t, paths: paths, api: api}
			f.start()
			f.until("the engine and the API", func() bool { return enginetest.PID(f.engineDir()) != 0 && f.answers() })
			began := time.Now()
			if err := c.stop(f); err != nil {
				t.Fatal(err)
			}
			f.stopped()
			took := time.Since(began)
			if took > 20*time.Second {
				t.Errorf("the stop took %v: hive-updater kills a hive after 30 s", took)
			}
			if c.behaviour == enginetest.Deaf && took < 10*time.Second {
				t.Errorf("the engine was killed after %v, without its time to finish", took)
			}
			if finished := enginetest.Finished(f.engineDir()); finished != (c.behaviour != enginetest.Deaf) {
				t.Errorf("the engine finished: %v", finished)
			}
		})
	}
}

// #233: a hive whose API cannot open its port ends its engine too, before the
// store closes under it.
func TestAHiveWithoutItsAPIEndsItsEngine(t *testing.T) {
	withStandIn(t, "")
	ports := testports.Get(t, 3)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	log := slog.New(slog.DiscardHandler)
	h := newWholeHive(t, t.Context(), log, func(cfg *hiveconfig.Config) {
		cfg.MinFreeGB, cfg.EngineAPIPort, cfg.EngineWebRTCPort, cfg.EngineWebRTCUDPPort = 0, ports[0], ports[1], ports[2]
	})
	p := &program{log: log, done: make(chan struct{})}
	go p.serve(t.Context(), hiveapp.New(hiveapp.Config{ListenAddr: taken.Addr().String(), Logger: log, Handler: h.parts.handler}), h.parts, log)
	select {
	case <-p.done:
	case <-time.After(20 * time.Second):
		t.Fatal("serve does not return")
	}
	if pid := enginetest.PID(filepath.Join(h.paths.Data, "engine")); pid != 0 && !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		t.Error("serve returned before the engine had ended")
	}
}

// oneCamera puts a simulated camera into the hive's store.
func oneCamera(t *testing.T, paths hiveconfig.Paths) camera.ID {
	t.Helper()
	ports := testports.Get(t, 3)
	sim, err := camsim.New(camsim.Config{Host: "127.0.0.1", RTSPPort: ports[0], APIPort: ports[1], ONVIFPort: ports[2], WorkDir: t.TempDir(),
		Cameras: []camsim.Camera{{Name: "door", Codec: camsim.H264, FPS: 10, Main: camsim.Resolution{Width: 640, Height: 360}}},
	}, camsim.WithLogger(slog.New(slog.DiscardHandler)))
	if errors.Is(err, camsim.ErrMissingTool) && os.Getenv("CAMSIM_REQUIRE_TOOLS") == "" {
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sim.Stop)
	if err := sim.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	url := fmt.Sprintf("rtsp://127.0.0.1:%d/door/main", ports[0])
	c, err := camera.New(camera.Spec{Name: "Door", Source: camera.Source{Kind: camera.SourceRTSP, Address: url},
		Streams: map[camera.Stream]camera.StreamSpec{camera.Main: {URL: url}}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	st, err := openStore(t.Context(), paths)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.Cameras().Put(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	return c.ID
}

func (f *foreground) segments(cam camera.ID) []string {
	all, _ := filepath.Glob(filepath.Join(f.paths.Archive, string(cam), "main", "*.mp4"))
	return all
}

// recorded reads how long a segment is, 0 for one that no player opens.
func recorded(path string) time.Duration {
	raw, _ := os.ReadFile(path)
	d, _ := archive.FMP4Duration(raw)
	return d
}

// #233 with the real engine: a hive stopped while it records closes its
// segment. The next one, which finds an engine that a hive before it left
// behind, ends that, says so and records; and one that is killed takes its
// engine along.
func TestAHiveRecordsAgainAfterEveryEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	paths, api := dataDir(t)
	f := &foreground{t: t, paths: paths, api: api}
	cam := oneCamera(t, paths)
	recordsAgain := func() string {
		t.Helper()
		before := len(f.segments(cam))
		f.start()
		f.until("a segment of three seconds", func() bool {
			s := f.segments(cam)
			return len(s) > before && recorded(s[len(s)-1]) > 3*time.Second
		})
		s := f.segments(cam)
		return s[len(s)-1]
	}

	last := recordsAgain()
	was := recorded(last)
	f.until("the next fragment of a second", func() bool { return recorded(last) > was })
	was = recorded(last)
	time.Sleep(600 * time.Millisecond) // these pictures are in no fragment yet
	_ = f.cmd.Process.Signal(syscall.SIGTERM)
	f.stopped()
	if !f.said(`msg="mediamtx exited"`)() || !f.said(`state="exit status 0"`)() {
		t.Errorf("the engine did not end by itself:\n%s", f.log)
	}
	if now := recorded(last); now < was+300*time.Millisecond {
		t.Errorf("the segment has %v and had %v 0.6 s before the stop: its end is lost", now, was)
	}

	engine, err := exec.LookPath("mediamtx")
	if err != nil {
		t.Fatal(err)
	}
	orphan := exec.Command("sh", "-c", `"$0" "$1" >/dev/null 2>&1 & echo $!`, engine, filepath.Join(f.engineDir(), "mediamtx.yml"))
	orphan.Dir = f.engineDir()
	out, err := orphan.Output()
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()
	time.Sleep(time.Second) // it listens
	if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		t.Fatal("no leftover, so this shows nothing")
	}
	recordsAgain()
	if !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		t.Error("the leftover engine is still there")
	}

	_ = f.cmd.Process.Kill()
	_ = f.cmd.Wait()
	f.until("the end of the killed hive's engine", func() bool { return errors.Is(syscall.Kill(-f.cmd.Process.Pid, 0), syscall.ESRCH) })
	recordsAgain()
	_ = f.cmd.Process.Signal(syscall.SIGTERM)
	f.stopped()

	st, err := openStore(t.Context(), paths)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	log, err := st.Actions().Recent(t.Context(), 20)
	if err != nil {
		t.Fatal(err)
	}
	ended := 0
	for _, a := range log {
		if a.Action == "engine.leftover_ended" && a.Actor == "hive" {
			ended++
		}
	}
	if ended != 1 {
		t.Errorf("%d leftovers in the action log, want 1: %+v", ended, log)
	}
}

// #233: ports that somebody else holds are no silent end of recording. The
// owner sees it as "recording stopped", and the hive starts its engine once
// they are free.
func TestAHiveWithoutItsPortsSaysThatItDoesNotRecord(t *testing.T) {
	withStandIn(t, "")
	ports := testports.Get(t, 4)
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", ports[0]))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	h := newWholeHive(t, t.Context(), log, func(cfg *hiveconfig.Config) {
		cfg.MinFreeGB, cfg.EngineAPIPort, cfg.EngineWebRTCPort, cfg.EngineWebRTCUDPPort = 0, ports[0], ports[1], ports[2]
	})
	p := &program{log: log, done: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	go p.serve(ctx, hiveapp.New(hiveapp.Config{ListenAddr: fmt.Sprintf("127.0.0.1:%d", ports[3]), Logger: log, Handler: h.parts.handler}), h.parts, log)
	defer func() { cancel(); <-p.done }()

	h.until("the reason", 10*time.Second, func() bool {
		err := h.parts.ingest.Down()
		return err != nil && strings.Contains(err.Error(), strconv.Itoa(ports[0]))
	})
	for range recording.Confirm {
		h.parts.recording.Check(ctx)
	}
	var info struct {
		NotRecording *struct{ Reason string } `json:"not_recording"`
	}
	h.ask("GET", "/v0/hive", nil).into(t, &info)
	if info.NotRecording == nil || info.NotRecording.Reason != "engine_down" {
		t.Errorf("GET /v0/hive: %+v, want not_recording with engine_down", info.NotRecording)
	}
	_ = ln.Close()
	h.until("the engine", 10*time.Second, func() bool { return h.parts.ingest.Down() == nil })
	if st := h.parts.recording.Check(ctx); !st.Recording() {
		t.Errorf("with its ports free: %+v", st)
	}
}

// #283: hive-updater ends a hive that stands still with SIGQUIT. The hive leaves
// what it was doing in its log directory, the next one keeps it and says where,
// and its engine is gone.
func TestAHiveEndedForStandingStillSaysWhatItWasDoing(t *testing.T) {
	withStandIn(t, "")
	paths, api := dataDir(t)
	f := &foreground{t: t, paths: paths, api: api}
	f.start()
	f.until("the engine and the API", func() bool { return enginetest.PID(f.engineDir()) != 0 && f.answers() })
	now, last := filepath.Join(paths.Logs, goroutinesNow), filepath.Join(paths.Logs, goroutinesLast)
	if raw, err := os.ReadFile(now); err != nil || len(raw) != 0 {
		t.Fatalf("while it runs: %q, %v", raw, err)
	}
	if st, err := os.Stat(now); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("readable by others: %v, %v", st.Mode(), err)
	}
	if err := f.cmd.Process.Signal(syscall.SIGQUIT); err != nil {
		t.Fatal(err)
	}
	_ = f.cmd.Wait()
	raw, err := os.ReadFile(now)
	if err != nil || !strings.Contains(string(raw), "ingest.(*Ingest).Run") || !strings.Contains(string(raw), "health.(*Monitor).Run") {
		t.Fatalf("%v, wrote %d bytes: %.300s", err, len(raw), raw)
	}
	f.start()
	f.until("the next hive", f.answers)
	if kept, err := os.ReadFile(last); err != nil || !bytes.Equal(kept, raw) {
		t.Fatalf("kept %d bytes of %d: %v", len(kept), len(raw), err)
	}
	if !f.said("goroutines.last.txt")() {
		t.Fatalf("the log does not name the file:\n%s", f.log)
	}
	_ = f.cmd.Process.Signal(syscall.SIGTERM)
	f.stopped()
}
