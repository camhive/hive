package hiveapp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/camhive/hive/internal/auth"
	"github.com/camhive/hive/internal/health"
	"github.com/camhive/hive/internal/hiveapp"
	"github.com/camhive/hive/internal/store"
	"github.com/camhive/hive/internal/update"
)

// #109: hive-updater runs its own copy of the hive, so `hive status` asks
// the running hive, over the loopback /healthz the updater already uses,
// which version runs and what the updater did; the answer goes only to
// this machine.
func TestHealthzTellsThisMachineWhatTheUpdaterDid(t *testing.T) {
	f := newAPIWith(t, func(d *hiveapp.Deps) { d.Version = "0.1.6 (a73f337, 2026-11-15)" })
	ctx := context.Background()
	at := time.Date(2026, 11, 16, 3, 12, 0, 0, time.UTC)
	for _, a := range []store.Action{
		{At: at.Add(-time.Hour), Actor: "updater", Action: "update.available", Target: "hive", Details: json.RawMessage(`{"offered":"0.1.6"}`)},
		{At: at, Actor: "updater", Action: "update.applied", Target: "hive", Details: json.RawMessage(`{"from":"0.1.5","to":"0.1.6"}`)},
		{At: at.Add(time.Hour), Actor: "updater", Action: "update.available", Target: "hive", Details: json.RawMessage(`{"offered":"0.1.7"}`)},
	} {
		if err := f.st.Actions().Append(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	got := healthz(t, f.srv.URL)
	if got.Version != "0.1.6 (a73f337, 2026-11-15)" || got.Updates == nil {
		t.Fatalf("healthz = %+v", got)
	}
	u := got.Updates
	if u.Available != "0.1.7" || u.Last == nil || u.Last.Action != "update.applied" || u.Last.From != "0.1.5" || u.Last.To != "0.1.6" || !u.Last.At.Equal(at) {
		t.Fatalf("updates = %+v last %+v", u, u.Last)
	}

	relayed := f.via(t, hiveapp.RelayedConn)
	if got := healthz(t, relayed.srv.URL); got.Updates != nil || got.Cameras != nil || got.RefusalRules != nil || got.Version == "" {
		t.Fatalf("relayed healthz = %+v", got)
	}
}

func healthz(t *testing.T, base string) hiveapp.Health {
	t.Helper()
	res, err := http.Get(base + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var h hiveapp.Health
	if err := json.NewDecoder(res.Body).Decode(&h); err != nil {
		t.Fatal(err)
	}
	return h
}

// A browser on the hive's machine is loopback too, and /healthz answers any
// origin: a web page there must not read the patch level or the camera
// count. Browsers send Origin on cross-origin requests; hive-updater and
// the hive CLI never do (#120 review).
func TestHealthzKeepsTheLocalExtrasFromWebPages(t *testing.T) {
	f := newAPIWith(t, func(d *hiveapp.Deps) {
		d.Version = "0.1.6"
		d.Health = fakeHealth{cams: map[string]health.CameraHealth{"cam_a": {Camera: "cam_a", Enabled: true, Online: true}}}
	})
	if got := healthz(t, f.srv.URL); got.Updates == nil || got.Recording == nil || got.Cameras == nil || got.RefusalRules == nil {
		t.Fatalf("local tool: %+v", got)
	}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, f.srv.URL+"/healthz", nil)
	req.Header.Set("Origin", "https://evil.example")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body map[string]any
	_ = json.NewDecoder(res.Body).Decode(&body)
	if body["status"] != "ok" || body["version"] != "0.1.6" || body["updates"] != nil || body["recording"] != nil || body["cameras"] != nil || body["refusal_rules"] != nil {
		t.Fatalf("web page got %v", body)
	}
}

// ADR-0018, amendment 2026-12-26 (#252): a rollback says which camera was
// missing and why, to the owner and to this machine; one from an older
// updater, or not about cameras, says nothing of them.
func TestARollbackSaysWhichCamerasWereMissing(t *testing.T) {
	f, _, _ := updatesFixture(t, "on")
	owner := f.token(t, auth.RoleOwner)
	last := func(kind, details string) (*hiveapp.LastUpdate, string) {
		t.Helper()
		if err := f.st.Actions().Append(context.Background(), store.Action{Actor: "updater", Action: kind, Target: "hive", Details: json.RawMessage(details)}); err != nil {
			t.Fatal(err)
		}
		r := f.do(t, "GET", "/v0/hive/updates", owner, nil)
		if r.Status != http.StatusOK {
			t.Fatalf("%d %v", r.Status, r.Body)
		}
		raw, _ := json.Marshal(r.Body["last"])
		return healthz(t, f.srv.URL).Updates.Last, string(raw)
	}
	want := []update.MissingCamera{{Camera: "cam_a", Reason: "no_video"}, {Camera: "cam_b"}, {Camera: "cam_c", Reason: "redirect", SameRule: true}}
	local, api := last("update.rolled_back", `{"from":"0.1.6","to":"0.1.7","cameras":[{"camera":"cam_a","reason":"no_video"},{"camera":"cam_b"},{"camera":"cam_c","reason":"redirect","same_rule":true}]}`)
	if !slices.Equal(local.Cameras, want) || !strings.Contains(api, `"cameras":[{"camera":"cam_a","reason":"no_video"},{"camera":"cam_b"},{"camera":"cam_c","reason":"redirect","same_rule":true}]`) {
		t.Fatalf("local %+v\napi %s", local, api)
	}
	if local, api = last("update.rolled_back", `{"from":"0.1.6","to":"0.1.8"}`); local.To != "0.1.8" || local.Cameras != nil || strings.Contains(api, "cameras") {
		t.Fatalf("local %+v\napi %s", local, api)
	}
}

// ADR-0018, amendment 2026-12-27, point 7: that a version does not run well and
// stays is the last word on the update, with the reason, until the next one.
func TestAVersionThatStaysSaysWhy(t *testing.T) {
	f, _, _ := updatesFixture(t, "on")
	owner := f.token(t, auth.RoleOwner)
	for _, tc := range []struct{ kind, details, reason string }{
		{"update.applied", `{"from":"0.1.6","to":"0.1.7","not_compared":"crashing"}`, ""},
		{"update.not_rolled_back", `{"from":"0.1.6","to":"0.1.7","reason":"crashing"}`, "crashing"},
		{"update.rolled_back", `{"from":"0.1.6","to":"0.1.7"}`, ""},
	} {
		if err := f.st.Actions().Append(context.Background(), store.Action{Actor: "updater", Action: tc.kind, Target: "hive", Details: json.RawMessage(tc.details)}); err != nil {
			t.Fatal(err)
		}
		last := f.do(t, "GET", "/v0/hive/updates", owner, nil).Body["last"].(map[string]any)
		reason, _ := last["reason"].(string)
		if local := healthz(t, f.srv.URL).Updates.Last; last["action"] != tc.kind || last["to"] != "0.1.7" || reason != tc.reason || local.Action != tc.kind || local.Reason != tc.reason {
			t.Errorf("after %s: %v, local %+v", tc.kind, last, local)
		}
	}
}

// ADR-0018, amendment 2026-12-26, point 6: who asked for an update reads that
// it waits, why and until when; not any more once that time has passed, the
// update has come to an end, or the version runs.
func TestAnUpdateThatWasPutOffSaysUntilWhen(t *testing.T) {
	f, _, _ := updatesFixture(t, "on")
	owner := f.token(t, auth.RoleOwner)
	soon := time.Now().Add(4 * time.Minute).UTC().Truncate(time.Second)
	add := func(kind string, data map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(data)
		if err := f.st.Actions().Append(context.Background(), store.Action{Actor: "updater", Action: kind, Target: "hive", Details: raw}); err != nil {
			t.Fatal(err)
		}
	}
	off := func(version, reason string, until time.Time) {
		t.Helper()
		add("update.put_off", map[string]any{"running": "0.1.6", "offered": version, "reason": reason, "until": until})
	}
	want := func(version, reason string) {
		t.Helper()
		got := healthz(t, f.srv.URL).Updates.PutOff
		if version == "" {
			if got != nil {
				t.Fatalf("still put off: %+v", got)
			}
			return
		}
		if got == nil || got.Version != version || got.Reason != reason || !got.Until.Equal(soon) {
			t.Fatalf("put off = %+v, want %s %s", got, version, reason)
		}
		r := f.do(t, "GET", "/v0/hive/updates", owner, nil)
		api, _ := r.Body["put_off"].(map[string]any)
		if api["version"] != version || api["reason"] != reason || api["until"] != soon.Format(time.RFC3339) {
			t.Fatalf("api %v", r.Body)
		}
	}
	want("", "")
	off("99.0.1", "starting", soon)
	want("99.0.1", "starting")
	off("99.0.1", "no_answer", soon)
	want("99.0.1", "no_answer") // the newest
	off("99.0.1", "starting", time.Now().Add(-time.Second))
	want("", "")
	off("0.0.1", "starting", soon) // a package brought a newer one since
	want("", "")
	off("99.0.1", "starting", soon)
	add("update.rolled_back", map[string]any{"from": "0.1.6", "to": "99.0.1"})
	want("", "")
}

// Point 7: an update after a version that did not work was not judged by the
// cameras, and says so with the reason, to the owner and to this machine.
func TestAnUpdateThatWasNotComparedSaysSo(t *testing.T) {
	f, _, _ := updatesFixture(t, "on")
	owner := f.token(t, auth.RoleOwner)
	for details, want := range map[string]string{
		`{"from":"0.1.14","to":"0.1.15","not_compared":"crashing"}`:       "crashing",
		`{"from":"0.1.14","to":"0.1.15","not_compared":"no_answer"}`:      "no_answer",
		`{"from":"0.1.14","to":"0.1.15","not_compared":"waits_for_disk"}`: "waits_for_disk",
		`{"from":"0.1.14","to":"0.1.15"}`:                                 "",
	} {
		if err := f.st.Actions().Append(context.Background(), store.Action{Actor: "updater", Action: "update.applied", Target: "hive", Details: json.RawMessage(details)}); err != nil {
			t.Fatal(err)
		}
		local := healthz(t, f.srv.URL).Updates.Last
		api, _ := f.do(t, "GET", "/v0/hive/updates", owner, nil).Body["last"].(map[string]any)
		if got, _ := api["not_compared"].(string); local.NotCompared != want || got != want {
			t.Errorf("%s: local %+v, api %v", details, local, api)
		}
	}
}

// #283: the last restart by hive-updater is told on this machine and to the
// owner, and whether the updater left the hive alone after it.
func TestARestartByTheWatchdogIsTold(t *testing.T) {
	f, _, _ := updatesFixture(t, "on")
	owner := f.token(t, auth.RoleOwner)
	at := time.Date(2026, 12, 27, 3, 12, 0, 0, time.UTC)
	add := func(kind, details string) {
		t.Helper()
		at = at.Add(time.Minute)
		if err := f.st.Actions().Append(context.Background(), store.Action{At: at, Actor: "updater", Action: kind, Target: "hive", Details: json.RawMessage(details)}); err != nil {
			t.Fatal(err)
		}
	}
	want := func(want string) {
		t.Helper()
		local, _ := json.Marshal(healthz(t, f.srv.URL).Updates.LastRestart)
		api, _ := json.Marshal(f.do(t, "GET", "/v0/hive/updates", owner, nil).Body["last_restart"])
		for who, got := range map[string][]byte{"this machine": local, "the owner": api} {
			var g, w any
			_, _ = json.Unmarshal(got, &g), json.Unmarshal([]byte(want), &w)
			if !reflect.DeepEqual(g, w) {
				t.Fatalf("%s reads %s, want %s", who, got, want)
			}
		}
	}
	want(`null`)
	add("watchdog.restarted", `{"version":"0.1.6","why":"no_answer","silent_s":130,"killed":false}`)
	want(`{"at":"2026-12-27T03:13:00Z","why":"no_answer","silent_s":130}`)
	add("watchdog.restarted", `{"version":"0.1.6","why":"stalled","part":"health","silent_s":420}`)
	add("watchdog.gave_up", `{"version":"0.1.6","restarts":3}`)
	want(`{"at":"2026-12-27T03:14:00Z","why":"stalled","part":"health","silent_s":420,"gave_up":true}`)
	add("watchdog.restarted", `{"version":"0.1.6","why":"no_answer","silent_s":3000}`)
	want(`{"at":"2026-12-27T03:16:00Z","why":"no_answer","silent_s":3000}`)
}
