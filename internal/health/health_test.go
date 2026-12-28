package health_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/health"
	"github.com/camhive/hive/internal/pull"
	"github.com/camhive/hive/internal/pulse"
	"github.com/camhive/hive/internal/video"
)

// statusEngine answers Status from a table the test controls.
type statusEngine struct {
	video.Engine
	mu     sync.Mutex
	status map[string]video.Status
	err    map[string]error
}

func (e *statusEngine) set(cam, stream string, st video.Status, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.status[cam+"/"+stream] = st
	if err != nil {
		e.err[cam+"/"+stream] = err
	} else {
		delete(e.err, cam+"/"+stream)
	}
}

func (e *statusEngine) Status(_ context.Context, cam video.CameraID, s video.Stream) (video.Status, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	k := string(cam) + "/" + string(s)
	if err, ok := e.err[k]; ok {
		return video.Status{}, err
	}
	return e.status[k], nil
}

type memStore struct {
	mu   sync.Mutex
	cams []camera.Camera
}

func (m *memStore) List(context.Context) ([]camera.Camera, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]camera.Camera(nil), m.cams...), nil
}

func cam(t *testing.T, name string) camera.Camera {
	t.Helper()
	c, err := camera.New(camera.Spec{Name: name, Source: camera.Source{Kind: camera.SourceRTSP, Address: "rtsp://h/" + name},
		Streams: map[camera.Stream]camera.StreamSpec{camera.Main: {URL: "rtsp://h/" + name}, camera.Sub: {URL: "rtsp://h/" + name + "s"}}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type recorder struct {
	mu     sync.Mutex
	events []health.Event
}

func (r *recorder) on(e health.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *recorder) kinds() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.events))
	for i, e := range r.events {
		out[i] = e.Kind + ":" + e.Camera
	}
	return out
}

func TestPollDerivesOnlineOfflineWithHysteresisAndBitrate(t *testing.T) {
	eng := &statusEngine{status: map[string]video.Status{}, err: map[string]error{}}
	c := cam(t, "a")
	st := &memStore{cams: []camera.Camera{c}}
	rec := &recorder{}
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	m := health.New(st, eng, health.Options{OfflineAfter: 2, Now: func() time.Time { return now }, OnEvent: rec.on})
	ctx := context.Background()
	id := string(c.ID)

	// Unknown stream, first poll: not online yet, no event (startup is silent).
	eng.set(id, "main", video.Status{Ready: false}, nil)
	eng.set(id, "sub", video.Status{Ready: false}, nil)
	_ = m.Poll(ctx)
	if h := m.Camera(id); h.Online || len(rec.kinds()) != 0 {
		t.Fatalf("initial: %+v events=%v", h, rec.kinds())
	}

	// Frames flow: online at once, one event.
	eng.set(id, "main", video.Status{Ready: true, BytesReceived: 1_000_000, Tracks: []string{"H264"}}, nil)
	eng.set(id, "sub", video.Status{Ready: true, BytesReceived: 100_000}, nil)
	_ = m.Poll(ctx)
	h := m.Camera(id)
	if !h.Online || !h.Streams["main"].Online || h.Streams["main"].Tracks[0] != "H264" {
		t.Fatalf("online: %+v", h)
	}
	if got := rec.kinds(); len(got) != 1 || got[0] != "camera.online:"+id {
		t.Fatalf("events = %v", got)
	}

	// Ten seconds later, 1.25 MB more on main → 1000 kbit/s.
	now = now.Add(10 * time.Second)
	eng.set(id, "main", video.Status{Ready: true, BytesReceived: 2_250_000, Tracks: []string{"H264"}}, nil)
	_ = m.Poll(ctx)
	if kbps := m.Camera(id).Streams["main"].BitrateKbps; kbps != 1000 {
		t.Fatalf("bitrate = %d kbps, want 1000", kbps)
	}

	// One failed poll: still online (hysteresis). Second: offline, one event.
	now = now.Add(5 * time.Second)
	eng.set(id, "main", video.Status{}, errors.New("engine hiccup"))
	_ = m.Poll(ctx)
	if !m.Camera(id).Online {
		t.Fatal("one failure must not flip to offline")
	}
	now = now.Add(5 * time.Second)
	_ = m.Poll(ctx)
	h = m.Camera(id)
	if h.Online || !h.Streams["sub"].Online || h.Streams["main"].Online {
		t.Fatalf("after two failures: %+v", h)
	}
	if got := rec.kinds(); len(got) != 2 || got[1] != "camera.offline:"+id {
		t.Fatalf("events = %v", got)
	}
	if !h.Streams["main"].Since.Equal(now) {
		t.Fatalf("offline since = %v, want %v", h.Streams["main"].Since, now)
	}

	// Back: online again, third event. Polls are idempotent afterwards.
	now = now.Add(5 * time.Second)
	eng.set(id, "main", video.Status{Ready: true, BytesReceived: 3_000_000}, nil)
	_ = m.Poll(ctx)
	_ = m.Poll(ctx)
	if got := rec.kinds(); len(got) != 3 || got[2] != "camera.online:"+id {
		t.Fatalf("events = %v", got)
	}
}

func TestDisabledAndRemovedCamerasDropOutWithoutOfflineEvents(t *testing.T) {
	eng := &statusEngine{status: map[string]video.Status{}, err: map[string]error{}}
	a, b := cam(t, "a"), cam(t, "b")
	st := &memStore{cams: []camera.Camera{a, b}}
	rec := &recorder{}
	m := health.New(st, eng, health.Options{OfflineAfter: 2, OnEvent: rec.on})
	ctx := context.Background()
	for _, c := range []camera.Camera{a, b} {
		eng.set(string(c.ID), "main", video.Status{Ready: true}, nil)
		eng.set(string(c.ID), "sub", video.Status{Ready: true}, nil)
	}
	_ = m.Poll(ctx)
	if len(m.All()) != 2 {
		t.Fatalf("all = %+v", m.All())
	}
	e := false
	a2, _ := a.Update(camera.Patch{Enabled: &e}, time.Now())
	st.mu.Lock()
	st.cams = []camera.Camera{a2} // a disabled, b removed
	st.mu.Unlock()
	_ = m.Poll(ctx)
	all := m.All()
	if len(all) != 1 || all[0].Camera != string(a.ID) || all[0].Online || all[0].Enabled {
		t.Fatalf("after change = %+v", all)
	}
	if got := rec.kinds(); len(got) != 2 { // only the two camera.online events
		t.Fatalf("no offline events for disabled/removed cameras, got %v", got)
	}
	if h := m.Camera(string(b.ID)); h.Camera != "" {
		t.Fatalf("removed camera still reported: %+v", h)
	}
}

func TestRunPollsOnInterval(t *testing.T) {
	eng := &statusEngine{status: map[string]video.Status{}, err: map[string]error{}}
	c := cam(t, "a")
	st := &memStore{cams: []camera.Camera{c}}
	rec := &recorder{}
	m := health.New(st, eng, health.Options{Interval: 20 * time.Millisecond, OfflineAfter: 2, OnEvent: rec.on})
	eng.set(string(c.ID), "main", video.Status{Ready: true}, nil)
	eng.set(string(c.ID), "sub", video.Status{Ready: true}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(rec.kinds()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if len(rec.kinds()) == 0 {
		t.Fatal("Run never polled")
	}
}

// A camera disabled or removed while it is offline, or not seen online
// since the hive started, is retired (ADR-0021 amendment 2026-12-22): the
// cloud ends its camera.offline Outage from the camera id alone. An online
// one is not: it has no Outage to end.
func TestACameraDisabledOrRemovedWhileOfflineIsRetired(t *testing.T) {
	eng := &statusEngine{status: map[string]video.Status{}, err: map[string]error{}}
	a, b, c, d := cam(t, "a"), cam(t, "b"), cam(t, "c"), cam(t, "d")
	st := &memStore{cams: []camera.Camera{a, b, c, d}}
	var mu sync.Mutex
	var retired []health.Retired
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	m := health.New(st, eng, health.Options{OfflineAfter: 1, Now: func() time.Time { return now },
		OnRetired: func(r health.Retired) { mu.Lock(); retired = append(retired, r); mu.Unlock() }})
	ctx := context.Background()
	for _, x := range []camera.Camera{a, b, c} {
		eng.set(string(x.ID), "main", video.Status{Ready: true}, nil)
	}
	_ = m.Poll(ctx) // a, b, c online; d never seen online
	eng.set(string(a.ID), "main", video.Status{}, errors.New("down"))
	eng.set(string(b.ID), "main", video.Status{}, errors.New("down"))
	_ = m.Poll(ctx) // a and b offline
	off := false
	a2, _ := a.Update(camera.Patch{Enabled: &off}, now)
	c2, _ := c.Update(camera.Patch{Enabled: &off}, now)
	st.mu.Lock()
	st.cams = []camera.Camera{a2, c2} // a disabled offline, b removed offline, c disabled online, d removed never online
	st.mu.Unlock()
	_ = m.Poll(ctx)
	_ = m.Poll(ctx) // nothing twice

	mu.Lock()
	defer mu.Unlock()
	got := map[string]string{}
	for _, r := range retired {
		if !r.At.Equal(now) {
			t.Errorf("%s retired at %v", r.Camera, r.At)
		}
		got[r.Camera] = r.Reason
	}
	want := map[string]string{string(a.ID): "disabled", string(b.ID): "removed", string(d.ID): "removed"}
	if len(retired) != len(want) || len(got) != len(want) {
		t.Fatalf("retired %+v, want %v", retired, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("retired %+v, want %v", retired, want)
		}
	}
}

// A camera that was never online in this run still raises camera.offline
// (#184 review): re-enabled after it was disabled while offline (its
// Outage ended with camera.retired), added while down, or down when the
// hive starts with the last stored camera event an online one. A camera
// whose camera.offline the last run told (OfflineTold) is not told again
// at the start: the cloud's Outage is still open and still reminds.
func TestACameraNeverOnlineInThisRunRaisesOffline(t *testing.T) {
	eng := &statusEngine{status: map[string]video.Status{}, err: map[string]error{}}
	a, b, c := cam(t, "a"), cam(t, "b"), cam(t, "c")
	st := &memStore{cams: []camera.Camera{a, b}}
	rec := &recorder{}
	told := map[string]bool{string(b.ID): true} // the last run told b's offline
	clock := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	tick := func() time.Time { clock = clock.Add(time.Minute); return clock } // one poll a minute: past FirstConnectGrace
	m := health.New(st, eng, health.Options{OfflineAfter: 2, OnEvent: rec.on, OfflineTold: func(id string) bool { return told[id] }, Now: tick})
	ctx := context.Background()
	for _, x := range []camera.Camera{a, b, c} {
		eng.set(string(x.ID), "main", video.Status{}, errors.New("down"))
	}
	_ = m.Poll(ctx)
	_ = m.Poll(ctx) // a down since the start: told; b: told by the last run
	if got := rec.kinds(); !slices.Equal(got, []string{"camera.offline:" + string(a.ID)}) {
		t.Fatalf("at the start: %v", got)
	}
	_ = m.Poll(ctx) // nothing twice
	if got := rec.kinds(); len(got) != 1 {
		t.Fatalf("told twice: %v", got)
	}

	off, on := false, true
	a2, _ := a.Update(camera.Patch{Enabled: &off}, time.Now())
	st.mu.Lock()
	st.cams = []camera.Camera{a2, b}
	st.mu.Unlock()
	_ = m.Poll(ctx) // a disabled while offline: retired
	a3, _ := a2.Update(camera.Patch{Enabled: &on}, time.Now())
	st.mu.Lock()
	st.cams = []camera.Camera{a3, b, c} // a enabled again, c added, both still down
	st.mu.Unlock()
	_ = m.Poll(ctx)
	_ = m.Poll(ctx)
	got := rec.kinds()[1:]
	slices.Sort(got)
	want := []string{"camera.offline:" + string(a.ID), "camera.offline:" + string(c.ID)}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("after enabling and adding: %v, want %v", got, want)
	}

	eng.set(string(b.ID), "main", video.Status{Ready: true}, nil)
	_ = m.Poll(ctx) // b's recovery is told: it ends the cloud's Outage
	if got := rec.kinds(); got[len(got)-1] != "camera.online:"+string(b.ID) {
		t.Fatalf("b back: %v", got)
	}
}

// A stream not yet seen online in this run gets FirstConnectGrace before
// it is told offline (#184 review 2): at a start or an enable the engine
// is still connecting, and a slow camera (a Raspberry Pi with several)
// would leave a false offline on the timeline. A camera that was online
// and dropped is told after OfflineAfter polls, as before.
func TestASlowFirstConnectIsNoOutageButADropStillIs(t *testing.T) {
	eng := &statusEngine{status: map[string]video.Status{}, err: map[string]error{}}
	a, b := cam(t, "a"), cam(t, "b")
	st := &memStore{cams: []camera.Camera{a, b}}
	rec := &recorder{}
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	m := health.New(st, eng, health.Options{OfflineAfter: 2, OnEvent: rec.on, Now: func() time.Time { return now }})
	ctx := context.Background()
	eng.set(string(a.ID), "main", video.Status{}, errors.New("connecting"))
	eng.set(string(b.ID), "main", video.Status{Ready: true}, nil)
	for s := 0; s <= 10; s += 5 { // polls at 0, 5 and 10 s; a is ready from 8 s
		if s == 10 {
			eng.set(string(a.ID), "main", video.Status{Ready: true}, nil)
		}
		now = now.Add(5 * time.Second)
		_ = m.Poll(ctx)
	}
	want := []string{"camera.online:" + string(b.ID), "camera.online:" + string(a.ID)}
	if got := rec.kinds(); !slices.Equal(got, want) {
		t.Fatalf("slow first connect: %v, want %v", got, want)
	}

	eng.set(string(b.ID), "main", video.Status{}, errors.New("down"))
	for range 2 {
		now = now.Add(5 * time.Second)
		_ = m.Poll(ctx)
	}
	if got := rec.kinds(); len(got) != 3 || got[2] != "camera.offline:"+string(b.ID) {
		t.Fatalf("a drop waited for the grace: %v", got)
	}

	eng.set(string(a.ID), "main", video.Status{}, errors.New("down")) // never up again after a restart of the monitor
	m2 := health.New(st, eng, health.Options{OfflineAfter: 2, OnEvent: rec.on, Now: func() time.Time { return now }})
	for range 2 {
		now = now.Add(5 * time.Second)
		_ = m2.Poll(ctx)
	}
	if got := rec.kinds(); len(got) != 3 {
		t.Fatalf("told within the grace: %v", got)
	}
	now = now.Add(health.FirstConnectGrace)
	_ = m2.Poll(ctx)
	if got := rec.kinds(); len(got) != 5 || got[3] != "camera.offline:"+string(a.ID) || got[4] != "camera.offline:"+string(b.ID) {
		t.Fatalf("after the grace: %v", got)
	}
}

// An offline stream says why the camera is not connected and when that was
// last tried; the reason comes with the first failed attempt, follows each
// new one and is gone with the video (ADR-0015, decision 5).
func TestMonitorSaysWhyAStreamIsNotConnected(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	c := cam(t, "Gate")
	id := string(c.ID)
	eng := &statusEngine{status: map[string]video.Status{}, err: map[string]error{}}
	m := health.New(&memStore{cams: []camera.Camera{c}}, eng, health.Options{Now: func() time.Time { return now }})
	poll := func() *pull.Failure {
		t.Helper()
		now = now.Add(5 * time.Second)
		if err := m.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
		return m.Camera(id).Streams["main"].NotConnected
	}
	want := func(got *pull.Failure, reason pull.Reason, at time.Time) {
		t.Helper()
		if got == nil || got.Reason != reason || !got.At.Equal(at) {
			t.Fatalf("not connected: %+v, want %s at %v", got, reason, at)
		}
	}
	if got := poll(); got != nil {
		t.Fatalf("before the first attempt ended: %+v", got)
	}
	tried := now
	eng.set(id, "main", video.Status{Failure: &pull.Failure{Reason: pull.LoginRefused, At: tried}}, nil)
	want(poll(), pull.LoginRefused, tried)
	eng.set(id, "main", video.Status{Failure: &pull.Failure{Reason: pull.Unreachable, At: tried.Add(time.Minute)}}, nil)
	want(poll(), pull.Unreachable, tried.Add(time.Minute))

	eng.set(id, "main", video.Status{Ready: true}, nil)
	if got := poll(); got != nil {
		t.Fatalf("online: %+v", got)
	}
	// One bad poll is noise: the stream is online still, and says no reason.
	eng.set(id, "main", video.Status{Failure: &pull.Failure{Reason: pull.StreamMissing, At: now}}, nil)
	if got := poll(); got != nil {
		t.Fatalf("one bad poll: %+v", got)
	}
	if got := poll(); got == nil || got.Reason != pull.StreamMissing {
		t.Fatalf("offline: %+v", got)
	}
	// The hive's own engine does not answer: that is no word about the camera.
	eng.set(id, "main", video.Status{}, video.ErrNotReady)
	got := poll()
	want(got, pull.Engine, now)
	// The engine runs and does not know the stream yet: nothing was tried.
	eng.set(id, "main", video.Status{}, fmt.Errorf("camera: %w", video.ErrNotFound))
	if got := poll(); got != nil {
		t.Fatalf("not added yet: %+v", got)
	}
}

// Whether the login travels in clear is told of an online stream and of an
// offline one, as long as the engine says so (ADR-0017, decision 10).
func TestMonitorSaysThatALoginTravelsInClear(t *testing.T) {
	c := cam(t, "Gate")
	eng := &statusEngine{status: map[string]video.Status{}, err: map[string]error{}}
	m := health.New(&memStore{cams: []camera.Camera{c}}, eng, health.Options{})
	for _, step := range []struct {
		status video.Status
		err    error
		want   bool
	}{
		{video.Status{Ready: true, LoginInClear: true}, nil, true},
		{video.Status{LoginInClear: true}, nil, true},
		{video.Status{}, video.ErrNotReady, true}, // no word about the camera
		{video.Status{Ready: true}, nil, false},
	} {
		eng.set(string(c.ID), "main", step.status, step.err)
		if err := m.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := m.Camera(string(c.ID)).Streams["main"].LoginInClear; got != step.want {
			t.Fatalf("%+v, %v: in clear %v, want %v", step.status, step.err, got, step.want)
		}
	}
}

// The engine writes its messages itself: no login in them reaches the API.
func TestMonitorKeepsLoginsOutOfTheLastError(t *testing.T) {
	c := cam(t, "Gate")
	eng := &statusEngine{status: map[string]video.Status{}, err: map[string]error{}}
	eng.set(string(c.ID), "main", video.Status{}, errors.New(`video: status: {"error":"source rtsp://admin:hunter2@10.0.0.9:554/ch1 failed"}`))
	m := health.New(&memStore{cams: []camera.Camera{c}}, eng, health.Options{})
	if err := m.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(m.Camera(string(c.ID)))
	if err != nil {
		t.Fatal(err)
	}
	if s := string(raw); strings.Contains(s, "hunter2") || !strings.Contains(s, "10.0.0.9:554/ch1 failed") {
		t.Fatalf("health: %s", s)
	}
}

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

type silentEngine struct{ video.Engine }

func (silentEngine) Status(context.Context, video.CameraID, video.Stream) (video.Status, error) {
	time.Sleep(5 * time.Second)
	return video.Status{}, errors.New("no answer")
}

// #283: the poll says that it moves, also when an engine that hangs makes one
// round of it last for minutes; not when the store never answers.
func TestRunSaysThatItMoves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		st := &stuckStore{}
		for n := range 50 { // two streams each: 500 s for one round
			st.cams = append(st.cams, cam(t, "c"+strconv.Itoa(n)))
		}
		p := pulse.New()
		go health.New(st, silentEngine{}, health.Options{Step: p.Part("health").Step}).Run(ctx)
		for range 60 {
			time.Sleep(time.Minute)
			if s := p.State(); s.Stalled != "" {
				t.Fatalf("a silent engine: %+v", s)
			}
		}
		st.stuck.Store(true)
		time.Sleep(20 * time.Minute)
		if s := p.State(); s.Stalled != "health" {
			t.Fatalf("a store that hangs: %+v", s)
		}
	})
}

// A hive without cameras, or whose store answers with errors, moves.
func TestRunMovesWithoutCamerasAndOnErrors(t *testing.T) {
	for name, st := range map[string]health.CameraLister{"none": &memStore{}, "errors": brokenStore{}} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := pulse.New()
			go health.New(st, silentEngine{}, health.Options{Step: p.Part("health").Step}).Run(ctx)
			time.Sleep(time.Hour)
			if s := p.State(); s.Stalled != "" {
				t.Fatalf("%s: %+v", name, s)
			}
		})
	}
}

type brokenStore struct{}

func (brokenStore) List(context.Context) ([]camera.Camera, error) {
	return nil, errors.New("disk I/O error")
}

// hangingEngine takes a question and answers none until it is let go.
type hangingEngine struct {
	video.Engine
	asked chan struct{}
	letGo chan struct{}
}

func (e hangingEngine) Status(context.Context, video.CameraID, video.Stream) (video.Status, error) {
	e.asked <- struct{}{}
	<-e.letGo
	return video.Status{Ready: true}, nil
}

// #290: while the engine hangs the last poll answers. /healthz, `hive status`, the
// heartbeat and the recording watchdog all read it.
func TestTheLastPollAnswersWhileTheEngineHangs(t *testing.T) {
	c := cam(t, "a")
	e := hangingEngine{asked: make(chan struct{}), letGo: make(chan struct{})}
	m := health.New(&memStore{cams: []camera.Camera{c}}, e, health.Options{})
	polled := make(chan error)
	go func() { polled <- m.Poll(t.Context()) }()
	<-e.asked // the poll waits for the engine now
	read := make(chan []health.CameraHealth, 1)
	go func() { _ = m.Camera(string(c.ID)); read <- m.All() }()
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		t.Error("the state of the cameras waits for the engine")
	}
	close(e.letGo)
	<-e.asked // the second stream
	if err := <-polled; err != nil {
		t.Fatal(err)
	}
	if all := m.All(); len(all) != 1 || !all[0].Online || len(all[0].Streams) != 2 {
		t.Fatalf("after the poll: %+v", all)
	}
}

// The engine is not asked for a camera that is switched off.
func TestASwitchedOffCameraIsNotAskedFor(t *testing.T) {
	on, off := cam(t, "a"), cam(t, "b")
	disabled := false
	off, err := off.Update(camera.Patch{Enabled: &disabled}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	e := &countingEngine{}
	if err := health.New(&memStore{cams: []camera.Camera{on, off}}, e, health.Options{}).Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := []string{string(on.ID), string(on.ID)}; !slices.Equal(e.asked, want) {
		t.Fatalf("asked for %v, want %v", e.asked, want)
	}
}

type countingEngine struct {
	video.Engine
	asked []string
}

func (e *countingEngine) Status(_ context.Context, cam video.CameraID, _ video.Stream) (video.Status, error) {
	e.asked = append(e.asked, string(cam))
	return video.Status{}, nil
}
