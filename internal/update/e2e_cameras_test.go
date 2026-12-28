package update_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/camhive/hive/internal/camsim"
	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/hiveconfig"
	"github.com/camhive/hive/internal/store"
	"github.com/camhive/hive/internal/testports"
	"github.com/camhive/hive/internal/update"
)

// ADR-0018, amendment 2026-12-26 (#252), with real processes and a real engine.
// This is no test with an older release: all three hives are one build under
// three version numbers, so the cameras change with the switch, not the hives,
// and all announce the same rules. For the first update the rule about
// referrals is taken out of the old hive's answer on its way to the updater, as
// if the new version had brought it: that update stays. The second is judged by
// the answers as they are: it goes back for a camera that sends nothing, and for
// one refused by a rule of both.
func TestUpdatesBetweenHivesOfOneBuildAreJudgedByTheirCameras(t *testing.T) {
	if testing.Short() || runtime.GOOS == "windows" {
		t.Skip("integration test (builds the hive, simulates cameras)")
	}
	engine, err := exec.LookPath("mediamtx")
	if err != nil {
		t.Skipf("skipping: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	ports := testports.Get(t, 7)
	sim, err := camsim.New(camsim.Config{Host: "127.0.0.1", RTSPPort: ports[0], APIPort: ports[1], ONVIFPort: ports[2], WorkDir: t.TempDir(),
		Cameras: []camsim.Camera{{Name: "sim", Codec: camsim.H264, FPS: 10, Main: camsim.Resolution{Width: 320, Height: 180}}}})
	if errors.Is(err, camsim.ErrMissingTool) {
		t.Skipf("skipping: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sim.Stop)
	if err := sim.Start(ctx); err != nil {
		t.Fatal(err)
	}
	front, door := startDoor(t, ports[0]), startDoor(t, ports[0])

	data := t.TempDir()
	t.Setenv("CAMHIVE_DATA_DIR", data)
	t.Setenv("CAMHIVE_UPDATER_DIR", t.TempDir()) // the hive reads the journal there
	if err := os.WriteFile(filepath.Join(data, "hive.yaml"), fmt.Appendf(nil,
		"listen_addr: 127.0.0.1:%d\ntls_listen_addr: \"\"\nengine_api_port: %d\nengine_webrtc_port: %d\nengine_webrtc_udp_port: %d\n",
		ports[3], ports[4], ports[5], ports[6]), 0o600); err != nil {
		t.Fatal(err)
	}
	frontID, doorID := addCamera(t, data, front), addCamera(t, data, door)

	bundle := func(ver string) string {
		dir := t.TempDir()
		buildHive(t, dir, ver)
		standIns(t, dir)
		raw := read(t, engine)
		if err := os.WriteFile(filepath.Join(dir, "mediamtx"), []byte(raw), 0o755); err != nil { //nolint:gosec // an executable
			t.Fatal(err)
		}
		return dir
	}
	versions := update.OpenVersions(t.TempDir())
	if err := versions.Seed(v(t, "0.1.90"), bundle("0.1.90")); err != nil {
		t.Fatal(err)
	}
	health := update.HTTPHealth(fmt.Sprintf("http://127.0.0.1:%d", ports[3]), &http.Client{Timeout: time.Second})
	var ruleIsNew atomic.Bool
	asked := func(ctx context.Context) (update.Health, error) {
		h, err := health(ctx)
		if ruleIsNew.Load() && h.Version.String() == "0.1.90" {
			h.Rules = slices.DeleteFunc(h.Rules, func(rule string) bool { return rule == "redirect" })
		}
		return h, err
	}
	reports := make(chan string, 4)
	offer := &dirChannel{}
	sup := update.NewSupervisor(update.SupervisorConfig{
		Versions: versions, Runner: update.ExecRunner{Stdout: io.Discard, Stderr: io.Discard, Grace: 10 * time.Second}, Health: asked,
		Policy: func() update.Policy {
			return update.Policy{Mode: update.Automatic, Window: update.AllDay, Source: offer}
		},
		Hive: "hv_e2e", Updater: v(t, "0.1.90"), Logger: slog.New(slog.NewTextHandler(t.Output(), nil)),
		CheckEvery: time.Hour, HealthTimeout: 45 * time.Second, Poll: 250 * time.Millisecond, Restart: time.Second, Settle: time.Second,
		Report: func(kind string, data map[string]any) {
			raw, _ := json.Marshal(data)
			reports <- kind + " " + string(raw)
		},
	})
	done := make(chan struct{})
	go func() { defer close(done); sup.Run(ctx) }()
	defer func() { cancel(); <-done }()
	bothRecord := func() {
		t.Helper()
		for {
			h, err := health(ctx)
			if err == nil && h.Recording == 2 {
				return
			}
			if ctx.Err() != nil {
				t.Fatalf("both cameras never recorded: %+v, %v", h, err)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	install := func(ver string, atSwitch func()) string {
		t.Helper()
		offer.offer(update.Target{Version: v(t, ver), Rollout: 100}, bundle(ver), atSwitch)
		sup.CheckNow(ctx)
		select {
		case r := <-reports:
			return r
		default:
			t.Fatalf("%s: nothing reported", ver)
			return ""
		}
	}

	bothRecord()
	ruleIsNew.Store(true)
	if got, want := install("0.1.91", func() { door.is.Store(refers) }), `update.applied {"from":"0.1.90","to":"0.1.91"}`; got != want {
		t.Fatalf("refused by a new rule: %s, want %s", got, want)
	}
	if h, err := health(ctx); err != nil || h.Recording != 1 || !strings.Contains(fmt.Sprint(h.Cameras), "{"+doorID+" refused redirect redirect}") {
		t.Fatalf("after it: %+v, %v", h, err)
	}
	door.is.Store(films)
	bothRecord()
	got := install("0.1.92", func() { door.is.Store(refers); front.is.Store(silent) })
	broken, refused := `{"camera":"`+frontID+`","reason":"no_video"}`, `{"camera":"`+doorID+`","reason":"redirect","same_rule":true}`
	report := func(cams string) string {
		return `update.rolled_back {"cameras":[` + cams + `],"from":"0.1.91","to":"0.1.92"}`
	}
	if got != report(broken+","+refused) && got != report(refused+","+broken) { // the hive lists them in any order
		t.Fatalf("one broken, one refused by a rule of both: %s", got)
	}
	if cur, _ := versions.Current(); cur.String() != "0.1.91" {
		t.Fatalf("current = %v", cur)
	}
}

// dirChannel offers the bundle in a directory; atSwitch runs when it is
// fetched, just before the old hive stops.
type dirChannel struct {
	now atomic.Pointer[dirOffer]
}

type dirOffer struct {
	target   update.Target
	dir      string
	atSwitch func()
}

func (c *dirChannel) offer(target update.Target, dir string, atSwitch func()) {
	c.now.Store(&dirOffer{target, dir, atSwitch})
}

func (c *dirChannel) Check(context.Context) (update.Target, error) {
	if o := c.now.Load(); o != nil {
		return o.target, nil
	}
	return update.Target{}, errors.New("nothing offered")
}

func (c *dirChannel) Fetch(_ context.Context, dst string) error {
	o := c.now.Load()
	o.atSwitch()
	return os.CopyFS(dst, os.DirFS(o.dir))
}

// What the device at a cameraDoor does with a new connection. A connection
// that is open goes on as it is.
const (
	films  int32 = iota // it is the simulated camera
	refers              // to another host
	silent              // takes the connection and says nothing
)

// cameraDoor stands at a camera's address, in front of the simulated one.
type cameraDoor struct {
	addr string
	is   atomic.Int32
}

func startDoor(t *testing.T, simPort int) *cameraDoor {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	d := &cameraDoor{addr: ln.Addr().String()}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go d.serve(c, simPort)
		}
	}()
	return d
}

func (d *cameraDoor) serve(c net.Conn, simPort int) {
	defer func() { _ = c.Close() }()
	switch d.is.Load() {
	case films:
		sim, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", simPort)) //nolint:noctx // ends with either side
		if err != nil {
			return
		}
		go func() { _, _ = io.Copy(sim, c); _ = sim.Close() }()
		_, _ = io.Copy(c, sim)
	case refers:
		for lines := bufio.NewScanner(c); lines.Scan(); {
			if seq, ok := strings.CutPrefix(lines.Text(), "CSeq:"); ok {
				_, _ = fmt.Fprintf(c, "RTSP/1.0 302 Found\r\nCSeq:%s\r\nLocation: rtsp://127.0.0.2:554/x\r\n\r\n", seq)
			}
		}
	default:
		_, _ = io.Copy(io.Discard, c)
	}
}

// addCamera puts a camera at d into the store of the hive in data, which does
// not run yet, and returns its id.
func addCamera(t *testing.T, data string, d *cameraDoor) string {
	t.Helper()
	paths := hiveconfig.Paths{}.WithDataDir(data)
	key, _, err := hiveconfig.LoadOrCreateKey(paths)
	if err != nil {
		t.Fatal(err)
	}
	sk, err := hiveconfig.StoreKey(key)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), paths.DB, sk)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	c, err := camera.New(camera.Spec{Name: "Camera", Source: camera.Source{Kind: camera.SourceRTSP, Address: "rtsp://" + d.addr + "/sim/main"}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Cameras().Put(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	return string(c.ID)
}
