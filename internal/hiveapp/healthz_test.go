package hiveapp_test

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/camhive/hive/internal/auth"
	"github.com/camhive/hive/internal/health"
	"github.com/camhive/hive/internal/hiveapp"
	"github.com/camhive/hive/internal/ingest"
	"github.com/camhive/hive/internal/pull"
	"github.com/camhive/hive/internal/pulse"
	"github.com/camhive/hive/internal/store"
	"github.com/camhive/hive/internal/update"
)

// ADR-0018: the updater on the same machine reads the version and how many
// cameras record from /healthz to decide whether an update is healthy.
func TestHealthzTellsTheLocalUpdaterHowManyCamerasRecord(t *testing.T) {
	fh := fakeHealth{cams: map[string]health.CameraHealth{
		"cam_a": {Camera: "cam_a", Enabled: true, Online: true},
		"cam_b": {Camera: "cam_b", Enabled: true, Online: false},
		"cam_c": {Camera: "cam_c", Enabled: false, Online: true},
	}}
	f := newAPIWith(t, func(d *hiveapp.Deps) { d.Health = fh; d.Version = "0.1.5" })
	res, err := http.Get(f.srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body map[string]any
	_ = json.NewDecoder(res.Body).Decode(&body)
	if body["status"] != "ok" || body["version"] != "0.1.5" || body["recording"] != 1.0 {
		t.Fatalf("healthz = %v", body)
	}
}

// Both ends of the updater's health check (ADR-0018, amendment 2026-12-26): it
// reads from the hive's own answer which cameras record, which the hive refuses
// by rule and why the others are offline. The updaters up to v0.1.13 read the
// count and nothing else; it does not count a refused camera.
func TestHealthzTellsTheUpdaterWhichCamerasTheHiveRefuses(t *testing.T) {
	off := func(id string, main *pull.Failure) health.CameraHealth {
		return health.CameraHealth{Camera: id, Enabled: true, Streams: map[string]health.StreamHealth{
			"main": {Stream: "main", NotConnected: main}, "sub": {Stream: "sub", NotConnected: &pull.Failure{Reason: pull.NoVideo}}}}
	}
	fh := fakeHealth{cams: map[string]health.CameraHealth{
		"cam_a": {Camera: "cam_a", Enabled: true, Online: true, Streams: map[string]health.StreamHealth{"main": {Stream: "main", Online: true}}},
		"cam_b": off("cam_b", &pull.Failure{Reason: pull.Redirect}),
		"cam_c": off("cam_c", &pull.Failure{Reason: pull.LoginDowngrade}),
		"cam_d": off("cam_d", &pull.Failure{Reason: pull.Unreachable}),
		"cam_e": off("cam_e", nil), // not tried yet
		"cam_f": {Camera: "cam_f", Enabled: false},
	}}
	f := newAPIWith(t, func(d *hiveapp.Deps) { d.Health = fh; d.Version = "0.1.14 (abc1234, 2026-12-26)" })
	got, err := update.HTTPHealth(f.srv.URL, nil)(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(got.Cameras, func(a, b update.Camera) int { return cmp.Compare(a.ID, b.ID) })
	want := []update.Camera{
		{ID: "cam_a", State: update.CameraRecording},
		{ID: "cam_b", State: update.CameraRefused, Reason: "redirect", Rule: "redirect"},
		{ID: "cam_c", State: update.CameraRefused, Reason: "login_downgrade", Rule: "login_downgrade"},
		{ID: "cam_d", State: update.CameraOffline, Reason: "unreachable"},
		{ID: "cam_e", State: update.CameraOffline},
	}
	if !slices.Equal(got.Cameras, want) || got.Recording != 1 {
		t.Fatalf("recording %d, cameras %+v", got.Recording, got.Cameras)
	}
}

// The rules that a hive announces are those its reasons can carry: one that is
// missing would excuse a camera that the next version refuses by mistake, one
// that is no camera's rule says nothing (ADR-0018, amendment 2026-12-26).
func TestHealthzAnnouncesTheRulesOfItsReasons(t *testing.T) {
	cams := map[string]health.CameraHealth{}
	for _, r := range pull.Reasons() {
		id := "cam_" + string(r)
		cams[id] = health.CameraHealth{Camera: id, Enabled: true, Streams: map[string]health.StreamHealth{"main": {Stream: "main", NotConnected: &pull.Failure{Reason: r}}}}
	}
	f := newAPIWith(t, func(d *hiveapp.Deps) { d.Health = fakeHealth{cams: cams}; d.Version = "0.1.14" })
	got, err := update.HTTPHealth(f.srv.URL, nil)(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var carried []string
	for _, c := range got.Cameras {
		if (c.State == update.CameraRefused) != (c.Rule != "") {
			t.Errorf("%+v", c)
		}
		if c.Rule != "" {
			carried = append(carried, c.Rule)
		}
	}
	slices.Sort(carried)
	if len(carried) == 0 || !slices.Equal(got.Rules, carried) {
		t.Fatalf("announced %q, the cameras carry %q", got.Rules, carried)
	}
}

// A hive without cameras says so; one without a video engine cannot tell.
func TestHealthzTellsNoCamerasFromNotKnowing(t *testing.T) {
	none := newAPIWith(t, func(d *hiveapp.Deps) { d.Health = fakeHealth{}; d.Version = "0.1.14" })
	if h, err := update.HTTPHealth(none.srv.URL, nil)(context.Background()); err != nil || h.Cameras == nil || len(h.Cameras) != 0 {
		t.Fatalf("no cameras: %#v, %v", h.Cameras, err)
	}
	blind := newAPIWith(t, func(d *hiveapp.Deps) { d.Health = nil; d.Version = "0.1.14" })
	if h, err := update.HTTPHealth(blind.srv.URL, nil)(context.Background()); err != nil || h.Cameras != nil {
		t.Fatalf("no engine: %#v, %v", h.Cameras, err)
	}
}

// No updater reads more than 64 KiB of the answer, and one that is cut off is no
// answer at all: every update would be taken back. The longest list, beside a
// rollback that names as many cameras, stays within that; with one camera more
// the count alone goes out, which every updater can judge by.
func TestHealthzIsNeverTooLongForAnUpdater(t *testing.T) {
	cams := map[string]health.CameraHealth{}
	var missing []update.MissingCamera
	add := func() {
		id := fmt.Sprintf("cam_%012x", len(cams))
		main := health.StreamHealth{Stream: "main", NotConnected: &pull.Failure{Reason: pull.LoginDowngrade}} // the longest entry
		cams[id] = health.CameraHealth{Camera: id, Enabled: true, Streams: map[string]health.StreamHealth{"main": main}}
		missing = append(missing, update.MissingCamera{Camera: id, Reason: string(pull.LoginDowngrade), SameRule: true})
	}
	for range update.MaxCameras {
		add()
	}
	cams["cam_off"] = health.CameraHealth{Camera: "cam_off"} // not enabled: not listed, not counted
	f := newAPIWith(t, func(d *hiveapp.Deps) { d.Health = fakeHealth{cams: cams}; d.Version = "0.1.14 (abc1234, 2026-12-26)" })
	details, _ := json.Marshal(map[string]any{"from": "0.1.14", "to": "0.1.15", "cameras": missing})
	if err := f.st.Actions().Append(context.Background(), store.Action{Actor: "updater", Action: "update.rolled_back", Target: "hive", Details: details}); err != nil {
		t.Fatal(err)
	}
	ask := func() update.Health {
		t.Helper()
		h, err := update.HTTPHealth(f.srv.URL, nil)(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	if got := len(ask().Cameras); got != update.MaxCameras {
		t.Fatalf("%d cameras listed", got)
	}
	add()
	cams["cam_on"] = health.CameraHealth{Camera: "cam_on", Enabled: true, Online: true}
	if got := ask(); got.Cameras != nil || got.Rules != nil || got.Recording != 1 { // the rules come only beside the list
		t.Fatalf("%d cameras listed, rules %v, %d recording", len(got.Cameras), got.Rules, got.Recording)
	}
}

// #283: hive-updater asks /livez whether the hive's parts still move. The
// answer says what stands still and which long tasks run; only programs on this
// machine get one.
func TestLivezTellsTheLocalUpdaterWhatStandsStill(t *testing.T) {
	var now pulse.State
	f := newAPIWith(t, func(d *hiveapp.Deps) { d.Pulse = func() pulse.State { return now } })
	ask := update.HTTPPulse(f.srv.URL, nil)
	for want, is := range map[*update.Pulse]pulse.State{
		{}:                                 {},
		{Busy: []string{"export", "seal"}}: {Busy: []string{"export", "seal"}},
		{Stalled: "health", Seconds: 301}:  {Stalled: "health", For: 301900 * time.Millisecond},
	} {
		now = is
		if got, err := ask(context.Background()); err != nil || !reflect.DeepEqual(got, *want) {
			t.Fatalf("%+v: %+v, %v", is, got, err)
		}
	}
	page, _ := http.NewRequest(http.MethodGet, f.srv.URL+"/livez", nil)
	page.Header.Set("Origin", "https://evil.example")
	relayed, _ := http.NewRequest(http.MethodGet, f.via(t, hiveapp.RelayedConn).srv.URL+"/livez", nil)
	for name, req := range map[string]*http.Request{"a web page": page, "the relay": relayed} {
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		_ = json.NewDecoder(res.Body).Decode(&body)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusNotFound || body["code"] != "not_found" || body["stalled"] != nil {
			t.Errorf("%s: %d %v", name, res.StatusCode, body)
		}
	}
}

// A page whose own name points to this machine (DNS rebinding) asks from its own
// origin, so no Origin header tells; its name in Host does. Programs ask by the
// address, or as localhost.
func TestLocalAnswersAreForWhoeverAsksThisMachineByItsAddress(t *testing.T) {
	f := newAPIWith(t, func(d *hiveapp.Deps) { d.Health, d.Pulse = fakeHealth{}, pulse.New().State })
	for host, local := range map[string]bool{
		"127.0.0.1:16016": true, "127.0.0.1": true, "[::1]:16016": true, "[::1]": true, "localhost:16016": true, "LocalHost": true,
		"evil.example:16016": false, "evil.example": false, "localhost.evil.example": false, "192.168.1.20:16016": false, "127.0.0.1.evil.example": false,
	} {
		for path, tells := range map[string]func(int, map[string]any) bool{
			"/livez":   func(code int, _ map[string]any) bool { return code == http.StatusOK },
			"/healthz": func(_ int, body map[string]any) bool { _, ok := body["recording"]; return ok },
		} {
			req, _ := http.NewRequest(http.MethodGet, f.srv.URL+path, nil)
			req.Host = host
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			var body map[string]any
			_ = json.NewDecoder(res.Body).Decode(&body)
			_ = res.Body.Close()
			if tells(res.StatusCode, body) != local {
				t.Errorf("%s as %s: %d %v", path, host, res.StatusCode, body)
			}
		}
	}
}

// The answer waits for nothing that may hang: not for the camera poll, whose
// lock /healthz needs, nor for the database.
func TestLivezAnswersWhileHealthzHangs(t *testing.T) {
	hangs := make(chan struct{})
	f := newAPIWith(t, func(d *hiveapp.Deps) {
		d.Health, d.Pulse = hangingHealth{hangs: hangs}, pulse.New().State
	})
	t.Cleanup(func() { close(hangs) }) // before the server closes
	client := &http.Client{Timeout: 200 * time.Millisecond}
	if _, err := update.HTTPHealth(f.srv.URL, client)(context.Background()); err == nil {
		t.Fatal("/healthz answered")
	}
	if _, err := update.HTTPPulse(f.srv.URL, nil)(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// #290: a hive that restarts its video engine again and again says so wherever it says how
// it is: to the owner's app, to `hive status`, and beside the answer that it moves, which
// hive-updater reads and does not take for a hive that stands still.
func TestTheHiveSaysThatItsEngineHangs(t *testing.T) {
	var hangs ingest.Hangs
	f := newAPIWith(t, func(d *hiveapp.Deps) {
		d.Health, d.Pulse, d.EngineHangs = fakeHealth{}, pulse.New().State, func() ingest.Hangs { return hangs }
	})
	now := time.Now().Truncate(time.Second)
	last := map[string]any{"at": now.Add(-10 * time.Minute).UTC().Format(time.RFC3339), "why": "takes_no_camera", "silent_s": 62.0}
	first := map[string]any{"at": now.Add(-2 * time.Hour).UTC().Format(time.RFC3339), "why": "no_answer", "silent_s": 60.0}
	old := ingest.Hung{At: now.Add(-2 * time.Hour), Why: ingest.NoAnswer, Silent: time.Minute}
	young := ingest.Hung{At: now.Add(-10 * time.Minute), Why: ingest.NoCamera, Silent: 62500 * time.Millisecond}
	for _, c := range []struct {
		name string
		is   ingest.Hangs
		want any
	}{
		{"never", ingest.Hangs{}, nil},
		{"long ago", ingest.Hangs{Restarts: []ingest.Hung{old}}, map[string]any{"restarts": 0.0, "last_restart": first}},
		{"once, and once long ago", ingest.Hangs{Restarts: []ingest.Hung{old, young}}, map[string]any{"restarts": 1.0, "last_restart": last}},
		{"left alone", ingest.Hangs{Restarts: []ingest.Hung{young, young, young}, Silent: now.Add(-5 * time.Minute), Why: ingest.NoCamera},
			map[string]any{"restarts": 3.0, "last_restart": last, "silent_s": 300.0, "why": "takes_no_camera"}},
	} {
		hangs = c.is
		for _, path := range []string{"/healthz", "/livez", "/v0/hive"} {
			got := f.do(t, "GET", path, f.token(t, auth.RoleViewer, "*"), nil).Body["engine"]
			if e, ok := got.(map[string]any); ok && e["silent_s"] == 301.0 { // a second passed
				e["silent_s"] = 300.0
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("%s, %s: %v, want %v", c.name, path, got, c.want)
			}
		}
		if p, err := update.HTTPPulse(f.srv.URL, nil)(context.Background()); err != nil || !reflect.DeepEqual(p, update.Pulse{}) {
			t.Errorf("%s: hive-updater reads %+v, %v", c.name, p, err)
		}
	}
	page, _ := http.NewRequest(http.MethodGet, f.srv.URL+"/healthz", nil)
	page.Header.Set("Origin", "https://evil.example")
	res, err := http.DefaultClient.Do(page)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body map[string]any
	if _ = json.NewDecoder(res.Body).Decode(&body); body["status"] != "ok" || body["engine"] != nil {
		t.Errorf("a web page reads %v", body)
	}
}

type hangingHealth struct {
	fakeHealth
	hangs chan struct{}
}

func (h hangingHealth) All() []health.CameraHealth { <-h.hangs; return nil }
