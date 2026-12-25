package pull

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/conn"
	"github.com/bluenviron/gortsplib/v5/pkg/description"

	"github.com/camhive/hive/internal/testports"
)

// The rule under test (ADR-0017, decision 9): a camera's login goes to the
// Camera's own host only, whatever the camera answers.

const otherHost = "127.0.0.2" // another host than the camera's 127.0.0.1, on this computer

var (
	digest = base.HeaderValue{`Digest realm="cam", nonce="0123456789abcdef"`}
	basic  = base.HeaderValue{`Basic realm="cam"`}
)

func TestTheLoginStaysOnTheCameraWhenItRedirectsElsewhere(t *testing.T) {
	for _, status := range []base.StatusCode{base.StatusMovedPermanently, base.StatusFound, base.StatusSeeOther, base.StatusUseProxy} {
		for scheme, challenge := range map[string]base.HeaderValue{"digest": digest, "basic": basic} {
			t.Run(fmt.Sprintf("%d %s", status, scheme), func(t *testing.T) {
				other := startOther(t, challenge)
				cam := startDevice(t, "127.0.0.1", withLogin(challenge, redirect(status, "rtsp://"+other.addr+"/x")))
				startPull(t, "rtsp://admin:pw@"+cam.addr+"/cam", "rtsp://127.0.0.1:1/unused")

				cam.waitDescribes(t, 6) // each session asks twice, without the login and with it: three sessions
				other.sawNothing(t)
			})
		}
	}
}

func TestNoFormOfAnAddressLeadsAwayFromTheCamera(t *testing.T) {
	for name, location := range map[string]string{
		"the camera as the login":  "rtsp://127.0.0.1@%s/x",
		"with a login of its own":  "rtsp://guest:guest@%s/x",
		"with TLS":                 "rtsps://%s/x",
		"an IPv4 address in IPv6":  "rtsp://[::ffff:" + otherHost + "]:%[2]s/x",
		"the camera in the path":   "rtsp://%s/127.0.0.1/x",
		"in capitals":              "RTSP://%s/x",
		"with spaces around it":    " rtsp://%s/x ",
		"the camera as a fragment": "rtsp://%s/#@127.0.0.1/x",
	} {
		t.Run(name, func(t *testing.T) {
			other := startOther(t, basic)
			_, port, _ := net.SplitHostPort(other.addr)
			if strings.Contains(location, "%[2]s") {
				location = fmt.Sprintf(strings.Replace(location, "%[2]s", "%s", 1), port)
			} else {
				location = fmt.Sprintf(location, other.addr)
			}
			cam := startDevice(t, "127.0.0.1", withLogin(basic, redirect(base.StatusFound, location)))
			startPull(t, "rtsp://admin:pw@"+cam.addr+"/cam", "rtsp://127.0.0.1:1/unused")

			cam.waitDescribes(t, 4)
			other.sawNothing(t)
		})
	}
}

// The client describes the stream again when it changes from UDP to TCP: a
// camera can answer that second question with a redirect.
func TestTheLoginStaysOnTheCameraWhenItRedirectsLater(t *testing.T) {
	other := startOther(t, basic)
	cam := startDevice(t, "127.0.0.1", withLogin(basic, redirectsLater("rtsp://"+other.addr+"/x")))
	startPull(t, "rtsp://admin:pw@"+cam.addr+"/cam", "rtsp://127.0.0.1:1/unused")

	cam.waitDescribes(t, 6)
	if cam.count(base.Setup) == 0 {
		t.Fatal("the camera saw no SETUP: the redirect was not the second answer")
	}
	other.sawNothing(t)
}

// Each guard holds without the other, so that an update of the library that
// gets around one of them still leads to no other host.
func TestEachGuardAloneKeepsAwayFromAnotherHost(t *testing.T) {
	guards := map[string]func(*cameraHost, *gortsplib.Client){
		"the answer":     func(h *cameraHost, c *gortsplib.Client) { c.OnResponse = h.answer },
		"the connection": func(h *cameraHost, c *gortsplib.Client) { c.DialContext = h.dial },
	}
	answers := map[string]func(string) func(*base.Request) *base.Response{
		"at once": func(to string) func(*base.Request) *base.Response { return redirect(base.StatusFound, to) },
		"later":   redirectsLater,
	}
	for guard, set := range guards {
		for when, answer := range answers {
			for _, scheme := range []string{"rtsp", "rtsps"} {
				t.Run(guard+", "+when+", "+scheme, func(t *testing.T) {
					other := startOther(t, basic)
					cam := startDevice(t, "127.0.0.1", withLogin(basic, answer(scheme+"://"+other.addr+"/x")))
					src, err := base.ParseURL("rtsp://admin:pw@" + cam.addr + "/cam")
					if err != nil {
						t.Fatal(err)
					}
					c := &gortsplib.Client{Scheme: src.Scheme, Host: src.Host, ReadTimeout: time.Second}
					set(newCameraHost(src), c)
					if err := c.Start(); err != nil {
						t.Fatal(err)
					}
					defer c.Close()
					if _, err := setup(c, src, false); reasonOf(err, false) != Redirect {
						t.Errorf("ended with %v, want the reason %s", err, Redirect)
					}
					if when == "later" && cam.count(base.Setup) == 0 {
						t.Error("the camera saw no SETUP: the redirect was not the second answer")
					}
					other.sawNothing(t)
				})
			}
		}
	}
}

// The Camera's name is looked up once in a session: a DNS answer that changes
// between two connections does not send the login elsewhere. The next session
// looks again.
func TestAChangedDNSAnswerDoesNotMoveASession(t *testing.T) {
	src, _ := base.ParseURL("rtsp://admin:pw@cam.test/x")
	other := startOther(t, basic)
	cam := startDevice(t, "127.0.0.1", func(*base.Request) *base.Response { return &base.Response{StatusCode: base.StatusNotFound} })
	var asked []string
	answer := cam.addr
	h := newCameraHost(src)
	direct := h.connect
	h.connect = func(ctx context.Context, network, addr string) (net.Conn, error) {
		asked = append(asked, addr)
		return direct(ctx, network, strings.Replace(addr, "cam.test:554", answer, 1))
	}
	dial := func() {
		t.Helper()
		_, port, _ := net.SplitHostPort(cam.addr)
		for _, addr := range []string{"cam.test:554", "CAM.test:" + port, "127.0.0.1:" + port} {
			c, err := h.dial(context.Background(), "tcp", addr)
			if err != nil {
				t.Fatalf("%s: %v", addr, err)
			}
			_ = c.Close()
			answer = other.addr
		}
	}
	dial()
	if want := []string{"cam.test:554", cam.addr, cam.addr}; !slices.Equal(asked, want) {
		t.Fatalf("connected to %q, want %q", asked, want)
	}
	other.sawNothing(t)
	if _, err := h.dial(context.Background(), "tcp", other.addr); !errors.Is(err, errRedirected) {
		t.Fatalf("the name's new address, as the camera's word: %v, want it refused", err)
	}
}

// Where a camera may refer the Hive to, and what of it is kept.
func TestWithinTheCamera(t *testing.T) {
	for name, tc := range map[string]struct{ from, given, want string }{
		"another port and path":     {"rtsp://cam.test/a", "rtsp://cam.test:8554/b/%2F?c=1&d", "rtsp://cam.test:8554/b/%2F?c=1&d"},
		"the name in other letters": {"rtsp://cam.test/a", "rtsp://CAM.Test/b", "rtsp://CAM.Test/b"},
		"the connected address":     {"rtsp://cam.test/a", "rtsp://192.0.2.7/b", "rtsp://192.0.2.7/b"},
		"IPv6":                      {"rtsp://[2001:db8::7]/a", "rtsp://[2001:db8::7]:8554/b", "rtsp://[2001:db8::7]:8554/b"},
		"to TLS":                    {"rtsp://cam.test/a", "rtsps://cam.test/b", "rtsps://cam.test/b"},
		"within TLS":                {"rtsps://cam.test/a", "rtsps://cam.test/b", "rtsps://cam.test/b"},
		"a login":                   {"rtsp://cam.test/a", "rtsp://guest:guest@cam.test/b", "rtsp://cam.test/b"},
		"a lone name":               {"rtsp://cam.test/a", "rtsp://guest@cam.test/b", "rtsp://cam.test/b"},
		"away from TLS":             {"rtsps://cam.test/a", "rtsp://cam.test/b", ""},
		"another name":              {"rtsp://cam.test/a", "rtsp://cam.test.example.com/b", ""},
		"another address":           {"rtsp://cam.test/a", "rtsp://192.0.2.70/b", ""},
		"no host":                   {"rtsp://cam.test/a", "rtsp:///b", ""},
		"a path alone":              {"rtsp://cam.test/a", "/b", ""},
		"HTTP":                      {"rtsp://cam.test/a", "http://cam.test/b", ""},
		"nothing":                   {"rtsp://cam.test/a", "", ""},
		"no URL":                    {"rtsp://cam.test/a", "rtsp://cam.test:port/b", ""},
	} {
		t.Run(name, func(t *testing.T) {
			src, err := base.ParseURL(tc.from)
			if err != nil {
				t.Fatal(err)
			}
			h := newCameraHost(src)
			h.ip = "192.0.2.7"
			got := ""
			if u := h.within(tc.given); u != nil {
				got = u.String()
			}
			if got != tc.want {
				t.Fatalf("%s from %s: %q, want %q", tc.given, tc.from, got, tc.want)
			}
		})
	}
}

// No host at all is not the Camera's, also before anything is connected.
func TestNoHostIsNotTheCamera(t *testing.T) {
	src, _ := base.ParseURL("rtsp://cam.test/a")
	h := newCameraHost(src)
	if h.within("rtsp:///b") != nil {
		t.Error("followed to no host")
	}
	for _, addr := range []string{":554", "cam.test"} {
		if _, err := h.dial(context.Background(), "tcp", addr); !errors.Is(err, errRedirected) {
			t.Errorf("dial %q: %v, want it refused", addr, err)
		}
	}
}

// A camera that led the Hive to TLS does not lead it out again, and an answer
// that is no redirect takes none along.
func TestAnswerKeepsOnlyWhatTheHiveFollows(t *testing.T) {
	src, _ := base.ParseURL("rtsp://cam.test/a")
	h := newCameraHost(src)
	for _, step := range []struct {
		code  base.StatusCode
		given base.HeaderValue
		want  string
	}{
		{base.StatusOK, base.HeaderValue{"rtsp://cam.test/b"}, ""},
		{base.StatusBadRequest, base.HeaderValue{"rtsp://cam.test/b"}, ""},
		{base.StatusFound, base.HeaderValue{"rtsp://cam.test/b", "rtsp://other.test/b"}, ""},
		{base.StatusFound, nil, ""},
		{base.StatusFound, base.HeaderValue{"rtsps://cam.test/b"}, "rtsps://cam.test/b"},
		{base.StatusFound, base.HeaderValue{"rtsp://cam.test/b"}, ""},
	} {
		res := &base.Response{StatusCode: step.code, Header: base.Header{"Location": step.given}}
		h.answer(res)
		if got := strings.Join(res.Header["Location"], " "); got != step.want {
			t.Fatalf("%d %q: %q goes on to the library, want %q", step.code, step.given, got, step.want)
		}
	}
	if h.redirects != 1 {
		t.Fatalf("%d redirects counted, want 1", h.redirects)
	}
}

// A camera that ends the video with a word to go elsewhere (REDIRECT, sent by
// itself), and repeats it when asked: the Hive goes nowhere, and the engine
// keeps no stream without a publisher.
func TestARedirectWhilePlayingLeavesNoPublishedStream(t *testing.T) {
	ports := testports.Get(t, 1)
	engine := startTarget(t, ports[0])
	other := startOther(t, basic)
	away := "rtsp://" + other.addr + "/x"
	var mu sync.Mutex
	played := false
	cam := &device{played: func(c *conn.Conn) {
		mu.Lock()
		played = true
		mu.Unlock()
		sendsVideo(c)
		u, _ := base.ParseURL(away)
		_ = c.WriteRequest(&base.Request{Method: "REDIRECT", URL: u, Header: base.Header{"Location": {away}, "CSeq": {"1"}}})
	}}
	cam.start(t, "127.0.0.1", withLogin(basic, func(req *base.Request) *base.Response {
		mu.Lock()
		defer mu.Unlock()
		if req.Method == base.Describe && played {
			return redirect(base.StatusFound, away)(req)
		}
		return plays(req)
	}))
	told := watched(t, Config{Source: "rtsp://admin:pw@" + cam.addr + "/cam", Target: fmt.Sprintf("rtsp://127.0.0.1:%d/front/main", ports[0])})

	if f := next(t, told); f != nil {
		t.Fatalf("told %+v, want video", f)
	}
	for _, want := range []Reason{Unknown, Redirect, Redirect} {
		if f := next(t, told); f == nil || f.Reason != want {
			t.Fatalf("told %+v, want %s", f, want)
		}
	}
	if n := engine.announces(); n != 1 {
		t.Fatalf("%d announces, want 1", n)
	}
	waitFor(t, 5*time.Second, func() bool { return engine.publishers() == 0 }, "the end of the published stream")
	other.sawNothing(t)
}

// A camera may move its stream within itself: another port, another path. It
// may name itself by its address when the owner gave a name.
func TestARedirectWithinTheCameraIsFollowed(t *testing.T) {
	for _, source := range []string{"127.0.0.1", "localhost"} {
		t.Run(source, func(t *testing.T) {
			ports := testports.Get(t, 2)
			startCamera(t, ports[0])
			target := startTarget(t, ports[1])
			door := startDevice(t, "127.0.0.1", withLogin(digest, redirect(base.StatusFound, fmt.Sprintf("rtsp://127.0.0.1:%d/moved", ports[0]))))
			_, port, _ := net.SplitHostPort(door.addr)
			startPull(t, "rtsp://admin:pw@"+net.JoinHostPort(source, port)+"/cam", fmt.Sprintf("rtsp://127.0.0.1:%d/front/main", ports[1]))

			waitFor(t, 5*time.Second, func() bool { return target.packets(description.MediaTypeVideo) > 10 }, "video from the stream's new place")
		})
	}
}

// A login in the camera's redirect is not the owner's: the Hive does not log in
// with it, also when the Camera has none of its own.
func TestALoginInARedirectIsNotUsed(t *testing.T) {
	door := startDevice(t, "127.0.0.1", withLogin(basic, plays)) // the second port
	cam := startDevice(t, "127.0.0.1", redirect(base.StatusFound, "rtsp://guest:guest@"+door.addr+"/x"))
	told := watched(t, Config{Source: "rtsp://" + cam.addr + "/cam", Target: "rtsp://127.0.0.1:1/unused"})

	if f := next(t, told); f == nil || f.Reason != LoginRefused {
		t.Fatalf("told %+v, want %s", f, LoginRefused)
	}
	if door.count(base.Describe) == 0 {
		t.Fatal("the redirect was not followed")
	}
	if a := door.logins(); len(a) != 0 {
		t.Fatalf("the camera's own login was used: %q", a)
	}
}

// The bound of dial holds without the one of answer, should the library ever
// get around that.
func TestTheConnectionAloneEndsACircle(t *testing.T) {
	var cam *device
	ready := make(chan struct{})
	cam = startDevice(t, "127.0.0.1", func(req *base.Request) *base.Response {
		<-ready
		return redirect(base.StatusFound, "rtsp://"+cam.addr+"/again")(req)
	})
	close(ready)
	src, err := base.ParseURL("rtsp://admin:pw@" + cam.addr + "/cam")
	if err != nil {
		t.Fatal(err)
	}
	c := &gortsplib.Client{Scheme: src.Scheme, Host: src.Host, DialContext: newCameraHost(src).dial}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ended := make(chan error, 1)
	go func() { _, err := setup(c, src, false); ended <- err }()
	select {
	case err := <-ended:
		if reasonOf(err, false) != Redirect {
			t.Fatalf("ended with %v, want the reason %s", err, Redirect)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the session goes on for ever")
	}
	if n := cam.count(base.Describe); n != 10 {
		t.Fatalf("%d DESCRIBE, want one on each of 10 connections", n)
	}
}

// A camera that refers the Hive to itself again and again must not hold the
// session for ever: the pull gives up and waits, as after any failure.
func TestACameraThatRedirectsInACircleEndsTheSession(t *testing.T) {
	var cam *device
	ready := make(chan struct{})
	cam = startDevice(t, "127.0.0.1", func(req *base.Request) *base.Response {
		<-ready
		return redirect(base.StatusFound, "rtsp://"+cam.addr+"/again")(req)
	})
	close(ready)
	told := watched(t, Config{Source: "rtsp://admin:pw@" + cam.addr + "/cam", Target: "rtsp://127.0.0.1:1/unused", MaxBackoff: time.Minute})

	if f := next(t, told); f == nil || f.Reason != Redirect {
		t.Fatalf("told %+v, want %s", f, Redirect)
	}
	if n := cam.count(base.Describe); n != 6 {
		t.Fatalf("%d DESCRIBE in one session, want the first and 5 redirects", n)
	}
}

// startPull runs the pull until the test ends. No login may be in its log,
// whatever the camera answered.
func startPull(t *testing.T, source, target string) {
	t.Helper()
	log := &lockedBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, Config{Source: source, Target: target, MinBackoff: 20 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
			Logger: slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		if s := log.String(); strings.Contains(s, "admin:pw") || strings.Contains(s, "guest:guest") {
			t.Errorf("a login is in the log:\n%s", s)
		}
	})
}

// device answers RTSP requests one by one, as the test says; a server library
// would not give the answers of a camera that means harm.
type device struct {
	addr   string
	played func(*conn.Conn) // when set, sends what follows a PLAY

	mu       sync.Mutex
	accepted int
	requests []*base.Request
}

func startDevice(t *testing.T, host string, answer func(*base.Request) *base.Response) *device {
	t.Helper()
	d := &device{}
	d.start(t, host, answer)
	return d
}

func (d *device) start(t *testing.T, host string, answer func(*base.Request) *base.Response) {
	t.Helper()
	lc := net.ListenConfig{}
	ln, err := lc.Listen(context.Background(), "tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatal(err)
	}
	d.addr = ln.Addr().String()
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			d.mu.Lock()
			d.accepted++
			d.mu.Unlock()
			stop := context.AfterFunc(ctx, func() { _ = c.Close() })
			wg.Go(func() {
				defer stop()
				defer func() { _ = c.Close() }()
				d.serve(c, answer)
			})
		}
	})
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		wg.Wait()
	})
}

func (d *device) serve(c net.Conn, answer func(*base.Request) *base.Response) {
	rtsp := conn.NewConn(bufio.NewReader(c), c)
	for {
		req, err := rtsp.ReadRequest()
		if err != nil {
			return
		}
		d.mu.Lock()
		d.requests = append(d.requests, req)
		d.mu.Unlock()
		res := &base.Response{StatusCode: base.StatusOK, Header: base.Header{"Public": {"DESCRIBE, SETUP, PLAY"}}}
		if req.Method != base.Options && req.Method != base.Teardown {
			res = answer(req)
		}
		if res.Header == nil {
			res.Header = base.Header{}
		}
		res.Header["CSeq"] = req.Header["CSeq"]
		if rtsp.WriteResponse(res) != nil {
			return
		}
		if req.Method == base.Play && d.played != nil {
			d.played(rtsp)
		}
	}
}

// startOther is the host a camera refers the Hive to. It asks for the login.
func startOther(t *testing.T, challenge base.HeaderValue) *device {
	t.Helper()
	return startDevice(t, otherHost, withLogin(challenge, func(*base.Request) *base.Response {
		return &base.Response{StatusCode: base.StatusNotFound}
	}))
}

func withLogin(challenge base.HeaderValue, next func(*base.Request) *base.Response) func(*base.Request) *base.Response {
	return func(req *base.Request) *base.Response {
		if len(req.Header["Authorization"]) == 0 {
			return &base.Response{StatusCode: base.StatusUnauthorized, Header: base.Header{"WWW-Authenticate": challenge}}
		}
		return next(req)
	}
}

func redirect(status base.StatusCode, location string) func(*base.Request) *base.Response {
	return func(*base.Request) *base.Response {
		return &base.Response{StatusCode: status, Header: base.Header{"Location": {location}}}
	}
}

// plays answers as a camera with one H.264 media that sends over TCP only,
// also when the client asked for UDP.
func plays(req *base.Request) *base.Response {
	if req.Method == base.Describe {
		return &base.Response{StatusCode: base.StatusOK, Header: base.Header{"Content-Type": {"application/sdp"}}, Body: []byte(
			"v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 0.0.0.0\r\nt=0 0\r\nm=video 0 RTP/AVP 96\r\na=rtpmap:96 H264/90000\r\na=fmtp:96 packetization-mode=1\r\na=control:v\r\n")}
	}
	if req.Method == base.Setup {
		return &base.Response{StatusCode: base.StatusOK, Header: base.Header{"Session": {"1"}, "Transport": {"RTP/AVP/TCP;unicast;interleaved=0-1"}}}
	}
	return &base.Response{StatusCode: base.StatusOK, Header: base.Header{"Session": {"1"}}}
}

// redirectsLater is a camera that plays, until it is asked for a description
// again.
func redirectsLater(location string) func(*base.Request) *base.Response {
	var mu sync.Mutex
	described := false
	return func(req *base.Request) *base.Response {
		mu.Lock()
		defer mu.Unlock()
		if req.Method == base.Describe && described {
			return redirect(base.StatusFound, location)(req)
		}
		described = true
		return plays(req)
	}
}

func (d *device) count(m base.Method) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, r := range d.requests {
		if r.Method == m {
			n++
		}
	}
	return n
}

// logins are the Authorization headers that came.
func (d *device) logins() (all []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, r := range d.requests {
		all = append(all, r.Header["Authorization"]...)
	}
	return all
}

func (d *device) waitDescribes(t *testing.T, n int) {
	t.Helper()
	waitFor(t, 5*time.Second, func() bool { return d.count(base.Describe) >= n }, fmt.Sprintf("%d DESCRIBE at the camera", n))
}

// sawNothing fails when anybody so much as connected.
func (d *device) sawNothing(t *testing.T) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.accepted == 0 {
		return
	}
	t.Errorf("the other host got %d connections, want none", d.accepted)
	for _, r := range d.requests {
		if a := r.Header["Authorization"]; len(a) > 0 {
			t.Fatalf("and the login: %s %s", r.Method, a[0])
		}
	}
}
