package camsim_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"

	"github.com/camhive/hive/internal/camsim"
	"github.com/camhive/hive/internal/testports"
)

// A simulated camera refuses a login and drops a stream with the answers
// real cameras give: 401 and 404 (#194), and refers to where a stream has moved
// (#239).
func TestSimulatorRefusesALoginAndDropsAStream(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ports := testports.Get(t, 3)
	movedTo := fmt.Sprintf("rtsp://127.0.0.1:%d/front/sub", ports[0])
	sim, err := camsim.New(camsim.Config{
		Host: "127.0.0.1", RTSPPort: ports[0], APIPort: ports[1], ONVIFPort: ports[2],
		Cameras:  []camsim.Camera{{Name: "front", Codec: camsim.H264, FPS: 10, Main: camsim.Resolution{Width: 320, Height: 180}, StreamMovedTo: movedTo}},
		Username: "admin", Password: "secret", RTSPLogin: true, WorkDir: t.TempDir(),
	})
	if errors.Is(err, camsim.ErrMissingTool) {
		t.Skipf("skipping: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sim.Stop)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := sim.Start(ctx); err != nil {
		t.Fatal(err)
	}
	expect := func(login, path string, want base.StatusCode) {
		t.Helper()
		if got := describe(t, fmt.Sprintf("rtsp://%s127.0.0.1:%d/%s", login, ports[0], path)); got != want {
			t.Fatalf("DESCRIBE %s with login %q: %d, want %d", path, login, got, want)
		}
	}
	expect("admin:secret@", "front/main", base.StatusOK)
	expect("admin:wrong@", "front/main", base.StatusUnauthorized)
	expect("", "front/main", base.StatusUnauthorized)
	expect("admin:secret@", "ch1", base.StatusNotFound)
	expect("", "front/moved", base.StatusUnauthorized)
	expect("admin:secret@", "front/moved", base.StatusOK) // the client follows
	if got := location(t, fmt.Sprintf("rtsp://admin:secret@127.0.0.1:%d/front/moved", ports[0])); got != movedTo {
		t.Fatalf("a moved stream refers to %q, want %q", got, movedTo)
	}

	if err := sim.DropStream("front", camsim.Main); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for describe(t, fmt.Sprintf("rtsp://admin:secret@127.0.0.1:%d/front/main", ports[0])) != base.StatusNotFound {
		if time.Now().After(deadline) {
			t.Fatal("a dropped stream still answers")
		}
		time.Sleep(100 * time.Millisecond)
	}
	expect("admin:secret@", "front/sub", base.StatusOK)
	if err := sim.DropStream("yard", camsim.Main); err == nil {
		t.Fatal("dropped a stream of a camera there is not")
	}
}

func TestALoginForTheStreamsNeedsAUsername(t *testing.T) {
	c := camsim.Config{Cameras: []camsim.Camera{{Name: "front", Codec: camsim.H264}}, RTSPLogin: true}
	if err := c.Validate(); err == nil {
		t.Fatal("accepted a login without a username")
	}
	c = camsim.Config{Cameras: c.Cameras, Username: "admin", RTSPBasic: true}
	if err := c.Validate(); err == nil {
		t.Fatal("accepted Basic without a login for the streams")
	}
	c.RTSPLogin = true
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.RTSPBoth = true
	if err := c.Validate(); err == nil {
		t.Fatal("accepted Basic alone together with both")
	}
	c = camsim.Config{Cameras: c.Cameras, Username: "admin", RTSPBoth: true}
	if err := c.Validate(); err == nil {
		t.Fatal("accepted both without a login for the streams")
	}
}

// The streams ask for the login with Digest, with Basic alone (#248), or with
// both, as many cameras do (#252).
func TestSimulatorOffersDigestBasicOrBoth(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	for want, c := range map[string]struct{ basic, both bool }{"Digest": {}, "Basic": {basic: true}, "Digest Basic": {both: true}} {
		ports := testports.Get(t, 3)
		sim, err := camsim.New(camsim.Config{
			Host: "127.0.0.1", RTSPPort: ports[0], APIPort: ports[1], ONVIFPort: ports[2],
			Cameras:  []camsim.Camera{{Name: "front", Codec: camsim.H264, FPS: 10, Main: camsim.Resolution{Width: 320, Height: 180}}},
			Username: "admin", Password: "secret", RTSPLogin: true, RTSPBasic: c.basic, RTSPBoth: c.both, WorkDir: t.TempDir(),
		})
		if errors.Is(err, camsim.ErrMissingTool) {
			t.Skipf("skipping: %v", err)
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sim.Stop)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := sim.Start(ctx); err != nil {
			t.Fatal(err)
		}
		offers := header(t, fmt.Sprintf("rtsp://127.0.0.1:%d/front/main", ports[0]), "WWW-Authenticate")
		schemes := make([]string, 0, len(offers))
		for _, o := range offers {
			schemes = append(schemes, strings.Fields(o)[0])
		}
		if got := strings.Join(schemes, " "); got != want {
			t.Fatalf("offers %q, want %q", got, want)
		}
		if got := describe(t, fmt.Sprintf("rtsp://admin:secret@127.0.0.1:%d/front/main", ports[0])); got != base.StatusOK {
			t.Fatalf("%s: DESCRIBE with the login: %d", want, got)
		}
	}
}

// location is where the camera refers a client to that asks for a stream.
func location(t *testing.T, rawURL string) string {
	return strings.Join(header(t, rawURL, "Location"), " ")
}

// header is that of the camera's last answer to a DESCRIBE that has it.
func header(t *testing.T, rawURL, name string) (values base.HeaderValue) {
	t.Helper()
	u, err := base.ParseURL(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	c := gortsplib.Client{Scheme: u.Scheme, Host: u.Host, OnResponse: func(res *base.Response) {
		if v := res.Header[name]; len(v) > 0 {
			values = v
		}
	}}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _, _ = c.Describe(u)
	return values
}

func describe(t *testing.T, rawURL string) base.StatusCode {
	t.Helper()
	u, err := base.ParseURL(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	c := gortsplib.Client{Scheme: u.Scheme, Host: u.Host}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _, err = c.Describe(u)
	var status liberrors.ErrClientBadStatusCode
	if errors.As(err, &status) {
		return status.Code
	}
	if err != nil {
		t.Fatal(err)
	}
	return base.StatusOK
}
