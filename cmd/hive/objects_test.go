package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/camhive/hive/internal/auth"
	"github.com/camhive/hive/internal/capability"
	"github.com/camhive/hive/internal/detect"
	"github.com/camhive/hive/internal/detect/source"
	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/entitlements"
	"github.com/camhive/hive/internal/hiveagent"
	"github.com/camhive/hive/internal/hiveconfig"
	"github.com/camhive/hive/internal/objects"
	"github.com/camhive/hive/internal/protocol"
	"github.com/camhive/hive/internal/pull"
	"github.com/camhive/hive/internal/store"
	"github.com/camhive/hive/internal/update"
)

// ADR-0025: the sidecar and its model lie beside the hive's executable, as
// the engine does; CAMHIVE_DETECT_DIR names another directory for
// development. Any of the three files missing is no detector.
func TestTheDetectorIsFoundNextToTheHive(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows, and the detector runs on Linux only")
	}
	root := t.TempDir()
	lib, other := filepath.Join(root, "lib"), filepath.Join(root, "build")
	for _, d := range []string{lib, other} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	touch := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	hive, link := filepath.Join(lib, "hive"), filepath.Join(root, "hive")
	touch(hive)
	if err := os.Symlink(hive, link); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{lib, other} {
		for _, f := range []string{"camhive-detect", "nanodet_plus_m_320.ncnn.param", "nanodet_plus_m_320.ncnn.bin"} {
			override := ""
			if dir == other {
				override = other
			}
			if got, err := findDetector(link, override); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("without %s in %s: %+v, %v", f, dir, got, err)
			}
			touch(filepath.Join(dir, f))
		}
	}
	for override, dir := range map[string]string{"": lib, other: other} {
		got, err := findDetector(link, override)
		want := detectorFiles{binary: filepath.Join(dir, "camhive-detect"), model: filepath.Join(dir, "nanodet_plus_m_320.ncnn")}
		if err != nil || got != want {
			t.Fatalf("override %q: %+v, %v; want %+v", override, got, err, want)
		}
	}
	if _, err := findDetector(link, filepath.Join(root, "nowhere")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a wrong override must not fall back to the hive's own: %v", err)
	}
}

// ADR-0025, decision 7 (#220): a hive that is root runs only what its
// version's manifest lists, and in the box; any other runs the files as they
// are.
func TestAHiveThatIsRootPutsTheDetectorInItsBox(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the detector runs on Linux only")
	}
	dir := t.TempDir()
	files := detectorFiles{binary: filepath.Join(dir, "camhive-detect"), model: filepath.Join(dir, "nanodet_plus_m_320.ncnn")}
	log := slog.New(slog.DiscardHandler)
	if got, err := files.inBox(1000, log); err != nil || got != files {
		t.Errorf("not root: %+v, %v", got, err)
	}
	if _, err := files.inBox(0, log); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("root, a version without a manifest: %v", err)
	}
	listed := make([]update.BundleFile, 0, 6)
	for _, n := range append([]string{"camhive-detect"}, update.BundleFiles...) {
		listed = append(listed, update.BundleFile{Name: n, Role: update.Executable, SHA256: strings.Repeat("0", 64)})
	}
	write := func() {
		t.Helper()
		raw, err := update.NewManifest(runtime.GOOS, listed)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, update.ManifestName), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if _, err := files.inBox(0, log); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("root, a manifest without the model: %v", err)
	}
	for _, n := range []string{"nanodet_plus_m_320.ncnn.param", "nanodet_plus_m_320.ncnn.bin"} {
		listed = append(listed, update.BundleFile{Name: n, Role: update.Data, SHA256: strings.Repeat("0", 64)})
	}
	write()
	got, err := files.inBox(0, log)
	if err != nil || got.box == nil {
		t.Fatalf("root, all listed: %+v, %v", got, err)
	}
	t.Run("without the user", func(t *testing.T) {
		if raw, _ := os.ReadFile("/etc/passwd"); bytes.Contains(raw, []byte("camhive-detect:")) {
			t.Skip("this machine has the user camhive-detect: a hive is installed here")
		}
		if d, err := got.start(detect.Config{}); d != nil || !errors.Is(err, detect.ErrNoUser) {
			t.Errorf("%v, %v", d, err)
		}
	})
}

// `hive install` makes the detector's user, `hive uninstall` removes its
// files and not the user; neither fails for it.
func TestInstallAndUninstallSeeToTheDetector(t *testing.T) {
	defer func(a, b func() error, c func() bool) { makeDetectorUser, removeDetectorCopies, systemdHere = a, b, c }(makeDetectorUser, removeDetectorCopies, systemdHere)
	var did []string
	fail := errors.New("read-only")
	makeDetectorUser = func() error { did = append(did, "user"); return fail }
	removeDetectorCopies = func() error { did = append(did, "copies"); return fail }
	systemdHere = func() bool { return false } // no drop-ins in this test
	for cmd, want := range map[string]string{"install": "user", "uninstall": "copies", "start": "", "stop": "", "restart": ""} {
		did = nil
		var says bytes.Buffer
		afterControl(cmd, hiveconfig.Paths{}, &says)
		if strings.Join(did, " ") != want || (want != "") != strings.Contains(says.String(), "read-only") {
			t.Errorf("hive %s: did %q, said %q", cmd, did, &says)
		}
	}
}

// wholeHive is an assembled hive with its cloud link and its API as a test
// sees them.
type wholeHive struct {
	t     *testing.T
	parts *runtimeParts
	paths hiveconfig.Paths
	key   ed25519.PrivateKey
	iss   *auth.Issuer
	token string

	mu   sync.Mutex
	sent []protocol.Event // to the cloud
}

func newWholeHive(t *testing.T, ctx context.Context, log *slog.Logger, change func(*hiveconfig.Config)) *wholeHive {
	t.Helper()
	paths := hiveconfig.DefaultPaths().WithDataDir(t.TempDir())
	cfg, _, err := hiveconfig.Load(paths)
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := hiveconfig.LoadOrCreateKey(paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ArchiveDir, 0o750); err != nil {
		t.Fatal(err)
	}
	iss, _ := auth.NewIssuer("k1")
	raw, _ := json.Marshal(auth.Keys{"k1": iss.PublicKey()})
	if err := json.Unmarshal(raw, &cfg.CloudPublicKeys); err != nil {
		t.Fatal(err)
	}
	change(&cfg)
	parts, err := assemble(ctx, cfg, paths, key, "hv_test", "test", log)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	token, err := iss.Issue(auth.Claims{Account: "acc", HiveID: "hv_test", SessionID: "ses", Cameras: []string{"*"}, Role: auth.RoleOwner, IssuedAt: now, Expiry: now.Add(10 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	return &wholeHive{t: t, parts: parts, paths: paths, key: key, iss: iss, token: token}
}

type answer struct {
	status int
	body   []byte
}

func (a answer) into(t *testing.T, v any) {
	t.Helper()
	if a.status != http.StatusOK || json.Unmarshal(a.body, v) != nil {
		t.Fatalf("answer %d %s", a.status, a.body)
	}
}

func (h *wholeHive) ask(method, path string, body any) answer {
	h.t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+h.token)
	rec := httptest.NewRecorder()
	h.parts.handler.ServeHTTP(rec, req)
	return answer{rec.Code, rec.Body.Bytes()}
}

// license has the cloud push a licence with this analytics.level.
func (h *wholeHive) license(level string) {
	h.t.Helper()
	set := entitlements.OnPlan(entitlements.PlanFree).Set
	set[entitlements.AnalyticsLevel] = entitlements.S(level)
	now := time.Now()
	tokens, err := h.iss.IssueLicenseTokens(auth.License{HiveID: "hv_test", Entitlements: set, IssuedAt: now, ExpiresAt: now.Add(auth.LicenseTTL)})
	if err != nil {
		h.t.Fatal(err)
	}
	args, _ := json.Marshal(tokens)
	if r := h.parts.agent.Handle(context.Background(), protocol.Command{Name: "license.set", Args: args}); !r.OK {
		h.t.Fatalf("license.set = %+v", r)
	}
}

// detects says whether GET /v0/hive declares analytics.objects; the heartbeat
// must say the same.
func (h *wholeHive) detects() bool {
	h.t.Helper()
	beat := slices.Contains(h.parts.agent.Heartbeat().Capabilities, capability.AnalyticsObjects)
	var info struct{ Capabilities []string }
	h.ask("GET", "/v0/hive", nil).into(h.t, &info)
	api := slices.Contains(info.Capabilities, capability.AnalyticsObjects)
	if beat && !api { // the other way round, it came between the two answers
		h.t.Fatal("analytics.objects is in the heartbeat and not in the API")
	}
	return api
}

// cloud takes what the agent sends (hiveagent.Emitter).
func (h *wholeHive) cloud(_ context.Context, e protocol.Event) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sent = append(h.sent, e)
	return nil
}

// wantCloudTold: the cloud got the starts of motion, so many starts of a
// person, and in the heartbeat the capability; of a person no more than that
// there was one, and of nothing the box, the confidence or a picture.
func (h *wholeHive) wantCloudTold(persons int) {
	h.t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	names, beats := map[string]int{}, 0
	for _, e := range h.sent {
		names[e.Name]++
		if e.Name == hiveagent.EventHeartbeat && bytes.Contains(e.Data, []byte(`"`+capability.AnalyticsObjects+`"`)) {
			beats++
			continue
		}
		if s := string(e.Data); strings.Contains(s, `"box":`) || strings.Contains(s, "confidence") || strings.Contains(s, "thumbnail") {
			h.t.Errorf("sent to the cloud: %s %s", e.Name, e.Data)
		}
	}
	if beats == 0 || names["motion"] == 0 || names[objects.KindPerson] != persons {
		h.t.Errorf("heartbeats with the capability: %d; sent: %v", beats, names)
	}
}

// marks are the starts of motion the cloud got, each with its Camera and
// whether it was watched.
func (h *wholeHive) marks() []string {
	h.t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	var got []string
	for _, e := range h.sent {
		var d struct {
			Camera  string
			Watched bool
		}
		if e.Name == "motion" && json.Unmarshal(e.Data, &d) == nil {
			got = append(got, fmt.Sprint(d.Camera, " ", d.Watched))
		}
	}
	return got
}

func (h *wholeHive) wantMarks(want ...string) {
	h.t.Helper()
	if got := h.marks(); !slices.Equal(got, want) {
		h.t.Fatalf("the starts of motion were watched %q, want %q", got, want)
	}
}

// motion begins an episode on the Camera as the motion hub does.
func (h *wholeHive) motion(camera string) store.Event {
	h.t.Helper()
	e := store.Event{Camera: camera, Kind: "motion", At: time.Now(), Data: json.RawMessage(`{"source":"frames"}`)}
	var err error
	if e.ID, err = h.parts.store.Events().Begin(context.Background(), e); err != nil {
		h.t.Fatal(err)
	}
	h.parts.observeMotion(e)
	return e
}

// playedDetector is an Object detector that the test plays. It has judged no
// keyframe when an episode ends or it is closed, and says so as the real one.
type playedDetector struct {
	cfg    detect.Config
	ready  atomic.Bool
	closed atomic.Bool
	open   sync.Map // the episode's id by Camera
}

func (d *playedDetector) Begin(e detect.Episode) { d.open.Store(e.Camera, e.ID) }
func (d *playedDetector) End(camera string) {
	if id, ok := d.open.LoadAndDelete(camera); ok {
		d.cfg.Unwatched(id.(int64))
	}
}
func (d *playedDetector) Decodes(pull.Codec) bool { return true }
func (d *playedDetector) Ready() bool             { return d.ready.Load() }
func (d *playedDetector) Works() bool             { return d.ready.Load() }
func (d *playedDetector) Close() {
	d.closed.Store(true)
	d.open.Range(func(camera, _ any) bool { d.End(camera.(string)); return true })
}

type noKeyframes struct{}

func (noKeyframes) Serve(context.Context, time.Time, pull.Consumer) {}

// playDetector gives the hive object detection as it is wired, but for the
// sidecar, the engine and the archive, and runs it with the motion hub until
// ctx ends and stop has returned. The link to the cloud lasts as long as the
// test. The detectors it starts come over the channel.
func (h *wholeHive) playDetector(ctx context.Context, log *slog.Logger) (started <-chan *playedDetector, stop func()) {
	detectors := make(chan *playedDetector, 8)
	o := h.parts.objectOptions(h.parts.deps.Licensed, detectorFiles{}, log)
	o.Start = func(cfg detect.Config) (objects.Detector, error) {
		d := &playedDetector{cfg: cfg}
		detectors <- d
		return d, nil
	}
	o.Source = func(string) (source.Source, bool) {
		return source.Source{Keyframes: noKeyframes{}, Stream: camera.Sub}, true
	}
	o.Thumbnail = func(context.Context, string, string, time.Time, int64, []byte) error { return nil }
	h.parts.objects = objects.New(o)
	go h.parts.agent.Run(h.t.Context(), h.cloud, time.Second)
	return detectors, h.parts.runMotion(ctx)
}

// The wiring's rules without a sidecar (#214): detection follows the licence
// that the cloud pushes, the hive declares analytics.objects once a sidecar
// is ready, and the cloud hears of an episode's motion, of its person, and
// when nobody looked after all (#226).
func TestTheHiveDetectsAsItsLicenceSaysAndTellsTheCloud(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		log := slog.New(slog.DiscardHandler)
		h := newWholeHive(t, ctx, log, func(*hiveconfig.Config) {})
		defer h.parts.close()
		h.license("motion")
		started, stop := h.playDetector(ctx, log)
		defer func() { cancel(); stop() }()
		pass := func() { time.Sleep(6 * time.Second); synctest.Wait() } // the licence is looked at every 5 s

		pass()
		if len(started) != 0 || h.detects() {
			t.Fatalf("with only motion in the licence: %d detectors, capability %v", len(started), h.detects())
		}
		h.license("persons")
		pass()
		if len(started) != 1 || h.detects() {
			t.Fatalf("before the sidecar is ready: %d detectors, want 1; capability %v", len(started), h.detects())
		}
		d := <-started
		h.motion("cam_0")
		d.ready.Store(true)
		if !h.detects() {
			t.Fatal("no capability although the sidecar is ready")
		}

		motion := h.motion("cam_1")
		d.cfg.Sink.Found(ctx, detect.Decision{Camera: motion.Camera, Episode: motion.ID, At: motion.At, Class: "person", Score: 0.8, Box: detect.Box{Right: 1, Bottom: 1}, Picture: []byte("a person")})
		pass()
		motion.End = time.Now()
		h.parts.observeMotion(motion)
		pass()
		own, err := h.parts.store.Events().Range(ctx, motion.Camera, motion.At, motion.End)
		if err != nil || len(own) != 2 || own[1].Kind != objects.KindPerson || own[1].End.IsZero() || !strings.Contains(string(own[1].Data), `"box":`) {
			t.Fatalf("the hive's own events: %+v, %v", own, err)
		}
		h.wantCloudTold(1)

		d.cfg.Unwatched(h.motion("cam_1").ID)
		pass()
		h.wantCloudTold(1)
		h.wantMarks("cam_0 false", "cam_1 true", "cam_1 true", "cam_1 false")

		h.motion("cam_2")
		h.license("motion")
		pass()
		h.wantMarks("cam_0 false", "cam_1 true", "cam_1 true", "cam_1 false", "cam_2 true", "cam_2 false")
		if !d.closed.Load() || !h.detects() {
			t.Fatalf("after the licence went: detector closed %v, want true; capability %v, want still true", d.closed.Load(), h.detects())
		}
	})
}

// A hive that stops takes no promise back: every restart and every update
// would tell of a motion that nobody checked. A hive in the foreground still
// has its link to the cloud then. The hub ends the episode it has, and the
// detector's end leaves the other open.
func TestAHiveThatStopsDoesNotTellOfUncheckedMotion(t *testing.T) {
	t.Run("by a signal", func(t *testing.T) { stopsQuietly(t, func(cancel, stop func()) { cancel(); synctest.Wait(); stop() }) })
	t.Run("because its API ended", func(t *testing.T) { stopsQuietly(t, func(_, stop func()) { stop() }) })
}

func stopsQuietly(t *testing.T, end func(cancel, stop func())) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		log := slog.New(slog.DiscardHandler)
		defer cancel()
		h := newWholeHive(t, ctx, log, func(*hiveconfig.Config) {})
		defer h.parts.close()
		h.license("persons")
		started, stop := h.playDetector(ctx, log)
		synctest.Wait()
		(<-started).ready.Store(true)
		h.parts.motion.CameraSource("cam_1", true)
		h.parts.motion.CameraMotion("cam_1", true, time.Now())
		synctest.Wait()
		h.motion("cam_2")
		time.Sleep(2 * time.Second)
		h.wantMarks("cam_1 true", "cam_2 true")
		end(cancel, stop)
		time.Sleep(2 * time.Second)
		h.wantMarks("cam_1 true", "cam_2 true")
	})
}
