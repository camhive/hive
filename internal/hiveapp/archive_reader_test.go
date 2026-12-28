package hiveapp_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/auth"
	"github.com/camhive/hive/internal/hiveapp"
)

// ADR-0019 §6: playback and sound come from the hive's own archive reader,
// over a real recording (H.264 with G.711 stored as LPCM, see
// internal/archive/testdata).
func TestArchiveAnswersFromTheRecordingItself(t *testing.T) {
	f, play, cam := newArchiveAPI(t)
	root := t.TempDir()
	if err := os.CopyFS(filepath.Join(root, string(cam.ID)), os.DirFS("../archive/testdata/recording/cam_gold")); err != nil {
		t.Fatal(err)
	}
	reader := archive.NewReader(root, archive.OpenPlain)
	play.real = hiveapp.ArchiveFetch(reader)
	viewer := f.token(t, auth.RoleViewer, string(cam.ID))
	base := "/v0/cameras/" + string(cam.ID) + "/archive/"

	// A start with a fraction counts from its whole second, as the
	// engine's playback URL did; the answer is the span, video only.
	status, body := getRaw(t, f, base+"play?stream=main&start=2026-11-15T23:22:01.700Z&duration=1", viewer)
	if want := playableSpan(t, reader, string(cam.ID), "2026-11-15T23:22:01Z", time.Second); status != 200 || !bytes.Equal(body, want) {
		t.Fatalf("play: %d, %d bytes, want the %d bytes of the span", status, len(body), len(want))
	}

	// Reading stops at the fragment where the video reaches the end, so
	// the sound can end a few tens of milliseconds early (as it did).
	status, body = getRaw(t, f, base+"audio?stream=main&start=2026-11-15T23:22:01Z&duration=3", viewer)
	if secs := float64(len(body)-44) / (2 * 8000); status != 200 || string(body[:4]) != "RIFF" || secs < 2.8 || secs > 3 {
		t.Fatalf("audio: %d, %.2f s, want about 3 s of 8 kHz WAV", status, secs)
	}

	if r := f.do(t, "GET", base+"play?stream=main&start=2026-11-15T23:30:00Z&duration=10", viewer, nil); r.Status != 404 || r.Body["code"] != "no_footage" {
		t.Fatalf("no footage: %d %v", r.Status, r.Body)
	}
}

func playableSpan(t *testing.T, r *archive.Reader, camera, start string, length time.Duration) []byte {
	t.Helper()
	at, _ := time.Parse(time.RFC3339, start)
	span, err := r.Span(context.Background(), camera, "main", at, length)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = span.Close() }()
	var out bytes.Buffer
	if err := archive.CopyPlayable(&out, span); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func getRaw(t *testing.T, f *apiFixture, path, token string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), "GET", f.srv.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

// A damaged recording is not an engine that is down (#272): it has its own
// code, for the picture and for the sound, whether nothing of it can be read
// or, for the sound, only a part. Another recording still plays.
func TestADamagedRecordingHasItsOwnCode(t *testing.T) {
	f, play, cam := newArchiveAPI(t)
	src := filepath.Join("..", "archive", "testdata", "recording", "cam_gold", "main")
	files, err := os.ReadDir(src)
	if err != nil || len(files) < 2 {
		t.Fatal(files, err)
	}
	whole, err := os.ReadFile(filepath.Join(src, files[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	dir := filepath.Join(root, string(cam.ID), "main")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	put := func(name string, nth int) { // its nth run of samples claims 4 billion of them; -1: whole
		data := bytes.Clone(whole)
		at := 0
		for range nth + 1 {
			at += bytes.Index(data[at:], []byte("trun")) + 4
		}
		if nth >= 0 {
			copy(data[at+4:], []byte{0xff, 0xff, 0xff, 0xff})
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("2026-11-15_10-00-00-000000_Z.mp4", 0)
	put("2026-11-15_11-00-00-000000_Z.mp4", 2)
	put("2026-11-15_12-00-00-000000_Z.mp4", -1)
	play.real = hiveapp.ArchiveFetch(archive.NewReader(root, archive.OpenPlain))
	tok := f.token(t, auth.RoleViewer, string(cam.ID))
	base := "/v0/cameras/" + string(cam.ID) + "/archive/"
	wantCode(t, "play", f.do(t, "GET", base+"play?start=2026-11-15T10:00:00Z&duration=1", tok, nil), 502, "recording_damaged")
	wantCode(t, "audio", f.do(t, "GET", base+"audio?start=2026-11-15T10:00:00Z&duration=1", tok, nil), 502, "recording_damaged")
	wantCode(t, "audio of the part before", f.do(t, "GET", base+"audio?start=2026-11-15T11:00:00Z&duration=9", tok, nil), 502, "recording_damaged")
	if status, body := getRaw(t, f, base+"play?start=2026-11-15T12:00:00Z&duration=1", tok); status != 200 || len(body) == 0 {
		t.Errorf("a whole one: %d, %d bytes", status, len(body))
	}
}
