package camsim

import (
	"bytes"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// ADR-0025, decision 2: cameras whose keyframes do not serve the object
// detector, with and without a snapshot.
func TestFFmpegArgsForCamerasWithoutUsableKeyframes(t *testing.T) {
	cfg := testConfig()
	cam := cfg.Cameras[0]
	args := func(c Camera, s Stream) string { return strings.Join(cfg.ffmpegArgs(c, s), " ") }
	if got := args(cam, Sub); !strings.Contains(got, "-g 30 ") || strings.Contains(got, "intra-refresh") || strings.Contains(got, "image2") {
		t.Errorf("by default a keyframe every 2 s and no snapshot: %s", got)
	}
	cam.KeyframeEvery = 20 * time.Second
	if got := args(cam, Sub); !strings.Contains(got, "-g 300 ") {
		t.Errorf("a long GOP: %s", got)
	}
	cam.IntraRefresh, cam.Snapshot = true, true
	if got := args(cam, Main); !strings.Contains(got, "-x264-params intra-refresh=1 -force_key_frames expr:lt(t,30)") || !strings.HasSuffix(got, "front.jpg") {
		t.Errorf("intra refresh and a snapshot: %s", got)
	}
	if got := args(cam, Sub); strings.Contains(got, "front.jpg") {
		t.Errorf("the snapshot is the main picture, not the sub's: %s", got)
	}
	cam.Codec = H265
	if !slices.Contains(cfg.ffmpegArgs(cam, Sub), "-x265-params") {
		t.Error("intra refresh in H.265 is x265's")
	}
}

func TestTheSnapshotOfACameraThatHasOne(t *testing.T) {
	cfg := testConfig()
	cfg.Cameras[0].Snapshot = true
	srv := httptest.NewServer(newONVIFHandler(&cfg))
	defer srv.Close()
	ask := func(token string) string {
		return `<trt:GetSnapshotUri xmlns:trt="http://www.onvif.org/ver10/media/wsdl"><trt:ProfileToken>` + token + `</trt:ProfileToken></trt:GetSnapshotUri>`
	}
	out := soap(t, srv, "/onvif/media_service", ask("prof_front_sub"))
	if want := "http://127.0.0.1:18080/onvif/snapshot/prof_front_sub?channel=1&amp;quality=high<"; !strings.Contains(out, want) {
		t.Fatalf("no %s in %s", want, out)
	}
	get := func(path string) (int, []byte) {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var b bytes.Buffer
		_, _ = b.ReadFrom(resp.Body)
		return resp.StatusCode, b.Bytes()
	}
	status, body := get("/onvif/snapshot/prof_front_sub")
	if c, err := jpeg.DecodeConfig(bytes.NewReader(body)); status != 200 || err != nil || c.Width != 1280 {
		t.Errorf("the snapshot: %d, %+v, %v", status, c, err)
	}
	if status, _ := get("/onvif/snapshot/prof_yard_sub"); status != 404 {
		t.Errorf("a camera without snapshots answers %d", status)
	}
	cfg.Username, cfg.Password = "admin", "secret"
	if status, _ := get("/onvif/snapshot/prof_front_sub"); status != 401 {
		t.Errorf("without the login: %d", status)
	}
}
