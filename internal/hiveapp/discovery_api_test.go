package hiveapp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/camhive/hive/internal/auth"
	"github.com/camhive/hive/internal/camsim"
	"github.com/camhive/hive/internal/hiveapp"
	"github.com/camhive/hive/internal/onvif"
)

type fakeDiscovery struct {
	found []onvif.Discovered
	creds onvif.Credentials
	err   error
}

func (f *fakeDiscovery) Discover(context.Context) ([]onvif.Discovered, error) { return f.found, f.err }
func (f *fakeDiscovery) Probe(_ context.Context, xaddr string, creds onvif.Credentials) (hiveapp.ProbeResult, error) {
	if creds != f.creds {
		return hiveapp.ProbeResult{}, onvif.ErrUnauthorized
	}
	if xaddr == "http://dead/onvif/device_service" {
		return hiveapp.ProbeResult{}, errors.New("dial tcp: no route")
	}
	return hiveapp.ProbeResult{Device: onvif.DeviceInfo{Manufacturer: "Camsim", Model: "Sim-1"}, Profiles: []hiveapp.ProbedProfile{
		{Token: "p-main", Name: "main", Encoding: "H264", Width: 1920, Height: 1080, FPS: 25, URL: "rtsp://cam/main"},
		{Token: "p-sub", Name: "sub", Encoding: "H264", Width: 640, Height: 360, FPS: 15, URL: "rtsp://cam/sub"},
	}}, nil
}

func newAPIWithDiscovery(t *testing.T, d hiveapp.Discoverer) *apiFixture {
	t.Helper()
	return newAPIWith(t, func(deps *hiveapp.Deps) { deps.Discovery = d })
}

func (f *apiFixture) call(t *testing.T, method, path, token string, body any) (int, []byte) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req, _ := http.NewRequest(method, f.srv.URL+path, &buf)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out bytes.Buffer
	_, _ = out.ReadFrom(res.Body)
	return res.StatusCode, out.Bytes()
}

// The owner discovers cameras, probes one with credentials, and adds it with
// the probed streams; the ingest then has URLs to pull.
func TestDiscoverProbeAndAddONVIFCamera(t *testing.T) {
	disc := &fakeDiscovery{found: []onvif.Discovered{{XAddr: "http://10.0.0.5/onvif/device_service", Name: "Door", Scopes: []string{"onvif://www.onvif.org/name/Door"}}}, creds: onvif.Credentials{Username: "admin", Password: "pw"}}
	f := newAPIWithDiscovery(t, disc)
	owner := f.token(t, auth.RoleOwner, "*")

	st, body := f.call(t, http.MethodGet, "/v0/discovery", owner, nil)
	var found []map[string]any
	_ = json.Unmarshal(body, &found)
	if st != http.StatusOK || len(found) != 1 || found[0]["xaddr"] != "http://10.0.0.5/onvif/device_service" || found[0]["name"] != "Door" {
		t.Fatalf("discover: %d %s", st, body)
	}
	if st, _ := f.call(t, http.MethodGet, "/v0/discovery", f.token(t, auth.RoleOperator, "*"), nil); st != http.StatusForbidden {
		t.Fatalf("operator must not discover: %d", st)
	}

	// Probe: wrong credentials are told apart from an unreachable camera.
	st, body = f.call(t, http.MethodPost, "/v0/discovery/probe", owner, map[string]any{"address": "http://10.0.0.5/onvif/device_service", "credentials": map[string]string{"username": "admin", "password": "wrong"}})
	if st != http.StatusBadGateway || !bytes.Contains(body, []byte(`"camera_auth"`)) {
		t.Fatalf("bad credentials: %d %s", st, body)
	}
	st, body = f.call(t, http.MethodPost, "/v0/discovery/probe", owner, map[string]any{"address": "http://dead/onvif/device_service", "credentials": map[string]string{"username": "admin", "password": "pw"}})
	if st != http.StatusBadGateway || !bytes.Contains(body, []byte(`"camera"`)) || bytes.Contains(body, []byte(`"camera_auth"`)) {
		t.Fatalf("dead camera: %d %s", st, body)
	}
	if st, _ := f.call(t, http.MethodPost, "/v0/discovery/probe", owner, map[string]any{}); st != http.StatusUnprocessableEntity {
		t.Fatalf("missing address: %d", st)
	}
	st, body = f.call(t, http.MethodPost, "/v0/discovery/probe", owner, map[string]any{"address": "http://10.0.0.5/onvif/device_service", "credentials": map[string]string{"username": "admin", "password": "pw"}})
	var probe hiveapp.ProbeResult
	_ = json.Unmarshal(body, &probe)
	if st != http.StatusOK || probe.Device.Model != "Sim-1" || len(probe.Profiles) != 2 || probe.Profiles[0].URL != "rtsp://cam/main" {
		t.Fatalf("probe: %d %s", st, body)
	}

	// Add the camera with the two probed streams.
	st, body = f.call(t, http.MethodPost, "/v0/cameras", owner, map[string]any{
		"name": "Door", "group": "Outside", "source": map[string]string{"kind": "onvif", "address": "http://10.0.0.5/onvif/device_service"},
		"credentials": map[string]string{"username": "admin", "password": "pw"},
		"streams": map[string]any{
			"main": map[string]any{"url": "rtsp://cam/main", "profile_token": "p-main", "codec": "H264", "width": 1920, "height": 1080},
			"sub":  map[string]any{"url": "rtsp://cam/sub", "profile_token": "p-sub", "codec": "H264", "width": 640, "height": 360},
		},
	})
	var cam struct {
		ID      string `json:"id"`
		Streams map[string]struct {
			URL          string `json:"URL"`
			ProfileToken string `json:"ProfileToken"`
			Codec        string `json:"Codec"`
		} `json:"streams"`
	}
	_ = json.Unmarshal(body, &cam)
	if st != http.StatusCreated || cam.Streams["main"].URL != "rtsp://cam/main" || cam.Streams["sub"].ProfileToken != "p-sub" || cam.Streams["main"].Codec != "H264" {
		t.Fatalf("create: %d %s", st, body)
	}

	// Without a discoverer the endpoint says so instead of failing oddly.
	plain := newAPI(t)
	if st, body := plain.call(t, http.MethodGet, "/v0/discovery", plain.token(t, auth.RoleOwner, "*"), nil); st != http.StatusServiceUnavailable || !bytes.Contains(body, []byte("not_ready")) {
		t.Fatalf("no discoverer: %d %s", st, body)
	}
}

// A camera cannot send the login that the owner enters to another host, not
// while its profiles are read and not with the stream addresses it gives
// (ADR-0017, decision 8). A redirect has a code of its own.
func TestProbeStaysWithTheCamera(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("another host was asked") }))
	defer other.Close()
	f := newAPIWithDiscovery(t, hiveapp.ONVIFDiscoverer{})
	owner := f.token(t, auth.RoleOwner, "*")
	probe := func(cfg camsim.Config) (int, []byte) {
		cfg.Username, cfg.Password, cfg.Cameras = "admin", "pw", []camsim.Camera{{Name: "front"}}
		h, _ := camsim.ONVIFHandler(cfg)
		srv := httptest.NewServer(h)
		defer srv.Close()
		return f.call(t, http.MethodPost, "/v0/discovery/probe", owner, map[string]any{"address": srv.URL + "/onvif/device_service", "credentials": map[string]string{"username": "admin", "password": "pw"}})
	}
	for _, path := range []string{"/onvif/device_service", "/onvif/media_service"} {
		st, body := probe(camsim.Config{Redirect: camsim.Redirect{Path: path, To: other.URL, Status: http.StatusTemporaryRedirect}})
		if st != http.StatusBadGateway || !bytes.Contains(body, []byte(`"camera_redirect"`)) || bytes.Contains(body, []byte(other.URL)) {
			t.Errorf("%s: %d %s", path, st, body)
		}
	}
	st, body := probe(camsim.Config{Host: "cloud.example", RTSPPort: 7447})
	if st != http.StatusOK || bytes.Contains(body, []byte("cloud.example")) || !bytes.Contains(body, []byte(`"rtsp://127.0.0.1:7447/front/main"`)) {
		t.Errorf("streams elsewhere: %d %s", st, body)
	}
}

// A profile whose stream address is of no use is left out, the others keep
// their order. Only a camera with no other fails, with the last refusal.
func TestProbeLeavesOutProfilesWithoutAStream(t *testing.T) {
	f := newAPIWithDiscovery(t, hiveapp.ONVIFDiscoverer{})
	owner := f.token(t, auth.RoleOwner, "*")
	sim, _ := camsim.ONVIFHandler(camsim.Config{RTSPPort: 554, Cameras: []camsim.Camera{{Name: "a"}, {Name: "b"}}})
	all := []string{"prof_a_main", "prof_a_sub", "prof_b_main", "prof_b_sub"}
	const fault = "a fault"
	for name, c := range map[string]struct {
		gives  map[string]string // by profile; the others are good
		want   []string
		reason string
	}{
		"all good":           {nil, all, ""},
		"first is http":      {map[string]string{all[0]: "http://10.0.0.5/a.m3u8"}, all[1:], ""},
		"empty in between":   {map[string]string{all[1]: ""}, []string{all[0], all[2], all[3]}, ""},
		"last is no URL":     {map[string]string{all[3]: "rtsp://10.0.0.5/%zz?password=pw"}, all[:3], ""},
		"one left":           {map[string]string{all[0]: "", all[1]: "/s", all[3]: "rtmp://10.0.0.5/s"}, all[2:3], ""},
		"none left":          {map[string]string{all[0]: "", all[1]: "", all[2]: "", all[3]: "http://10.0.0.5/s?password=pw"}, nil, "neither rtsp nor rtsps"},
		"none left, no URLs": {map[string]string{all[0]: "http://10.0.0.5/s", all[1]: "/s", all[2]: "/s", all[3]: " "}, nil, "empty"},
		"a refused question": {map[string]string{all[1]: fault}, nil, "NoProfile"}, // no address at all: the camera failed
	} {
		t.Run(name, func(t *testing.T) {
			cam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				for token, uri := range c.gives {
					if !bytes.Contains(body, []byte("GetStreamUri")) || !bytes.Contains(body, []byte(">"+token+"<")) {
						continue
					}
					answer := "<GetStreamUriResponse><MediaUri><Uri>" + uri + "</Uri></MediaUri></GetStreamUriResponse>"
					if uri == fault {
						answer = "<e:Fault><e:Code><e:Value>e:Sender</e:Value><e:Subcode><e:Value>ter:NoProfile</e:Value></e:Subcode></e:Code></e:Fault>"
					}
					_, _ = fmt.Fprintf(w, `<e:Envelope xmlns:e="http://www.w3.org/2003/05/soap-envelope"><e:Body>%s</e:Body></e:Envelope>`, answer)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				sim.ServeHTTP(w, r)
			}))
			defer cam.Close()
			st, body := f.call(t, http.MethodPost, "/v0/discovery/probe", owner, map[string]any{"address": cam.URL + "/onvif/device_service"})
			if c.want == nil {
				if st != http.StatusBadGateway || !bytes.Contains(body, []byte(`"camera"`)) || !bytes.Contains(body, []byte(c.reason)) || bytes.Contains(body, []byte("password")) {
					t.Errorf("%d %s, want the reason %q", st, body, c.reason)
				}
				return
			}
			var res hiveapp.ProbeResult
			_ = json.Unmarshal(body, &res)
			var got []string
			for _, p := range res.Profiles {
				got = append(got, p.Token)
				if !strings.HasPrefix(p.URL, "rtsp://127.0.0.1:554/") {
					t.Errorf("%s leads to %q", p.Token, p.URL)
				}
			}
			if st != http.StatusOK || !slices.Equal(got, c.want) {
				t.Errorf("%d %s\n got %v\nwant %v", st, body, got, c.want)
			}
		})
	}
}
