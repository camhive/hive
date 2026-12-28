package ingest_test

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/ingest"
	"github.com/camhive/hive/internal/pulse"
	"github.com/camhive/hive/internal/video"
)

// fakeEngine records sources and can simulate a crash.
type fakeEngine struct {
	mu       sync.Mutex
	started  int
	sources  map[string]video.Source
	exited   chan struct{}
	failNext bool
	noStart  error // of the next Start
	hangs    bool  // Start waits for the end of its context
	stopped  bool  // after the last Start
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{sources: map[string]video.Source{}, exited: make(chan struct{})}
}

func (f *fakeEngine) Start(ctx context.Context) error {
	if f.hangs {
		<-ctx.Done()
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.noStart; err != nil {
		f.noStart = nil
		return err
	}
	f.started++
	f.stopped = false
	f.sources = map[string]video.Source{} // a fresh process knows nothing
	f.exited = make(chan struct{})
	return nil
}
func (f *fakeEngine) Stop() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = true
	return nil
}
func (f *fakeEngine) isStopped() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopped
}
func (f *fakeEngine) AddSource(_ context.Context, s video.Source) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext {
		f.failNext = false
		return errors.New("boom")
	}
	f.sources[string(s.Camera)+"/"+string(s.Stream)] = s
	return nil
}
func (f *fakeEngine) RemoveSource(_ context.Context, c video.CameraID, s video.Stream) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.sources, string(c)+"/"+string(s))
	return nil
}
func (f *fakeEngine) Status(context.Context, video.CameraID, video.Stream) (video.Status, error) {
	return video.Status{Ready: true}, nil
}
func (f *fakeEngine) Segments(context.Context, video.CameraID, video.Stream) ([]video.Segment, error) {
	return nil, nil
}
func (f *fakeEngine) WHEPURL(video.CameraID, video.Stream) string { return "" }
func (f *fakeEngine) Exited() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exited
}
func (f *fakeEngine) crash() {
	f.mu.Lock()
	defer f.mu.Unlock()
	close(f.exited)
}
func (f *fakeEngine) keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.sources))
	for k := range f.sources {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
func (f *fakeEngine) source(key string) video.Source {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sources[key]
}
func (f *fakeEngine) startCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.started
}

// memStore is a camera list the test controls.
type memStore struct {
	mu   sync.Mutex
	cams []camera.Camera
}

func (m *memStore) List(context.Context) ([]camera.Camera, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]camera.Camera(nil), m.cams...), nil
}
func (m *memStore) set(cams ...camera.Camera) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cams = cams
}

func cam(t *testing.T, name string, enabled bool, withSub bool) camera.Camera {
	t.Helper()
	streams := map[camera.Stream]camera.StreamSpec{camera.Main: {URL: "rtsp://10.0.0.1/" + name + "/main"}}
	if withSub {
		streams[camera.Sub] = camera.StreamSpec{URL: "rtsp://10.0.0.1/" + name + "/sub"}
	}
	c, err := camera.New(camera.Spec{
		Name:        name,
		Source:      camera.Source{Kind: camera.SourceRTSP, Address: "rtsp://10.0.0.1/" + name + "/main"},
		Credentials: camera.Credentials{Username: "u", Password: "p@ss word"},
		Streams:     streams,
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !enabled {
		e := false
		c, _ = c.Update(camera.Patch{Enabled: &e}, time.Now())
	}
	return c
}

func TestReconcileAddsEnabledStreamsWithCredentialsAndRemovesDisabled(t *testing.T) {
	eng := newFakeEngine()
	st := &memStore{}
	a, b := cam(t, "a", true, true), cam(t, "b", false, true)
	st.set(a, b)
	ing := ingest.New(st, eng, ingest.Options{})

	ctx := context.Background()
	if err := ing.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	want := []string{string(a.ID) + "/main", string(a.ID) + "/sub"}
	if got := eng.keys(); !equal(got, want) {
		t.Fatalf("sources = %v, want %v", got, want)
	}
	src := eng.sources[string(a.ID)+"/main"]
	if src.URL != "rtsp://u:p%40ss%20word@10.0.0.1/a/main" {
		t.Fatalf("credentials must be injected into the engine URL, got %q", src.URL)
	}

	// Disable a, enable b: sources follow.
	e := false
	a2, _ := a.Update(camera.Patch{Enabled: &e}, time.Now())
	e = true
	b2, _ := b.Update(camera.Patch{Enabled: &e}, time.Now())
	st.set(a2, b2)
	if err := ing.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	want = []string{string(b.ID) + "/main", string(b.ID) + "/sub"}
	if got := eng.keys(); !equal(got, want) {
		t.Fatalf("after change sources = %v, want %v", got, want)
	}
}

func TestReconcileSkipsCamerasWithoutStreamsAndIsIdempotent(t *testing.T) {
	eng := newFakeEngine()
	st := &memStore{}
	c, _ := camera.New(camera.Spec{Name: "pending", Source: camera.Source{Kind: camera.SourceONVIF, Address: "http://10.0.0.2/onvif/device_service"}}, time.Now())
	st.set(c, cam(t, "x", true, false))
	ing := ingest.New(st, eng, ingest.Options{})
	for range 3 {
		if err := ing.Reconcile(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := eng.keys(); len(got) != 1 {
		t.Fatalf("sources = %v, want one (x/main)", got)
	}
}

// ADR-0015: the camera's audio setting reaches the engine, and switching it
// re-adds the source so the pull restarts with the new set of media.
func TestReconcileCarriesRecordAudioAndReaddsWhenItChanges(t *testing.T) {
	eng := newFakeEngine()
	st := &memStore{}
	c := cam(t, "a", true, false)
	st.set(c)
	ing := ingest.New(st, eng, ingest.Options{})
	if err := ing.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	key := string(c.ID) + "/main"
	if eng.source(key).Audio {
		t.Fatal("audio must be off by default")
	}
	on := true
	c, _ = c.Update(camera.Patch{RecordAudio: &on}, time.Now())
	st.set(c)
	if err := ing.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !eng.source(key).Audio {
		t.Fatal("switching record_audio on must re-add the source with audio")
	}
}

func TestReconcileReportsEngineErrorsButContinues(t *testing.T) {
	eng := newFakeEngine()
	eng.failNext = true
	st := &memStore{}
	st.set(cam(t, "a", true, false), cam(t, "b", true, false))
	ing := ingest.New(st, eng, ingest.Options{})
	err := ing.Reconcile(context.Background())
	if err == nil {
		t.Fatal("an AddSource failure must be reported")
	}
	if got := eng.keys(); len(got) != 1 {
		t.Fatalf("the other camera must still be added, got %v", got)
	}
	// Next pass heals the failed one.
	if err := ing.Reconcile(context.Background()); err != nil || len(eng.keys()) != 2 {
		t.Fatalf("heal: err=%v sources=%v", err, eng.keys())
	}
}

func TestRunRestartsEngineAfterCrashAndReaddsSources(t *testing.T) {
	eng := newFakeEngine()
	st := &memStore{}
	st.set(cam(t, "a", true, true))
	var starts atomic.Int32 // camera care hears of every start (#163)
	ing := ingest.New(st, eng, ingest.Options{Interval: time.Hour, RestartBackoff: 10 * time.Millisecond, OnStart: func(time.Time) { starts.Add(1) }})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { ing.Run(ctx); close(done) }()

	waitUntil(t, func() bool { return len(eng.keys()) == 2 }, "initial sources")
	if eng.startCount() != 1 {
		t.Fatalf("engine started %d times before crash", eng.startCount())
	}
	eng.crash()
	waitUntil(t, func() bool { return eng.startCount() == 2 && len(eng.keys()) == 2 }, "restart and re-add")
	if starts.Load() != 2 {
		t.Fatalf("OnStart heard %d starts", starts.Load())
	}

	cancel()
	<-done
}

// #233: an engine that does not start, its ports taken say, is started again
// until it does, and Down says why there is none meanwhile.
func TestRunStartsAnEngineThatDidNotStartAgain(t *testing.T) {
	eng := newFakeEngine()
	eng.noStart = errors.New("port 9997/tcp is not free")
	st := &memStore{}
	st.set(cam(t, "a", true, false))
	ing := ingest.New(st, eng, ingest.Options{Interval: time.Hour, RestartBackoff: 200 * time.Millisecond})
	if err := ing.Down(); err != nil {
		t.Errorf("before Run: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { ing.Run(ctx); close(done) }()
	waitUntil(t, func() bool { return ing.Down() != nil && strings.Contains(ing.Down().Error(), "9997") }, "the reason")
	waitUntil(t, func() bool { return len(eng.keys()) == 1 }, "the second start")
	if err := ing.Down(); err != nil {
		t.Errorf("with an engine: %v", err)
	}
	eng.crash()
	waitUntil(t, func() bool { return ing.Down() != nil }, "the reason after a crash")
	waitUntil(t, func() bool { return eng.startCount() == 2 && ing.Down() == nil }, "the third start")

	cancel()
	<-done
	if !eng.isStopped() {
		t.Error("Run returned without stopping the engine")
	}
}

// An engine whose API never opens is no engine either.
func TestAnEngineThatNeverGetsReadyIsDown(t *testing.T) {
	eng := newFakeEngine()
	eng.hangs = true
	ing := ingest.New(&memStore{}, eng, ingest.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { ing.Run(ctx); close(done) }()
	waitUntil(t, func() bool { return ing.Down() != nil }, "the reason")
	cancel()
	<-done
}

func TestNotifyTriggersImmediateReconcile(t *testing.T) {
	eng := newFakeEngine()
	st := &memStore{}
	ing := ingest.New(st, eng, ingest.Options{Interval: time.Hour})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ing.Run(ctx)
	waitUntil(t, func() bool { return eng.startCount() == 1 }, "engine start")

	st.set(cam(t, "late", true, false))
	ing.Notify()
	waitUntil(t, func() bool { return len(eng.keys()) == 1 }, "source added after Notify")
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func waitUntil(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// ADR-0020: motion is read from one stream per camera, the sub stream when
// the camera has one (smaller frames, same signal), else the main stream.
func TestReconcileAnalysesTheSubStreamOrElseTheMain(t *testing.T) {
	eng := newFakeEngine()
	st := &memStore{}
	both, mainOnly := cam(t, "a", true, true), cam(t, "b", true, false)
	st.set(both, mainOnly)
	if err := ingest.New(st, eng, ingest.Options{}).Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]bool{
		string(both.ID) + "/sub": true, string(both.ID) + "/main": false,
		string(mainOnly.ID) + "/main": true,
	} {
		if got := eng.source(key).Analyse; got != want {
			t.Fatalf("%s analysed = %v, want %v", key, got, want)
		}
	}
}

// stuckStore answers until it is stuck, and then not at all, like a database
// whose one connection never comes back.
type stuckStore struct {
	memStore
	stuck atomic.Bool
}

func (s *stuckStore) List(ctx context.Context) ([]camera.Camera, error) {
	if s.stuck.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.memStore.List(ctx)
}

// slowEngine takes its time for every source, like an engine that does not answer.
type slowEngine struct{ *fakeEngine }

func (e slowEngine) AddSource(ctx context.Context, src video.Source) error {
	time.Sleep(10 * time.Second)
	return e.fakeEngine.AddSource(ctx, src)
}

func (e slowEngine) RemoveSource(ctx context.Context, cam video.CameraID, stream video.Stream) error {
	time.Sleep(10 * time.Second)
	return e.fakeEngine.RemoveSource(ctx, cam, stream)
}

// #283: the loop says that it moves while there is nothing to do and while an
// engine that hangs makes every source take long; not when the store never
// answers.
func TestRunSaysThatItMoves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		st := &stuckStore{}
		p := pulse.New()
		i := ingest.New(st, slowEngine{newFakeEngine()}, ingest.Options{Step: p.Part("ingest").Step})
		go i.Run(ctx)
		time.Sleep(time.Hour)
		if s := p.State(); s.Stalled != "" {
			t.Fatalf("idle: %+v", s)
		}
		cams := make([]camera.Camera, 0, 40)
		for n := range 40 { // 400 s for one round
			cams = append(cams, cam(t, "c"+strconv.Itoa(n), true, false))
		}
		for what, have := range [][]camera.Camera{cams, nil} { // added, then removed
			st.set(have...)
			for range 60 {
				time.Sleep(time.Minute)
				if s := p.State(); s.Stalled != "" {
					t.Fatalf("a slow engine (%d): %+v", what, s)
				}
			}
		}
		st.stuck.Store(true)
		time.Sleep(20 * time.Minute)
		if s := p.State(); s.Stalled != "ingest" {
			t.Fatalf("a store that hangs: %+v", s)
		}
	})
}

// An engine that cannot start (a port that is taken) is no hang.
func TestRunMovesWhileNoEngineStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := pulse.New()
		go ingest.New(&memStore{}, neverStarts{newFakeEngine()}, ingest.Options{Step: p.Part("ingest").Step}).Run(ctx)
		time.Sleep(time.Hour)
		if s := p.State(); s.Stalled != "" {
			t.Fatalf("%+v", s)
		}
	})
}

type neverStarts struct{ *fakeEngine }

func (neverStarts) Start(context.Context) error { return errors.New("port 9997/tcp is not free") }
