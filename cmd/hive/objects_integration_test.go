//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/camhive/hive/internal/camsim"
	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/hiveapp"
	"github.com/camhive/hive/internal/hiveconfig"
	"github.com/camhive/hive/internal/store"
	"github.com/camhive/hive/internal/testports"
)

type timelineEvent struct {
	ID   int64
	Kind string
	At   time.Time
	End  *time.Time
	Data struct {
		Episode    int64
		Class      string
		Confidence float64
		Box        []float64
	}
}

// events are a camera's of one kind, as the API lists them.
func (h *wholeHive) events(cam camera.ID, kind string) []timelineEvent {
	h.t.Helper()
	now := time.Now().UTC()
	var all []timelineEvent
	h.ask("GET", fmt.Sprintf("/v0/cameras/%s/events?from=%s&to=%s", cam, now.Add(-time.Hour).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339)), nil).into(h.t, &all)
	return slices.DeleteFunc(all, func(e timelineEvent) bool { return e.Kind != kind })
}

func (h *wholeHive) until(what string, limit time.Duration, done func() bool) {
	h.t.Helper()
	for end := time.Now().Add(limit); !done(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			h.t.Fatalf("not within %v: %s", limit, what)
		}
	}
}

// figure writes the person of the detector's own test picture (nobody real:
// detect/testdata/draw.py) as an object for camsim.
func figure(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("../../detect/testdata/person.jpg")
	if err != nil {
		t.Fatal(err)
	}
	scene, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	cut := image.NewRGBA(image.Rect(0, 0, 128, 324))
	draw.Draw(cut, cut.Bounds(), scene, image.Pt(236, 36), draw.Src)
	var out bytes.Buffer
	if err := png.Encode(&out, cut); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "person.png")
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// crossings starts two simulated cameras, still for 16 s and crossed for 8 s
// in turn: one by a figure, one by a light box.
func crossings(t *testing.T, log *slog.Logger) (urls map[string]func(stream string) string) {
	t.Helper()
	ports := testports.Get(t, 3)
	const period = 24 * time.Second
	sim, err := camsim.New(camsim.Config{
		Host: "127.0.0.1", RTSPPort: ports[0], APIPort: ports[1], ONVIFPort: ports[2], WorkDir: t.TempDir(),
		Cameras: []camsim.Camera{
			{Name: "person", Codec: camsim.H264, FPS: 15, Motion: period, Object: figure(t)},
			{Name: "box", Codec: camsim.H265, FPS: 15, Motion: period},
		},
	}, camsim.WithLogger(log))
	if errors.Is(err, camsim.ErrMissingTool) {
		t.Fatalf("this run needs the tools: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sim.Stop)
	if err := sim.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	urls = map[string]func(string) string{}
	for _, name := range []string{"person", "box"} {
		urls[name] = func(stream string) string {
			return fmt.Sprintf("rtsp://127.0.0.1:%d/%s/%s", ports[0], name, stream)
		}
	}
	return urls
}

// ADR-0025 end to end (#214): the whole hive over two simulated cameras with
// the built sidecar. Once the licence has it, the figure becomes one
// object.person Event whose thumbnail the API serves, and the light box
// none; the thumbnail is sealed with the archive and refused while it is
// locked, the Event still listed; the cloud hears of the person and that the
// detector looked at every episode, and gets no picture (#226); and a stop
// leaves nothing open.
func TestAPersonBecomesAnEventWithAThumbnail(t *testing.T) {
	if os.Getenv(detectDirEnv) == "" {
		t.Skip(detectDirEnv + " is not set: no built sidecar (task detect:build, then task detect:test)")
	}
	if os.Geteuid() == 0 {
		t.Skip("a hive that is root refuses the sidecar without its own user")
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	ports := testports.Get(t, 3)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newWholeHive(t, ctx, log, func(cfg *hiveconfig.Config) {
		cfg.MinFreeGB, cfg.EngineAPIPort, cfg.EngineWebRTCPort, cfg.EngineWebRTCUDPPort = 0, ports[0], ports[1], ports[1]
	})
	parts, now := h.parts, time.Now()
	if parts.ingest == nil {
		t.Fatal("this run needs mediamtx")
	}
	h.license("motion")

	cams := map[string]camera.ID{}
	for name, url := range crossings(t, log) {
		cam, _ := camera.New(camera.Spec{
			Name: name, Source: camera.Source{Kind: camera.SourceRTSP, Address: url("main")},
			Streams: map[camera.Stream]camera.StreamSpec{camera.Main: {URL: url("main")}, camera.Sub: {URL: url("sub")}},
		}, now)
		if err := parts.store.Cameras().Put(ctx, cam); err != nil {
			t.Fatal(err)
		}
		cams[name] = cam.ID
	}
	p := &program{log: log, done: make(chan struct{})}
	go p.serve(ctx, hiveapp.New(hiveapp.Config{ListenAddr: fmt.Sprintf("127.0.0.1:%d", ports[2]), Logger: log, Handler: parts.handler}), parts, log)
	stop := func() { cancel(); <-p.done }
	defer stop()
	go parts.agent.Run(ctx, h.cloud, time.Second)

	time.Sleep(6 * time.Second) // the licence is looked at every 5 s
	if h.detects() {
		t.Fatal("a detector although the licence has only motion")
	}
	h.license("persons")
	h.until("the capability", 15*time.Second, h.detects)

	var seen timelineEvent
	h.until("a person's event with an end", 90*time.Second, func() bool {
		all := h.events(cams["person"], "object.person")
		if len(all) == 0 {
			return false
		}
		seen = all[0]
		return seen.End != nil
	})
	h.until("motion on both cameras", 30*time.Second, func() bool {
		return len(h.events(cams["person"], "motion")) > 0 && len(h.events(cams["box"], "motion")) > 0 && h.events(cams["box"], "motion")[0].End != nil
	})
	moved := h.events(cams["person"], "motion")[0]
	if d := seen.Data; d.Class != "person" || d.Confidence < 0.45 || len(d.Box) != 4 || d.Box[3] < 0.8 || d.Episode != moved.ID {
		t.Errorf("event %+v of the motion %d", seen, moved.ID)
	}
	if !seen.End.Equal(*moved.End) && !seen.End.Equal(seen.At) {
		t.Errorf("the event ends at %v, the motion at %v", seen.End, moved.End)
	}
	if per := h.events(cams["person"], "object.person"); len(per) > len(h.events(cams["person"], "motion")) {
		t.Errorf("more than one event for an episode: %+v", per)
	}
	if none := h.events(cams["box"], "object.person"); len(none) != 0 {
		t.Errorf("a person on the camera with the box: %+v", none)
	}

	picture := fmt.Sprintf("/v0/cameras/%s/events/%d/thumbnail", cams["person"], seen.ID)
	clear := h.ask("GET", picture, nil)
	img, err := jpeg.Decode(bytes.NewReader(clear.body))
	if clear.status != 200 || err != nil || max(img.Bounds().Dx(), img.Bounds().Dy()) > 320 || img.Bounds().Dy() < 2*img.Bounds().Dx() {
		t.Fatalf("thumbnail: %d, %d bytes, %v", clear.status, len(clear.body), err)
	}
	t.Logf("motion %v to %v; person at %.2f from %+.2f s after its start; thumbnail %v, %d bytes",
		moved.At.Format("15:04:05.0"), moved.End.Format("15:04:05.0"), seen.Data.Confidence, seen.At.Sub(moved.At).Seconds(), img.Bounds().Size(), len(clear.body))

	h.lockAndUnlock(parts.archive, cams["person"], seen.ID, picture, clear.body)
	h.wantCloudTold(len(h.events(cams["person"], "object.person")))
	if marks := h.marks(); slices.ContainsFunc(marks, func(m string) bool { return strings.HasSuffix(m, " false") }) {
		t.Errorf("motion that nobody looked at: %v", marks)
	}

	stop()
	storeKey, _ := hiveconfig.StoreKey(h.key)
	st, err := store.Open(context.Background(), h.paths.DB, storeKey)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if n, err := st.Events().CloseOpen(context.Background()); err != nil || n != 0 {
		t.Errorf("%d events left open by a clean stop, %v", n, err)
	}
}

// source is what the API says the detector looks at on a camera, "" when it
// says nothing yet.
func (h *wholeHive) source(cam camera.ID) string {
	h.t.Helper()
	var care struct {
		Detection *struct{ Source, Keyframes, Snapshot string }
	}
	h.ask("GET", fmt.Sprintf("/v0/cameras/%s/care", cam), nil).into(h.t, &care)
	if care.Detection == nil {
		return ""
	}
	return strings.TrimRight(fmt.Sprintf("%s %s %s", care.Detection.Source, care.Detection.Keyframes, care.Detection.Snapshot), " ")
}

// ADR-0025, decision 2, end to end (#230): a camera with keyframes 20 s apart
// and one that stops sending any each give a person's Event with a
// thumbnail, from snapshots, behind the camera's login; one with neither says
// why. The episodes last 25 s, longer than the 15 s without an answer after
// which a phone set to "persons only" hears "not checked", and the first two
// keep their mark once their source is known.
func TestAPersonIsFoundInSnapshots(t *testing.T) {
	if os.Getenv(detectDirEnv) == "" {
		t.Skip(detectDirEnv + " is not set: no built sidecar (task detect:build, then task detect:test)")
	}
	if os.Geteuid() == 0 {
		t.Skip("a hive that is root refuses the sidecar without its own user")
	}
	var out logBuffer
	log := slog.New(slog.NewTextHandler(io.MultiWriter(os.Stderr, &out), &slog.HandlerOptions{Level: slog.LevelInfo}))
	ports := testports.Get(t, 6)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newWholeHive(t, ctx, log, func(cfg *hiveconfig.Config) {
		cfg.MinFreeGB, cfg.EngineAPIPort, cfg.EngineWebRTCPort, cfg.EngineWebRTCUDPPort = 0, ports[0], ports[1], ports[1]
	})
	parts := h.parts
	if parts.ingest == nil {
		t.Fatal("this run needs mediamtx")
	}
	h.license("persons")

	const period, login, password = 75 * time.Second, "viewer", "not-in-any-log"
	one := camsim.Camera{Codec: camsim.H264, FPS: 15, Motion: period, Object: figure(t)}
	long, nokey, neither := one, one, one
	long.Name, long.KeyframeEvery, long.Snapshot = "long", 20*time.Second, true
	nokey.Name, nokey.IntraRefresh, nokey.Snapshot = "nokey", true, true
	neither.Name, neither.KeyframeEvery = "neither", 20*time.Second
	sim, err := camsim.New(camsim.Config{
		Host: "127.0.0.1", RTSPPort: ports[3], APIPort: ports[4], ONVIFPort: ports[5], WorkDir: t.TempDir(),
		Username: login, Password: password, Cameras: []camsim.Camera{long, nokey, neither},
	}, camsim.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatalf("this run needs the tools: %v", err)
	}
	defer sim.Stop()
	if err := sim.Start(ctx); err != nil {
		t.Fatal(err)
	}
	cams := map[string]camera.ID{}
	for _, c := range sim.Config().Cameras {
		streams := map[camera.Stream]camera.StreamSpec{}
		for _, s := range []camera.Stream{camera.Main, camera.Sub} {
			streams[s] = camera.StreamSpec{URL: fmt.Sprintf("rtsp://127.0.0.1:%d/%s/%s", ports[3], c.Name, s), ProfileToken: "prof_" + c.Name + "_" + string(s)}
		}
		cam, err := camera.New(camera.Spec{
			Name: c.Name, Source: camera.Source{Kind: camera.SourceONVIF, Address: fmt.Sprintf("http://127.0.0.1:%d/onvif/device_service", ports[5])},
			Credentials: camera.Credentials{Username: login, Password: password}, Streams: streams,
		}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := parts.store.Cameras().Put(ctx, cam); err != nil {
			t.Fatal(err)
		}
		cams[c.Name] = cam.ID
	}
	p := &program{log: log, done: make(chan struct{})}
	go p.serve(ctx, hiveapp.New(hiveapp.Config{ListenAddr: fmt.Sprintf("127.0.0.1:%d", ports[2]), Logger: log, Handler: parts.handler}), parts, log)
	defer func() { cancel(); <-p.done }()
	go parts.agent.Run(ctx, h.cloud, time.Second)

	h.until("the sources of the cameras with few keyframes", 35*time.Second, func() bool {
		return h.source(cams["long"]) == "snapshots keyframes_sparse" && h.source(cams["neither"]) == "none keyframes_sparse unsupported"
	})
	h.until("the source of the camera without any, a minute after its last", 110*time.Second, func() bool { return h.source(cams["nokey"]) == "snapshots keyframes_none" })
	known, before := time.Now(), len(h.marks())

	for _, name := range []string{"long", "nokey"} {
		var seen timelineEvent
		h.until("a person on "+name, 2*period, func() bool {
			all := h.events(cams[name], "object.person")
			if len(all) > 0 {
				seen = all[len(all)-1]
			}
			return seen.End != nil && (name == "long" || seen.At.After(known))
		})
		moved := h.events(cams[name], "motion")
		at := slices.IndexFunc(moved, func(e timelineEvent) bool { return e.ID == seen.Data.Episode })
		if at < 0 || moved[at].End == nil || moved[at].End.Sub(moved[at].At) < 20*time.Second {
			t.Fatalf("%s: want a motion of 25 s: %+v", name, moved)
		}
		a := h.ask("GET", fmt.Sprintf("/v0/cameras/%s/events/%d/thumbnail", cams[name], seen.ID), nil)
		img, err := jpeg.Decode(bytes.NewReader(a.body))
		if a.status != 200 || err != nil || img.Bounds().Dy() < 2*img.Bounds().Dx() {
			t.Fatalf("%s: thumbnail: %d, %d bytes, %v", name, a.status, len(a.body), err)
		}
		t.Logf("%s: motion of %.1f s; person at %.2f from %+.2f s after its start; thumbnail %v", name,
			moved[at].End.Sub(moved[at].At).Seconds(), seen.Data.Confidence, seen.At.Sub(moved[at].At).Seconds(), img.Bounds().Size())
	}
	h.until("motion on the third camera", period, func() bool { return len(h.events(cams["neither"], "motion")) > 1 })
	time.Sleep(3 * time.Second) // what is told to the cloud has left by then
	if none := h.events(cams["neither"], "object.person"); len(none) != 0 {
		t.Errorf("a person on the camera without a source: %+v", none)
	}
	marks := h.marks()
	for i, m := range marks {
		cam, watched, _ := strings.Cut(m, " ")
		if i < before && cam == string(cams["nokey"]) {
			continue // its keyframes had just stopped: "not checked" is true of that motion
		}
		if want := fmt.Sprint(cam != string(cams["neither"])); watched != want {
			t.Errorf("motion told as watched %s, want %s: %s of %v", watched, want, cam, cams)
		}
	}
	t.Logf("starts of motion as the cloud heard them: %q; cameras %v", marks, cams)
	h.wantCloudTold(len(h.events(cams["long"], "object.person")) + len(h.events(cams["nokey"], "object.person")))
	if s := out.String(); strings.Contains(s, password) || strings.Contains(s, "/snapshot/") {
		t.Error("the camera's login or its snapshot's address is in the hive's log")
	}
}

// logBuffer keeps what the hive logs.
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *logBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// lockAndUnlock: the thumbnail is sealed once encryption is on, refused while
// the archive is locked, and the same picture afterwards.
func (h *wholeHive) lockAndUnlock(archiveDir string, cam camera.ID, event int64, picture string, want []byte) {
	h.t.Helper()
	pass := map[string]string{"passphrase": "correct horse battery"}
	if a := h.ask("POST", "/v0/archive/encryption", pass); a.status != 200 {
		h.t.Fatalf("encryption: %d %s", a.status, a.body)
	}
	h.until("every thumbnail sealed", 30*time.Second, func() bool {
		plain, sealed := 0, 0
		_ = filepath.WalkDir(archiveDir, func(_ string, d fs.DirEntry, _ error) error {
			switch {
			case strings.HasSuffix(d.Name(), ".jpg"):
				plain++
			case strings.HasSuffix(d.Name(), ".jpg.age"):
				sealed++
			}
			return nil
		})
		return plain == 0 && sealed > 0
	})
	h.ask("POST", "/v0/archive/encryption/lock", nil)
	if a := h.ask("GET", picture, nil); a.status != http.StatusLocked || !bytes.Contains(a.body, []byte("archive_locked")) {
		h.t.Fatalf("locked: %d %s", a.status, a.body)
	}
	if !slices.ContainsFunc(h.events(cam, "object.person"), func(e timelineEvent) bool { return e.ID == event }) {
		h.t.Fatal("the event is not listed while the archive is locked")
	}
	h.ask("POST", "/v0/archive/encryption/unlock", pass)
	if a := h.ask("GET", picture, nil); a.status != 200 || !bytes.Equal(a.body, want) {
		h.t.Fatalf("unlocked again: %d, %d bytes, want the same %d", a.status, len(a.body), len(want))
	}
}
