//go:build linux

package detect

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/camhive/hive/internal/camsim"
	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/ingest"
	"github.com/camhive/hive/internal/motion"
	"github.com/camhive/hive/internal/pull"
	"github.com/camhive/hive/internal/store"
	"github.com/camhive/hive/internal/testports"
	"github.com/camhive/hive/internal/video"
)

// builtSidecar is the directory tools/build-detect.sh wrote. task
// detect:test sets it, and then a missing binary fails the test.
func builtSidecar(t *testing.T) (binary, model string) {
	t.Helper()
	dir := os.Getenv("CAMHIVE_DETECT_DIR")
	if dir == "" {
		t.Skip("CAMHIVE_DETECT_DIR is not set: no built sidecar (task detect:build, then task detect:test)")
	}
	return filepath.Join(dir, "camhive-detect"), filepath.Join(dir, "nanodet_plus_m_320.ncnn")
}

func skipOrFail(t *testing.T, err error) {
	t.Helper()
	if os.Getenv("CAMHIVE_DETECT_DIR") != "" || os.Getenv("CAMSIM_REQUIRE_TOOLS") != "" {
		t.Fatalf("this run needs the tools: %v", err)
	}
	t.Skipf("skipping: %v", err)
}

// person writes the figure of the detector's own test picture
// (detect/testdata/draw.py: nobody real) as a picture for camsim.
func person(t *testing.T) string {
	t.Helper()
	f, err := os.Open("../../detect/testdata/person.jpg")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	scene, err := jpeg.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	figure := image.NewRGBA(image.Rect(0, 0, 128, 324))
	draw.Draw(figure, figure.Bounds(), scene, image.Pt(236, 36), draw.Src)
	path := filepath.Join(t.TempDir(), "person.png")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if err := png.Encode(out, figure); err != nil {
		t.Fatal(err)
	}
	return path
}

// The protocol and the limits as the built sidecar sees them.
func TestBuiltSidecar(t *testing.T) {
	binary, model := builtSidecar(t)
	log := &logged{}
	s := starter{binary: binary, model: model, startIn: 30 * time.Second, deadline: 10 * time.Second, memory: MaxMemory, log: slog.New(slog.NewTextHandler(log, nil))}
	p := spawn(t, s)
	fds := fmt.Sprintf("/proc/%d/fd/", p.pid()) // while it loads its model: once confined it cannot be looked at
	open, err := os.ReadDir(fds)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range open {
		to, err := os.Readlink(fds + f.Name())
		own := strings.HasPrefix(to, "pipe:") || strings.HasPrefix(to, filepath.Dir(model)) || strings.Contains(to, ".so") // the loader's, for a moment
		if err == nil && !own {
			t.Errorf("descriptor %s is %s", f.Name(), to)
		}
	}
	if err := p.handshake(); err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	for file, c := range map[string]codec{"person.h264": codecH264, "person.h265": codecH265, "person.jpg": codecJPEG} {
		payload, err := os.ReadFile(filepath.Join("../../detect/testdata", file))
		if err != nil {
			t.Fatal(err)
		}
		a, err := p.judge(request{codec: c, payload: payload})
		if err != nil || a.best == nil || a.best.score < 0.8 {
			t.Fatalf("%s: %+v, %v", file, a, err)
		}
		want := Box{0.384, 0.118, 0.549, 0.946}
		if b := a.best.box; math.Abs(b.Left-want.Left) > 0.02 || math.Abs(b.Top-want.Top) > 0.02 || math.Abs(b.Right-want.Right) > 0.02 || math.Abs(b.Bottom-want.Bottom) > 0.02 {
			t.Errorf("%s: box %+v, want about %+v", file, b, want)
		}
		if !p.offers(c) {
			t.Errorf("%s is of a codec that it does not offer", file)
		}
		if a, err := p.judge(request{codec: c, payload: payload[:len(payload)/2]}); err != nil || a.refused == "" {
			t.Errorf("half of %s: %+v, %v", file, a, err)
		}
	}
	if used := residentMemory(p.pid()); used < 5<<20 || used > 150<<20 {
		t.Errorf("%d MiB resident", used>>20)
	}
}

// maxAddressSpace leaves room for the largest pictures of every codec, and a
// smaller limit is felt: the sidecar ends, the Hive does not.
func TestBuiltSidecarWithinItsAddressSpace(t *testing.T) {
	binary, model := builtSidecar(t)
	for _, c := range []struct {
		space uint64
		fits  bool
	}{{maxAddressSpace, true}, {48 << 20, false}} {
		log := &logged{}
		p := spawn(t, starter{binary: binary, model: model, startIn: 30 * time.Second, deadline: 10 * time.Second, memory: MaxMemory, addressSpace: c.space, log: slog.New(slog.NewTextHandler(log, nil))})
		if err := p.handshake(); err != nil {
			t.Fatalf("%d MiB: %v\n%s", c.space>>20, err, log)
		}
		answered := true
		for file, codec := range map[string]codec{"3840x2160.h264": codecH264, "3840x2160.h265": codecH265} {
			payload, err := os.ReadFile(filepath.Join("../../detect/testdata", file))
			if err != nil {
				t.Fatal(err)
			}
			a, err := p.judge(request{codec: codec, full: true, payload: payload})
			if err != nil || a.refused != "" {
				answered = false
				t.Logf("%d MiB, %s: %+v, %v", c.space>>20, file, a, err)
				if err != nil {
					break
				}
			}
		}
		if answered != c.fits {
			t.Errorf("%d MiB: answered %v, want %v", c.space>>20, answered, c.fits)
		}
	}
}

// ADR-0025 end to end at normal sensitivity: two simulated Cameras, one that
// a figure crosses and one that a light box crosses. The Hive pulls them,
// motion opens an episode on each from the sizes of the frames, and the built
// sidecar judges the keyframes. The figure is a decision at the sink within
// 5 s of the episode's start; the box is none.
//
// By the clock the time depends on how busy the machine is, because the
// sidecar is nice. So the 5 s are asserted for what does not: the waiting that
// ADR-0025 prescribes (the motion is confirmed, a new keyframe comes 2.5 s
// after the first kept one) and the sidecar's CPU time for the pictures it
// judged after that.
// That the client adds nothing to them is exact on the fake clock of
// TestAFlappingCameraIsJudgedOnceAndPaced. The clock's time is logged, and
// only has to be before the figure has left.
func TestAPersonOnCamsimBecomesADecision(t *testing.T) {
	binary, model := builtSidecar(t)
	ports := testports.Get(t, 5)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	const period = 24 * time.Second // still for 16 s, then a crossing of 8 s
	sim, err := camsim.New(camsim.Config{
		Host: "127.0.0.1", RTSPPort: ports[0], APIPort: ports[1], ONVIFPort: ports[2], WorkDir: t.TempDir(),
		Cameras: []camsim.Camera{
			{Name: "person", Codec: camsim.H264, FPS: 15, Motion: period, Object: person(t)},
			{Name: "box", Codec: camsim.H265, FPS: 15, Motion: period},
		},
	}, camsim.WithLogger(log))
	if errors.Is(err, camsim.ErrMissingTool) {
		skipOrFail(t, err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sim.Stop)
	if err := sim.Start(ctx); err != nil {
		t.Fatal(err)
	}
	started := time.Now()

	type found struct {
		Decision
		when time.Time
	}
	decisions := make(chan found, 32)
	d, err := New(Config{euid: func() int { return 1000 }, Binary: binary, Model: model, Logger: log, Sink: sinkFunc(func(x Decision) { decisions <- found{x, time.Now()} })})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := motion.Defaults()
	cfg.Hold = 3 * time.Second
	var eng *video.MediaMTX
	type episode struct {
		store.Event
		opened time.Time // when the detector was told
	}
	given := &handovers{}
	opened, ended := make(chan episode, 8), make(chan store.Event, 8)
	hub := motion.NewHub(st.Events(), motion.Options{Config: cfg, Logger: log, Observe: func(e store.Event) { // as the wiring will do
		if !e.End.IsZero() {
			d.End(e.Camera)
			ended <- e
			return
		}
		if ring, _, ok := eng.Keyframes(video.CameraID(e.Camera)); ok {
			opened <- episode{e, time.Now()}
			d.Begin(Episode{ID: e.ID, Camera: e.Camera, Start: e.At, Keyframes: given.of(e.Camera, ring)})
		}
	}})
	eng, err = video.NewMediaMTX(video.MediaMTXConfig{
		Host: "127.0.0.1", APIPort: ports[3], WebRTCPort: ports[4],
		ArchiveDir: t.TempDir(), SegmentDuration: time.Minute, WorkDir: t.TempDir(),
	}, video.WithLogger(log), video.WithFrames(hub.Frame))
	if errors.Is(err, video.ErrMissingTool) {
		skipOrFail(t, err)
	}
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, name := range []string{"person", "box"} {
		url := func(s string) string { return fmt.Sprintf("rtsp://127.0.0.1:%d/%s/%s", ports[0], name, s) }
		cam, _ := camera.New(camera.Spec{
			Name: name, Source: camera.Source{Kind: camera.SourceRTSP, Address: url("main")},
			Streams: map[camera.Stream]camera.StreamSpec{camera.Main: {URL: url("main")}, camera.Sub: {URL: url("sub")}},
		}, time.Now())
		if err := st.Cameras().Put(ctx, cam); err != nil {
			t.Fatal(err)
		}
		names[string(cam.ID)] = name
	}
	runCtx, stop := context.WithCancel(ctx)
	hubDone, ingestDone := make(chan struct{}), make(chan struct{})
	go func() { defer close(hubDone); hub.Run(runCtx) }()
	go func() {
		defer close(ingestDone)
		ingest.New(st.Cameras(), eng, ingest.Options{Interval: time.Hour, Logger: log}).Run(runCtx)
	}()
	defer func() { stop(); <-hubDone; <-ingestDone }()

	for range names { // both episodes, from their beginning to their end
		select {
		case <-ended:
		case <-time.After(70 * time.Second):
			t.Fatalf("not both cameras had a motion episode within 70 s: %d opened", len(opened))
		}
	}
	d.Close() // nothing more comes
	close(decisions)
	episodes := map[int64]episode{}
	for len(opened) > 0 {
		e := <-opened
		episodes[e.ID] = e
	}
	const appears = period * 2 / 3
	var first *found
	n := 0
	for x := range decisions {
		if names[x.Camera] != "person" {
			t.Errorf("a person at %.2f on the camera %s", x.Score, names[x.Camera])
			continue
		}
		if e := episodes[x.Episode]; e.Camera != x.Camera {
			t.Errorf("a decision for the episode %d of %q", x.Episode, names[e.Camera])
		}
		if n++; first == nil {
			first = &x
		}
		if x.Class != "person" || x.Score < 0.45 || x.Box.Bottom < 0.8 || len(x.Picture) == 0 || !strings.HasPrefix(string(x.Picture), "\xff\xd8") {
			t.Errorf("decision %+v", x.Decision)
		}
	}
	if first == nil {
		t.Fatal("no decision for the person")
	}
	e := episodes[first.Episode]
	confirmed, cpu := e.opened.Sub(e.At), d.budget.cost
	paced, pictures := given.until(first.Decision, e.opened)
	needs := confirmed + paced + time.Duration(pictures)*cpu
	total := first.when.Sub(started.Add(appears))
	t.Logf("%d decisions; the first at %.2f needs %.2f s from the episode's start: %.2f s to confirm it, %.2f s of pace, then %d pictures of %.3f s of CPU; by the clock %.2f s, and %.1f s after the figure began to enter",
		n, first.Score, needs.Seconds(), confirmed.Seconds(), paced.Seconds(), pictures, cpu.Seconds(), first.when.Sub(e.At).Seconds(), total.Seconds())
	if pictures == 0 || cpu <= 0 || needs > 5*time.Second {
		t.Errorf("the first decision needs %v from the episode's start, want at most 5 s", needs)
	}
	if total < 0 || total > period/3 {
		t.Errorf("the first decision came %v after the figure began to enter", total)
	}
}

// handovers notes when the ring gives the detector a keyframe.
type handovers struct {
	mu   sync.Mutex
	list []handover
}

type handover struct {
	camera   string
	at, when time.Time // of the keyframe, of the handover
}

// until goes over the keyframes the detector was given from the episode's
// opening to the one of x. It returns how long it was from the first kept one
// to the last new one, or from the opening when none was kept, and how many
// were judged after that: the kept ones when none is new, else the last new
// one. What the kept ones cost lies within the pace then.
func (h *handovers) until(x Decision, opened time.Time) (paced time.Duration, pictures int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	from := opened // the pace counts from here
	for _, g := range h.list {
		if g.camera != x.Camera || g.when.Before(opened) || g.at.After(x.At) {
			continue
		}
		switch {
		case g.at.After(opened): // a new one
			paced += g.when.Sub(from)
			from, pictures = g.when, 0
		case pictures == 0: // the first kept one
			from = g.when
		}
		pictures++
	}
	return paced, pictures
}

func (h *handovers) of(camera string, ring Keyframes) Keyframes {
	return serveFunc(func(ctx context.Context, start time.Time, c pull.Consumer) {
		ring.Serve(ctx, start, takeFunc(func(ctx context.Context, k pull.Keyframe) bool {
			h.mu.Lock()
			h.list = append(h.list, handover{camera, k.At, time.Now()})
			h.mu.Unlock()
			return c.Take(ctx, k)
		}))
	})
}

type serveFunc func(context.Context, time.Time, pull.Consumer)

func (f serveFunc) Serve(ctx context.Context, start time.Time, c pull.Consumer) { f(ctx, start, c) }

type takeFunc func(context.Context, pull.Keyframe) bool

func (f takeFunc) Take(ctx context.Context, k pull.Keyframe) bool { return f(ctx, k) }

type sinkFunc func(Decision)

func (f sinkFunc) Found(_ context.Context, d Decision) { f(d) }
