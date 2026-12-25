package onvif_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/camhive/hive/internal/camsim"
	"github.com/camhive/hive/internal/onvif"
)

// shooter is a camera whose GetSnapshotUri answers uri and whose /snap
// pictures come from serve.
type shooter struct {
	*httptest.Server
	mu    sync.Mutex
	uri   string
	seen  []string // the requests for pictures: path and kind of login
	asked int      // how often it was asked for the URL
}

func newShooter(t *testing.T, uri string, serve http.HandlerFunc) *shooter {
	t.Helper()
	s := &shooter{uri: uri}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		if !bytes.Contains(body, []byte("GetSnapshotUri")) {
			h, _ := camsim.ONVIFHandler(camsim.Config{Cameras: []camsim.Camera{{Name: "front"}}})
			r.Body = io.NopCloser(bytes.NewReader(body))
			h.ServeHTTP(w, r)
			return
		}
		s.asked++
		if !bytes.Contains(body, []byte("<trt:ProfileToken>sub&amp;1</trt:ProfileToken>")) {
			t.Errorf("asked for another profile: %s", body)
		}
		fmt.Fprintf(w, `<e:Envelope xmlns:e="http://www.w3.org/2003/05/soap-envelope"><e:Body><GetSnapshotUriResponse><MediaUri><Uri> %s </Uri>%s</MediaUri></GetSnapshotUriResponse></e:Body></e:Envelope>`,
			strings.ReplaceAll(strings.TrimPrefix(s.uri, "once "), "&", "&amp;"), map[bool]string{true: "<InvalidAfterConnect>true</InvalidAfterConnect>"}[strings.HasPrefix(s.uri, "once ")])
	})
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		kind, _, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		s.mu.Lock()
		s.seen = append(s.seen, strings.TrimSpace(r.URL.RequestURI()+" "+kind))
		s.mu.Unlock()
		serve(w, r)
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func (s *shooter) snapshots() *onvif.Snapshots {
	return onvif.NewSnapshots(s.URL+"/onvif/device_service", onvif.Credentials{Username: "admin", Password: "secret"}, "sub&1", mayBasic)
}

func (s *shooter) want(t *testing.T, seen ...string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.Join(s.seen, ", ") != strings.Join(seen, ", ") {
		t.Errorf("the camera saw %q, want %q", s.seen, seen)
	}
}

func mayBasic() bool { return false }

func picture(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "\xff\xd8 picture") }

// own is a URL on the shooter's own port; the host is not used.
func (s *shooter) own(path string) string { return s.URL + path }

func fetch(t *testing.T, s *onvif.Snapshots) (string, error) {
	t.Helper()
	raw, err := s.Fetch(ctx(t))
	if err != nil {
		for _, secret := range []string{"admin", "secret", "token=", "?"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("the error tells %q: %v", secret, err)
			}
		}
	}
	return string(raw), err
}

func TestSnapshotsWithDigest(t *testing.T) {
	cfg := camsim.Config{Username: "admin", Password: "secret", Cameras: []camsim.Camera{{Name: "front", Snapshot: true}}}
	asked := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			asked++
		}
		cfg.SnapshotURI = srv.URL + "/onvif/snapshot/prof_front_sub?token=1"
		h, _ := camsim.ONVIFHandler(cfg)
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	s := onvif.NewSnapshots(srv.URL+"/onvif/device_service", onvif.Credentials{Username: "admin", Password: "secret"}, "prof_front_sub", mayBasic)
	for range 3 {
		if got, err := fetch(t, s); err != nil || !strings.HasPrefix(got, "\xff\xd8") {
			t.Fatalf("%.10q, %v", got, err)
		}
	}
	if asked != 4 {
		t.Errorf("%d requests for 3 pictures, want one more for the login", asked)
	}
	wrong := onvif.NewSnapshots(srv.URL+"/onvif/device_service", onvif.Credentials{Username: "admin", Password: "other"}, "prof_front_sub", mayBasic)
	if _, err := fetch(t, wrong); !errors.Is(err, onvif.ErrUnauthorized) {
		t.Errorf("a wrong password: %v", err)
	}
}

// The login goes out only when the camera asks, in clear only when it takes
// nothing else, and a refused one is not tried twice: cameras lock accounts.
func TestSnapshotLogins(t *testing.T) {
	ask := func(challenge string, accept bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if accept && r.Header.Get("Authorization") != "" {
				picture(w, r)
				return
			}
			w.Header().Set("WWW-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
		}
	}
	for name, c := range map[string]struct {
		serve http.HandlerFunc
		fails bool
		seen  []string
	}{
		"none asked":     {picture, false, []string{"/snap"}},
		"basic":          {ask(`Basic realm="cam"`, true), false, []string{"/snap", "/snap Basic"}},
		"digest first":   {ask(`Basic realm="cam", Digest realm="cam", nonce="n"`, true), false, []string{"/snap", "/snap Digest"}},
		"refused":        {ask(`Digest realm="cam", nonce="n"`, false), true, []string{"/snap", "/snap Digest"}},
		"not understood": {ask(`Negotiate`, false), true, []string{"/snap"}},
	} {
		t.Run(name, func(t *testing.T) {
			cam := newShooter(t, "", c.serve)
			cam.uri = cam.own("/snap")
			if _, err := fetch(t, cam.snapshots()); errors.Is(err, onvif.ErrUnauthorized) != c.fails || !c.fails && err != nil {
				t.Errorf("err = %v", err)
			}
			cam.want(t, c.seen...)
		})
	}
	t.Run("a camera without a login", func(t *testing.T) {
		cam := newShooter(t, "", ask(`Basic realm="cam"`, true))
		cam.uri = cam.own("/snap")
		if _, err := fetch(t, onvif.NewSnapshots(cam.URL+"/onvif/device_service", onvif.Credentials{}, "sub&1", mayBasic)); !errors.Is(err, onvif.ErrUnauthorized) {
			t.Errorf("err = %v", err)
		}
		cam.want(t, "/snap")
	})
}

// ADR-0017, decision 10: a camera that has taken its login with Digest gets no
// password in clear for a picture either, also when it did before; and one that
// has learned Digest meanwhile gives pictures at once.
func TestSnapshotsWithoutBasic(t *testing.T) {
	var challenge atomic.Value
	challenge.Store(`Basic realm="cam"`)
	cam := newShooter(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			picture(w, r)
			return
		}
		w.Header().Set("WWW-Authenticate", challenge.Load().(string))
		w.WriteHeader(http.StatusUnauthorized)
	})
	cam.uri = cam.own("/snap")
	digest := false
	s := onvif.NewSnapshots(cam.URL+"/onvif/device_service", onvif.Credentials{Username: "admin", Password: "secret"}, "sub&1", func() bool { return digest })
	if _, err := fetch(t, s); err != nil {
		t.Fatal(err)
	}
	cam.want(t, "/snap", "/snap Basic")
	digest = true
	for range 2 {
		if _, err := fetch(t, s); !errors.Is(err, onvif.ErrSnapshotBasic) || errors.Is(err, onvif.ErrUnauthorized) {
			t.Fatalf("err = %v, want %v", err, onvif.ErrSnapshotBasic)
		}
	}
	cam.want(t, "/snap", "/snap Basic", "/snap", "/snap")
	challenge.Store(`Basic realm="cam", Digest realm="cam", nonce="n"`)
	if _, err := fetch(t, s); err != nil {
		t.Fatal(err)
	}
	cam.want(t, "/snap", "/snap Basic", "/snap", "/snap", "/snap", "/snap Digest")
}

// ONVIF calls answer no HTTP challenge: the login goes only as a WS-Security
// digest in the message (ADR-0017, decision 10).
func TestONVIFCallsNeverAnswerBasic(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		body, _ := io.ReadAll(r.Body)
		if a := r.Header.Get("Authorization"); a != "" || bytes.Contains(body, []byte("secret")) || bytes.Contains(body, []byte("YWRtaW46c2VjcmV0")) || !bytes.Contains(body, []byte("#PasswordDigest")) {
			t.Errorf("sent %q and\n%s", a, body)
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="cam"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	c := onvif.NewClient(srv.URL+"/onvif/device_service", onvif.Credentials{Username: "admin", Password: "secret"})
	if _, err := c.DeviceInformation(ctx(t)); err == nil {
		t.Error("DeviceInformation: no error")
	}
	if _, err := c.Profiles(ctx(t)); err == nil {
		t.Error("Profiles: no error")
	}
	if requests == 0 {
		t.Error("the camera was not asked")
	}
}

// Cameras lock an account after a few wrong logins, so each picture asked for
// costs at most one, however often the camera refuses.
func TestARefusedLoginIsSentOncePerPicture(t *testing.T) {
	cam := newShooter(t, "", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Digest realm="cam", qop="auth", nonce="n"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	cam.uri = cam.own("/snap")
	s := cam.snapshots()
	for range 3 {
		if _, err := fetch(t, s); !errors.Is(err, onvif.ErrUnauthorized) {
			t.Errorf("err = %v", err)
		}
	}
	cam.want(t, "/snap", "/snap Digest", "/snap", "/snap Digest", "/snap", "/snap Digest")
}

// A new nonce is not a wrong password.
func TestAnExpiredNonceIsRenewed(t *testing.T) {
	nonce := "one"
	cam := newShooter(t, "", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Authorization"), `nonce="`+nonce+`"`) {
			picture(w, r)
			return
		}
		w.Header().Set("WWW-Authenticate", `Digest realm="cam", qop="auth", nonce="`+nonce+`"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	cam.uri = cam.own("/snap")
	s := cam.snapshots()
	for _, nonce = range []string{"one", "two"} {
		if _, err := fetch(t, s); err != nil {
			t.Fatalf("nonce %s: %v", nonce, err)
		}
	}
	cam.want(t, "/snap", "/snap Digest", "/snap Digest", "/snap Digest")
}

// ADR-0025, decision 2: nothing the camera says makes the Hive ask another
// host.
func TestSnapshotsNeverLeaveTheCamera(t *testing.T) {
	other := newShooter(t, "", picture)
	t.Run("another host on the camera's port", func(t *testing.T) {
		cam := newShooter(t, "", picture)
		_, port, _ := strings.Cut(strings.TrimPrefix(cam.URL, "http://"), ":")
		cam.uri = "http://router.example:" + port + "/snap?token=1"
		if got, err := fetch(t, cam.snapshots()); err != nil || got == "" {
			t.Errorf("%q, %v", got, err)
		}
		cam.want(t, "/snap?token=1")
	})
	t.Run("another port", func(t *testing.T) {
		cam := newShooter(t, other.own("/snap?token=1"), picture)
		if _, err := fetch(t, cam.snapshots()); !errors.Is(err, onvif.ErrSnapshotAddress) {
			t.Errorf("err = %v", err)
		}
		cam.want(t)
	})
	t.Run("a redirect", func(t *testing.T) {
		cam := newShooter(t, "", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.own("/snap?token=1"), http.StatusFound)
		})
		cam.uri = cam.own("/snap")
		if _, err := fetch(t, cam.snapshots()); !errors.Is(err, onvif.ErrRedirect) || errors.Is(err, onvif.ErrSnapshotAddress) {
			t.Errorf("err = %v", err)
		}
		cam.want(t, "/snap")
	})
	other.want(t)
}

func TestSnapshotsAreBounded(t *testing.T) {
	block := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	for name, c := range map[string]struct {
		serve http.HandlerFunc
		want  error
	}{
		"said to be too large": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprint(onvif.MaxSnapshot+1))
			picture(w, r)
			w.(http.Flusher).Flush()
			block(w, r)
		}, onvif.ErrSnapshotSize},
		"endless": {func(w http.ResponseWriter, _ *http.Request) {
			for _, err := w.Write([]byte("\xff\xd8")); err == nil; _, err = w.Write(make([]byte, 64<<10)) {
			}
		}, onvif.ErrSnapshotSize},
		"never answers":       {block, onvif.ErrSnapshotSlow},
		"stops in the middle": {func(w http.ResponseWriter, r *http.Request) { picture(w, r); w.(http.Flusher).Flush(); block(w, r) }, onvif.ErrSnapshotSlow},
	} {
		t.Run(name, func(t *testing.T) {
			cam := newShooter(t, "", c.serve)
			cam.uri = cam.own("/snap")
			began := time.Now()
			if _, err := fetch(t, cam.snapshots().Within(300*time.Millisecond)); !errors.Is(err, c.want) {
				t.Errorf("err = %v, want %v", err, c.want)
			}
			if d := time.Since(began); d > 5*time.Second {
				t.Errorf("it took %v", d)
			}
		})
	}
	t.Run("the largest", func(t *testing.T) {
		cam := newShooter(t, "", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, onvif.MaxSnapshot)) })
		cam.uri = cam.own("/snap")
		if got, err := fetch(t, cam.snapshots()); err != nil || len(got) != onvif.MaxSnapshot {
			t.Errorf("%d bytes, %v", len(got), err)
		}
	})
	t.Run("cut off", func(t *testing.T) {
		cam := newShooter(t, "", func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Content-Length", "100"); picture(w, r) })
		cam.uri = cam.own("/snap")
		if got, err := fetch(t, cam.snapshots()); err == nil {
			t.Errorf("%q passes for a whole picture", got)
		}
	})
}

// A URL is kept while it works: asked for once, again when the camera says it
// serves one connection, and at once when it does not serve any longer.
func TestTheSnapshotURLIsKeptWhileItWorks(t *testing.T) {
	good := "/a?token=1"
	cam := newShooter(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != good {
			http.Error(w, "gone", http.StatusNotFound)
			return
		}
		picture(w, r)
	})
	cam.uri = cam.own(good)
	s := cam.snapshots()
	for range 2 {
		if _, err := fetch(t, s); err != nil {
			t.Fatal(err)
		}
	}
	if cam.asked != 1 {
		t.Errorf("asked %d times for a URL that works", cam.asked)
	}
	good = "/b?token=2"
	cam.uri = cam.own(good)
	if _, err := fetch(t, s); err != nil || cam.asked != 2 {
		t.Errorf("after the camera changed it: %v, asked %d times", err, cam.asked)
	}
	good = "/nowhere"
	if _, err := fetch(t, s); !errors.Is(err, onvif.ErrNoSnapshot) || cam.asked != 3 {
		t.Errorf("a fresh URL that leads nowhere: %v, asked %d times", err, cam.asked)
	}
	good, cam.uri = "/c", "once "+cam.own("/c")
	for range 2 {
		if _, err := fetch(t, s); err != nil {
			t.Fatal(err)
		}
	}
	if cam.asked != 5 {
		t.Errorf("asked %d times, want 5: a URL for one connection serves one", cam.asked)
	}
}

// The connection is kept from one picture to the next, and Close ends it.
func TestCloseEndsTheConnection(t *testing.T) {
	cam := newShooter(t, "", picture)
	states := make(chan http.ConnState, 100)
	srv := httptest.NewUnstartedServer(cam.Config.Handler)
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew || s == http.StateClosed {
			states <- s
		}
	}
	srv.Start()
	defer srv.Close()
	cam.uri = srv.URL + "/snap"
	s := onvif.NewSnapshots(srv.URL+"/onvif/device_service", onvif.Credentials{}, "sub&1", mayBasic)
	for range 2 {
		if _, err := fetch(t, s); err != nil {
			t.Fatal(err)
		}
	}
	if first := <-states; first != http.StateNew || len(states) != 0 {
		t.Fatalf("%v and %d more changes, want one connection for all", first, len(states))
	}
	s.Close()
	select {
	case got := <-states:
		if got != http.StateClosed {
			t.Errorf("%v, want it closed", got)
		}
	case <-time.After(5 * time.Second): // it would go by itself after 10
		t.Error("the connection is still open")
	}
}

func TestCamerasWithoutASnapshot(t *testing.T) {
	h, _ := camsim.ONVIFHandler(camsim.Config{Cameras: []camsim.Camera{{Name: "front"}}})
	srv := httptest.NewServer(h)
	defer srv.Close()
	if _, err := fetch(t, onvif.NewSnapshots(srv.URL+"/onvif/device_service", onvif.Credentials{}, "prof_front_sub", mayBasic)); !errors.Is(err, onvif.ErrNoSnapshot) {
		t.Errorf("the camera does not know the call: %v", err)
	}
	if _, err := fetch(t, newShooter(t, "", picture).snapshots()); !errors.Is(err, onvif.ErrNoSnapshot) {
		t.Errorf("an empty URL: %v", err)
	}
	busy := newShooter(t, "", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
	busy.uri = busy.own("/snap?token=1")
	if _, err := fetch(t, busy.snapshots()); err == nil || errors.Is(err, onvif.ErrNoSnapshot) {
		t.Errorf("a busy camera has a snapshot: %v", err)
	}
	closed := newShooter(t, "", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	closed.uri = closed.own("/snap?token=1")
	if _, err := fetch(t, closed.snapshots()); !errors.Is(err, onvif.ErrUnauthorized) || closed.asked != 1 {
		t.Errorf("a user who may not see pictures: %v after %d questions, want one and ErrUnauthorized", err, closed.asked)
	}
	srv.Close()
	if _, err := fetch(t, onvif.NewSnapshots(srv.URL+"/onvif/device_service", onvif.Credentials{}, "p", mayBasic)); err == nil || errors.Is(err, onvif.ErrNoSnapshot) {
		t.Errorf("a camera that is off: %v", err)
	}
}
