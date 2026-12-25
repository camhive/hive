package hiveapp_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/auth"
	"github.com/camhive/hive/internal/capability"
	"github.com/camhive/hive/internal/hiveapp"
	"github.com/camhive/hive/internal/store"
)

// The picture of an Object event (ADR-0025 decision 4, #214).

// thumbs is an archive that has the picture jpeg of Events beside the
// footage of one stream, sealed or not.
type thumbs struct {
	stream string
	event  int64
	at     time.Time
	err    error // instead of "none", for whatever is asked
	asked  int
}

const jpeg = "\xff\xd8\xff\xe0 a person"

func (p *thumbs) read(_, stream string, at time.Time, event int64) ([]byte, error) {
	p.asked++
	if stream == p.stream && event == p.event && at.Equal(p.at) {
		return []byte(jpeg), nil
	}
	if p.err != nil {
		return nil, p.err
	}
	return nil, archive.ErrNoThumbnail
}

// newThumbFixture is an API with an Object event on the fixture's camera and
// its picture beside the footage of the stream.
func newThumbFixture(t *testing.T, stream string) (*encFixture, *thumbs, string) {
	t.Helper()
	f := newEncFixture(t)
	p := &thumbs{stream: stream, at: time.Date(2026, 11, 9, 10, 2, 0, 0, time.UTC)}
	id, err := f.st.Events().Begin(context.Background(), store.Event{Camera: f.camera, Kind: "object.person", At: p.at, Data: json.RawMessage(`{"confidence":0.8}`)})
	if err != nil {
		t.Fatal(err)
	}
	p.event = id
	f.deps.Thumbnails = p.read
	f.srv = httptest.NewServer(hiveapp.NewAPI(*f.deps))
	t.Cleanup(f.srv.Close)
	return f, p, thumbPath(f.camera, id)
}

func thumbPath(camera string, event int64) string {
	return "/v0/cameras/" + camera + "/events/" + strconv.FormatInt(event, 10) + "/thumbnail"
}

func TestThumbnailIsServedWithTheRightsOfPlayback(t *testing.T) {
	for _, stream := range []string{"main", "sub"} {
		t.Run(stream, func(t *testing.T) {
			f, _, path := newThumbFixture(t, stream)
			viewer := f.token(t, auth.RoleViewer, f.camera)
			req, _ := http.NewRequestWithContext(context.Background(), "GET", f.srv.URL+path, nil)
			req.Header.Set("Authorization", "Bearer "+viewer)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/jpeg" || resp.Header.Get("Cache-Control") != "no-store" || string(body) != jpeg {
				t.Fatalf("%d %v %q", resp.StatusCode, resp.Header, body)
			}
			wantCode(t, "no token", f.do(t, "GET", path, "", nil), 401, "token_missing")
			wantCode(t, "another camera's viewer", f.do(t, "GET", path, f.token(t, auth.RoleViewer, "cam_other"), nil), 404, "not_found")
		})
	}
}

func TestThumbnailThatIsNotThereSaysSo(t *testing.T) {
	f, p, path := newThumbFixture(t, "main")
	other, err := f.st.Events().Append(context.Background(), store.Event{Camera: "cam_other", Kind: "object.person", At: p.at})
	if err != nil {
		t.Fatal(err)
	}
	for what, bad := range map[string]string{
		"an unknown event":        thumbPath(f.camera, 999),
		"another camera's event":  thumbPath(f.camera, other),
		"an id that is no number": "/v0/cameras/" + f.camera + "/events/x/thumbnail",
	} {
		wantCode(t, what, f.do(t, "GET", bad, f.owner, nil), 404, "no_thumbnail")
	}
	if p.asked != 0 {
		t.Error("the archive was asked for an event that is not the camera's")
	}
	p.stream = "gone" // with its footage
	wantCode(t, "deleted", f.do(t, "GET", path, f.owner, nil), 404, "no_thumbnail")
	p.err = archive.ErrInvalidThumbnail
	wantCode(t, "a file the hive did not write", f.do(t, "GET", path, f.owner, nil), 404, "no_thumbnail")
	p.err = archive.ErrLocked
	wantCode(t, "locked on the way", f.do(t, "GET", path, f.owner, nil), 423, "archive_locked")
	p.err = errors.New("disk gone")
	wantCode(t, "a disk error", f.do(t, "GET", path, f.owner, nil), 500, "internal")
}

// While the archive is locked nobody gets a picture, whatever the archive
// would say (one stored before encryption is still in clear), and the Event
// is listed all the same.
func TestThumbnailWaitsForTheUnlockedArchive(t *testing.T) {
	f, p, path := newThumbFixture(t, "main")
	f.post(t, "", f.owner, map[string]string{"passphrase": passphrase})
	if r := f.do(t, "GET", path, f.owner, nil); r.Status != 200 {
		t.Fatalf("unlocked: %d %v", r.Status, r.Body)
	}
	f.post(t, "/lock", f.owner, nil)
	asked := p.asked
	wantCode(t, "locked", f.do(t, "GET", path, f.owner, nil), 423, "archive_locked")
	wantCode(t, "locked, an unknown event", f.do(t, "GET", thumbPath(f.camera, 999), f.owner, nil), 423, "archive_locked")
	if p.asked != asked {
		t.Error("the archive was asked while it is locked")
	}
	r := f.do(t, "GET", "/v0/cameras/"+f.camera+"/events?from=2026-11-09T10:00:00Z&to=2026-11-09T10:05:00Z", f.viewer, nil)
	if r.Status != 200 || len(r.List) != 1 || r.List[0]["kind"] != "object.person" || r.List[0]["data"].(map[string]any)["confidence"] != 0.8 {
		t.Fatalf("events while locked: %d %v", r.Status, r.List)
	}
}

// Looking at the timeline is not playback: an open page that shows pictures
// must not keep the archive from locking after inactivity (#147).
func TestThumbnailDoesNotKeepTheArchiveUnlocked(t *testing.T) {
	f, _, path := newThumbFixture(t, "main")
	f.unlocked(t, map[string]string{"after": "1h"})
	for range 4 {
		f.clock.pass(20 * time.Minute)
		if r := f.do(t, "GET", path, f.owner, nil); r.Status != 200 {
			t.Fatalf("thumbnail: %d %v", r.Status, r.Body)
		}
	}
	if !f.check(t) {
		t.Fatal("80 minutes without playback, and the archive is still unlocked")
	}
}

func TestThumbnailIsNotReadyWithoutAnArchive(t *testing.T) {
	f := newAPI(t)
	wantCode(t, "no archive", f.do(t, "GET", thumbPath("cam_x", 1), f.token(t, auth.RoleOwner, "*"), nil), 503, "not_ready")
}

// GET /v0/hive says what the hive can do at this moment (ADR-0025).
func TestHiveInfoFollowsAConditionalCapability(t *testing.T) {
	works := false
	f := newAPIWith(t, func(d *hiveapp.Deps) {
		d.Capabilities = func() []string { return capability.Names(func(string) bool { return works }) }
	})
	has := func() bool {
		for _, c := range f.do(t, "GET", "/v0/hive", f.token(t, auth.RoleViewer, "cam_x"), nil).Body["capabilities"].([]any) {
			if c == capability.AnalyticsObjects {
				return true
			}
		}
		return false
	}
	if has() {
		t.Fatal("declared without a detector")
	}
	works = true
	if !has() {
		t.Fatal("not declared with one")
	}
}
