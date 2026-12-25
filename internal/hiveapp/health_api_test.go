package hiveapp_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/camhive/hive/internal/auth"
	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/health"
	"github.com/camhive/hive/internal/hiveapp"
	"github.com/camhive/hive/internal/pull"
	"github.com/camhive/hive/internal/store"
)

type fakeHealth struct {
	cams map[string]health.CameraHealth
}

func (f fakeHealth) Camera(id string) health.CameraHealth { return f.cams[id] }
func (f fakeHealth) All() []health.CameraHealth {
	out := make([]health.CameraHealth, 0, len(f.cams))
	for _, h := range f.cams {
		out = append(out, h)
	}
	return out
}

func newHealthAPI(t *testing.T, with ...func(*hiveapp.Deps)) (*apiFixture, camera.Camera, camera.Camera) {
	t.Helper()
	iss, _ := auth.NewIssuer("k1")
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	a, _ := camera.New(camera.Spec{Name: "A", Source: camera.Source{Kind: camera.SourceRTSP, Address: "rtsp://h/a"}}, time.Now())
	b, _ := camera.New(camera.Spec{Name: "B", Source: camera.Source{Kind: camera.SourceRTSP, Address: "rtsp://h/b"}}, time.Now())
	_ = st.Cameras().Put(context.Background(), a)
	_ = st.Cameras().Put(context.Background(), b)
	at := time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC)
	_, _ = st.Events().Append(context.Background(), store.Event{Camera: string(a.ID), Kind: "camera.offline", At: at, Data: json.RawMessage(`{"stream":"main"}`)})
	_, _ = st.Events().Append(context.Background(), store.Event{Camera: string(a.ID), Kind: "camera.online", At: at.Add(time.Minute)})
	_, _ = st.Events().Append(context.Background(), store.Event{Camera: string(b.ID), Kind: "camera.online", At: at})
	fh := fakeHealth{cams: map[string]health.CameraHealth{
		string(a.ID): {Camera: string(a.ID), Enabled: true, Online: true, Streams: map[string]health.StreamHealth{"main": {Stream: "main", Online: true, BitrateKbps: 1500, Tracks: []string{"H264"}, LoginInClear: true}}},
		string(b.ID): {Camera: string(b.ID), Enabled: true, Online: false, Streams: map[string]health.StreamHealth{"main": {Stream: "main", Online: false, LastError: "connection refused",
			NotConnected: &pull.Failure{Reason: pull.LoginRefused, At: at}}}},
	}}
	d := hiveapp.Deps{Store: st, Verifier: auth.NewVerifier("hv_1", auth.Keys{"k1": iss.PublicKey()}), Version: "test", Health: fh}
	for _, w := range with {
		w(&d)
	}
	h := hiveapp.NewAPI(d)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &apiFixture{srv: srv, iss: iss, st: st}, a, b
}

func TestHealthPerCameraAndOverviewRespectScope(t *testing.T) {
	f, a, b := newHealthAPI(t)
	viewer := f.token(t, auth.RoleViewer, string(a.ID))
	r := f.do(t, "GET", "/v0/cameras/"+string(a.ID)+"/health", viewer, nil)
	if r.Status != 200 || r.Body["online"] != true || r.Body["streams"].(map[string]any)["main"].(map[string]any)["bitrate_kbps"] != float64(1500) {
		t.Fatalf("health a: %d %v", r.Status, r.Body)
	}
	if r := f.do(t, "GET", "/v0/cameras/"+string(b.ID)+"/health", viewer, nil); r.Status != 404 {
		t.Fatalf("ungranted health: %d", r.Status)
	}
	r = f.do(t, "GET", "/v0/health/cameras", viewer, nil)
	if r.Status != 200 || len(r.List) != 1 || r.List[0]["camera"] != string(a.ID) {
		t.Fatalf("overview for viewer: %d %v", r.Status, r.List)
	}
	owner := f.token(t, auth.RoleOwner, "*")
	if r := f.do(t, "GET", "/v0/health/cameras", owner, nil); r.Status != 200 || len(r.List) != 2 {
		t.Fatalf("overview for owner: %d %v", r.Status, r.List)
	}
}

// The camera API says why an offline camera is not connected and when that
// was last tried, and nothing of the kind for one that is online (#194).
func TestHealthSaysWhyACameraIsNotConnected(t *testing.T) {
	f, a, b := newHealthAPI(t)
	owner := f.token(t, auth.RoleOwner, "*")
	main := func(id camera.ID) map[string]any {
		t.Helper()
		r := f.do(t, "GET", "/v0/cameras/"+string(id)+"/health", owner, nil)
		if r.Status != 200 {
			t.Fatalf("health: %d %v", r.Status, r.Body)
		}
		return r.Body["streams"].(map[string]any)["main"].(map[string]any)
	}
	want := map[string]any{"reason": "login_refused", "last_attempt": "2026-11-09T10:00:00Z"}
	if got := main(b.ID)["not_connected"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("offline camera: %v, want %v", got, want)
	}
	if got, there := main(a.ID)["not_connected"]; there {
		t.Fatalf("online camera: %v", got)
	}
}

// That a camera's login travels in clear is for the owner to know: to others
// on the network it would say where to listen (ADR-0017, decision 10).
func TestOnlyTheOwnerIsToldOfALoginInClear(t *testing.T) {
	f, a, _ := newHealthAPI(t)
	owner, viewer := f.token(t, auth.RoleOwner, "*"), f.token(t, auth.RoleViewer, string(a.ID))
	for _, tc := range []struct {
		who, token string
		want       any
	}{{"owner", owner, true}, {"viewer", viewer, nil}, {"owner again", owner, true}} {
		one := f.do(t, "GET", "/v0/cameras/"+string(a.ID)+"/health", tc.token, nil).Body
		all := f.do(t, "GET", "/v0/health/cameras", tc.token, nil).List
		for _, h := range append(all, one) {
			if h["camera"] != string(a.ID) {
				continue
			}
			main := h["streams"].(map[string]any)["main"].(map[string]any)
			if main["login_in_clear"] != tc.want || main["online"] != true {
				t.Errorf("%s: %v, want login_in_clear %v", tc.who, main, tc.want)
			}
		}
	}
}

func TestEventsRangeForTimeline(t *testing.T) {
	f, a, _ := newHealthAPI(t)
	viewer := f.token(t, auth.RoleViewer, string(a.ID))
	r := f.do(t, "GET", "/v0/cameras/"+string(a.ID)+"/events?from=2026-11-09T09:00:00Z&to=2026-11-09T11:00:00Z", viewer, nil)
	if r.Status != 200 || len(r.List) != 2 || r.List[0]["kind"] != "camera.offline" || r.List[1]["kind"] != "camera.online" {
		t.Fatalf("events: %d %v", r.Status, r.List)
	}
	if d, ok := r.List[0]["data"].(map[string]any); !ok || d["stream"] != "main" {
		t.Fatalf("event data must be an object: %v", r.List[0]["data"])
	}
	if r := f.do(t, "GET", "/v0/cameras/"+string(a.ID)+"/events?from=nope", viewer, nil); r.Status != 400 {
		t.Fatalf("bad range: %d", r.Status)
	}
}

// ADR-0020: motion has a start and an end; storage.low belongs to the whole
// hive and shows on every camera's timeline.
func TestEventsCarryTheirEndAndTheHivesOwn(t *testing.T) {
	f, a, _ := newHealthAPI(t)
	ctx := context.Background()
	at := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	_, _ = f.st.Events().Append(ctx, store.Event{Camera: string(a.ID), Kind: "motion", At: at, End: at.Add(12 * time.Second), Data: json.RawMessage(`{"source":"frames"}`)})
	_, _ = f.st.Events().Begin(ctx, store.Event{Kind: "storage.low", At: at.Add(time.Minute)}) // still going on
	viewer := f.token(t, auth.RoleViewer, string(a.ID))
	r := f.do(t, "GET", "/v0/cameras/"+string(a.ID)+"/events?from=2026-11-09T11:30:00Z&to=2026-11-09T13:00:00Z", viewer, nil)
	if r.Status != 200 || len(r.List) != 2 {
		t.Fatalf("events: %d %v", r.Status, r.List)
	}
	m, low := r.List[0], r.List[1]
	if m["kind"] != "motion" || m["end"] != "2026-11-09T12:00:12Z" || m["camera"] != string(a.ID) {
		t.Fatalf("motion: %v", m)
	}
	if low["kind"] != "storage.low" || low["camera"] != "" || low["end"] != nil {
		t.Fatalf("storage.low: %v", low)
	}
}

func TestHealthNotReadyWithoutMonitor(t *testing.T) {
	f := newAPI(t)
	owner := f.token(t, auth.RoleOwner, "*")
	if r := f.do(t, "GET", "/v0/health/cameras", owner, nil); r.Status != 503 {
		t.Fatalf("no monitor: %d", r.Status)
	}
}
