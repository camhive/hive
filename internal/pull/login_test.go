package pull

import (
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/conn"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"

	"github.com/camhive/hive/internal/testports"
)

// The rule under test (ADR-0017, decision 10): a camera that has taken the
// Camera's login with Digest never gets it in clear again.

// memory is what a test's Hive remembers of the camera.
type memory struct {
	mu      sync.Mutex
	digest  bool
	times   int
	err     error
	inClear []bool // what OnLogin was told, without repeats
}

func (m *memory) login() (Login, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Login{Digest: m.digest, Remember: func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.digest = true
		m.times++
	}}, m.err
}

func (m *memory) told(inClear bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n := len(m.inClear); n == 0 || m.inClear[n-1] != inClear {
		m.inClear = append(m.inClear, inClear)
	}
}

func (m *memory) want(t *testing.T, digest bool, times int, inClear ...bool) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.digest != digest || m.times != times || fmt.Sprint(m.inClear) != fmt.Sprint(inClear) {
		t.Errorf("remembered Digest %v (%d times), told in clear %v; want %v (%d), %v", m.digest, m.times, m.inClear, digest, times, inClear)
	}
}

func (m *memory) watch(t *testing.T, source, target string) <-chan *Failure {
	t.Helper()
	return watched(t, Config{Source: source, Target: target, Login: m.login, OnLogin: m.told})
}

// noPassword fails when any request has the password in it, plain or in the
// form of Basic.
func (d *device) noPassword(t *testing.T) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, r := range d.requests {
		s := fmt.Sprint(r.URL, r.Header, string(r.Body))
		if strings.Contains(s, ":pw") || strings.Contains(s, base64.StdEncoding.EncodeToString([]byte("admin:pw"))) || strings.Contains(s, "Basic") {
			t.Fatalf("the password went out: %s", s)
		}
	}
}

// basicOnly are the ways in which a camera offers nothing but Basic.
var basicOnly = map[string]base.HeaderValue{
	"basic":                       basic,
	"twice":                       {basic[0], `Basic realm="other"`},
	"beside what nobody speaks":   {"Negotiate", basic[0], `Digest realm="cam", nonce="n", algorithm=SHA-512-256`},
	"beside a Digest without one": {basic[0], `Digest realm="cam"`},
}

func TestACameraThatDidDigestGetsNoBasic(t *testing.T) {
	for name, challenge := range basicOnly {
		door := func(t *testing.T) *device { return startDevice(t, "127.0.0.1", withLogin(challenge, plays)) }
		for where, start := range map[string]func(t *testing.T) (cam, last *device){
			"at once": func(t *testing.T) (*device, *device) { d := door(t); return d, d },
			"after a redirect within the host": func(t *testing.T) (*device, *device) {
				last := door(t)
				return startDevice(t, "127.0.0.1", redirect(base.StatusFound, "rtsp://"+last.addr+"/x")), last
			},
		} {
			t.Run(name+" "+where, func(t *testing.T) {
				cam, last := start(t)
				m := &memory{digest: true}
				told := m.watch(t, "rtsp://admin:pw@"+cam.addr+"/cam", "rtsp://127.0.0.1:1/unused")
				for range 3 { // the retries are no way around it
					if f := next(t, told); f == nil || f.Reason != LoginDowngrade {
						t.Fatalf("told %+v, want %s", f, LoginDowngrade)
					}
				}
				if last.count(base.Describe) < 3 {
					t.Fatalf("%d DESCRIBE, want one in each of three sessions", last.count(base.Describe))
				}
				cam.noPassword(t)
				last.noPassword(t)
				if l := last.logins(); len(l) != 0 {
					t.Fatalf("a login went out: %q", l)
				}
				m.want(t, true, 0)
			})
		}
	}
}

// The camera takes Digest, and when the client describes the stream again
// (from UDP to TCP) it wants Basic. The session's own Digest login counts,
// whether or not anything was remembered before.
func TestBasicLaterInTheSessionIsRefused(t *testing.T) {
	for _, before := range []bool{false, true} {
		t.Run(fmt.Sprintf("remembered before: %v", before), func(t *testing.T) {
			var mu sync.Mutex
			described := false
			cam := startDevice(t, "127.0.0.1", func(req *base.Request) *base.Response {
				mu.Lock()
				defer mu.Unlock()
				if req.Method != base.Describe {
					return plays(req)
				}
				challenge := digest
				if described {
					challenge = basic
				}
				res := withLogin(challenge, plays)(req)
				described = described || res.StatusCode == base.StatusOK
				return res
			})
			m := &memory{digest: before}
			told := m.watch(t, "rtsp://admin:pw@"+cam.addr+"/cam", "rtsp://127.0.0.1:1/unused")

			if f := next(t, told); f == nil || f.Reason != LoginDowngrade {
				t.Fatalf("told %+v, want %s", f, LoginDowngrade)
			}
			if cam.count(base.Setup) == 0 {
				t.Fatal("the camera saw no SETUP: Basic was not the second challenge")
			}
			cam.noPassword(t)
			times := 1
			if before {
				times = 0
			}
			m.want(t, true, times, false)
		})
	}
}

// A camera that has only ever offered Basic goes on, and the Hive says that
// the login travels in clear.
func TestACameraWithBasicAloneIsPulledWithAWarning(t *testing.T) {
	for name, challenge := range basicOnly {
		t.Run(name, func(t *testing.T) {
			ports := testports.Get(t, 1)
			target := startTarget(t, ports[0])
			cam := playing(t, withLogin(challenge, plays))
			m := &memory{}
			told := m.watch(t, "rtsp://admin:pw@"+cam.addr+"/cam", fmt.Sprintf("rtsp://127.0.0.1:%d/front/main", ports[0]))

			if f := next(t, told); f != nil {
				t.Fatalf("told %+v, want video", f)
			}
			waitFor(t, 5*time.Second, func() bool { return target.packets(description.MediaTypeVideo) > 0 }, "video")
			if l := cam.logins(); len(l) == 0 || l[0] != "Basic YWRtaW46cHc=" {
				t.Fatalf("logins %q, want Basic", l)
			}
			m.want(t, false, 0, true)
		})
	}
}

// A camera that wants no login gets none, and there is nothing to warn of.
func TestACameraWithoutALoginIsNotToldInClear(t *testing.T) {
	cam := playing(t, plays)
	m := &memory{}
	m.watch(t, "rtsp://admin:pw@"+cam.addr+"/cam", "rtsp://127.0.0.1:1/unused")
	waitFor(t, 5*time.Second, func() bool { return cam.count(base.Play) > 0 }, "a PLAY")
	if l := cam.logins(); len(l) != 0 {
		t.Fatalf("logins %q", l)
	}
	m.want(t, false, 0, false)
}

func TestDigestIsPreferredAndRemembered(t *testing.T) {
	for name, challenge := range map[string]base.HeaderValue{
		"alone":                         digest,
		"before Basic":                  {digest[0], basic[0]},
		"after Basic":                   {basic[0], digest[0]},
		"in one line after Basic":       {basic[0] + ", " + digest[0]},
		"in one line before Basic":      {digest[0] + ", " + basic[0]},
		"in small letters beside Basic": {basic[0], "digest" + strings.TrimPrefix(digest[0], "Digest")},
	} {
		for _, before := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, remembered before: %v", name, before), func(t *testing.T) {
				cam := playing(t, withLogin(challenge, plays))
				m := &memory{digest: before}
				m.watch(t, "rtsp://admin:pw@"+cam.addr+"/cam", "rtsp://127.0.0.1:1/unused")
				waitFor(t, 5*time.Second, func() bool { return cam.count(base.Play) > 0 }, "a PLAY")
				cam.noPassword(t)
				if l := cam.logins(); len(l) == 0 || !strings.HasPrefix(l[0], "Digest ") {
					t.Fatalf("logins %q, want Digest", l)
				}
				times := 1
				if before {
					times = 0
				}
				m.want(t, true, times, false)
			})
		}
	}
}

// An offer is no proof: another device at the address, which refuses the
// login, must not take a Camera that knows only Basic off for good.
func TestARefusedDigestLoginIsNotRemembered(t *testing.T) {
	refuses := func(*base.Request) *base.Response {
		return &base.Response{StatusCode: base.StatusUnauthorized, Header: base.Header{"WWW-Authenticate": append(digest, basic...)}}
	}
	cam := startDevice(t, "127.0.0.1", refuses)
	for _, before := range []bool{false, true} {
		m := &memory{digest: before}
		told := m.watch(t, "rtsp://admin:pw@"+cam.addr+"/cam", "rtsp://127.0.0.1:1/unused")
		if f := next(t, told); f == nil || f.Reason != LoginRefused {
			t.Fatalf("told %+v, want %s: Digest was offered and the login is wrong", f, LoginRefused)
		}
		cam.noPassword(t)
		m.want(t, before, 0)
	}
}

// What the Hive cannot read it does not take for "never": Digest goes on,
// Basic does not, and the camera is not blamed.
func TestAMemoryThatCannotBeReadSendsNothingInClear(t *testing.T) {
	for name, tc := range map[string]struct {
		challenge base.HeaderValue
		plays     bool
	}{"basic": {basic, false}, "digest": {digest, true}} {
		t.Run(name, func(t *testing.T) {
			cam := playing(t, withLogin(tc.challenge, plays))
			m := &memory{err: errors.New("disk gone")}
			told := m.watch(t, "rtsp://admin:pw@"+cam.addr+"/cam", "rtsp://127.0.0.1:1/unused")
			f := next(t, told)
			if got := cam.count(base.Play) > 0; got != tc.plays {
				t.Fatalf("played %v, want %v (told %+v)", got, tc.plays, f)
			}
			if !tc.plays && f.Reason != Unknown {
				t.Fatalf("told %+v, want %s", f, Unknown)
			}
			cam.noPassword(t)
		})
	}
}

// Each guard holds without the other, so that an update of the library that
// gets around one of them still sends no password in clear.
func TestEachLoginGuardAloneSendsNoBasic(t *testing.T) {
	for name, set := range map[string]func(*login, *gortsplib.Client){
		"the answer":  func(l *login, c *gortsplib.Client) { c.OnResponse = l.answer },
		"the request": func(l *login, c *gortsplib.Client) { c.OnRequest = l.request },
	} {
		t.Run(name, func(t *testing.T) {
			cam := startDevice(t, "127.0.0.1", withLogin(basic, plays))
			src, err := base.ParseURL("rtsp://admin:pw@" + cam.addr + "/cam")
			if err != nil {
				t.Fatal(err)
			}
			c := &gortsplib.Client{Scheme: src.Scheme, Host: src.Host, ReadTimeout: time.Second}
			l := newLogin(c, Config{Login: (&memory{digest: true}).login, OnLogin: func(bool) {}})
			set(l, c)
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			_, err = setup(c, src, false)
			if got := reasonOf(l.cause(err), false); got != LoginDowngrade {
				t.Errorf("ended with %v (%s), want the reason %s", err, got, LoginDowngrade)
			}
			cam.noPassword(t)
		})
	}
}

// Another end of the session is not blamed on the login: a refused Basic
// offer while video flows, say, does not end it.
func TestARefusedOfferIsTheCauseOnlyOfALoginThatFailed(t *testing.T) {
	c := &gortsplib.Client{Scheme: "rtsp"}
	l := newLogin(c, Config{Login: (&memory{digest: true}).login, OnLogin: func(bool) {}})
	status := liberrors.ErrClientBadStatusCode{Code: base.StatusUnauthorized}
	if err := l.cause(status); !errors.Is(err, status) {
		t.Errorf("before any offer: %v", err)
	}
	l.answer(&base.Response{StatusCode: base.StatusUnauthorized, Header: base.Header{"WWW-Authenticate": basic}})
	for _, err := range []error{nil, errSilent, engineError{errors.New("x")}, liberrors.ErrClientBadStatusCode{Code: base.StatusNotFound}} {
		if got := l.cause(err); !errors.Is(got, err) {
			t.Errorf("%v became %v", err, got)
		}
	}
	for offer, want := range map[string]error{`Basic realm="cam"`: errDowngrade, `Negotiate, Basic realm="cam"`: errDowngrade, "Negotiate": status} {
		l.answer(&base.Response{StatusCode: base.StatusUnauthorized, Header: base.Header{"WWW-Authenticate": {offer}}})
		if got := l.cause(status); !errors.Is(got, want) {
			t.Errorf("401 with %q: %v, want %v", offer, got, want)
		}
	}
}

// A login that the guard took out of the request did not go out, whatever the
// camera answers.
func TestALoginNotSentIsNotToldInClear(t *testing.T) {
	m := &memory{digest: true}
	l := newLogin(&gortsplib.Client{Scheme: "rtsp"}, Config{Login: m.login, OnLogin: m.told})
	l.request(&base.Request{Method: base.Describe, Header: base.Header{"Authorization": {"Basic YWRtaW46cHc="}}})
	l.answer(&base.Response{StatusCode: base.StatusOK})
	m.want(t, true, 0, false)
}

func TestDigestWithNobodyWhoRemembers(t *testing.T) {
	cam := playing(t, withLogin(digest, plays))
	watched(t, Config{Source: "rtsp://admin:pw@" + cam.addr + "/cam", Target: "rtsp://127.0.0.1:1/unused"})
	waitFor(t, 5*time.Second, func() bool { return cam.count(base.Play) > 0 }, "a PLAY")
}

// Over TLS the Hive has checked whom it talks to, and nobody reads along:
// Basic there is not "in clear", and is refused after Digest all the same.
func TestBasicOverTLS(t *testing.T) {
	m := &memory{}
	c := &gortsplib.Client{Scheme: "rtsps"}
	l := newLogin(c, Config{Login: m.login, OnLogin: m.told})
	step := func(auth string, code base.StatusCode) *base.Request {
		req := &base.Request{Method: base.Describe, Header: base.Header{"Authorization": {auth}}}
		l.request(req)
		l.answer(&base.Response{StatusCode: code, Header: base.Header{}})
		return req
	}
	step("Basic YWRtaW46cHc=", base.StatusOK)
	m.want(t, false, 0, false)
	step(`Digest username="admin"`, base.StatusOK)
	m.want(t, true, 1, false)
	if req := step("Basic YWRtaW46cHc=", base.StatusUnauthorized); len(req.Header["Authorization"]) != 0 {
		t.Fatalf("sent %q after Digest", req.Header["Authorization"])
	}
}

// ADR-0017, decision 10, rests on this: over rtsps a camera that cannot prove
// its address with a certificate the computer trusts gets no request at all.
func TestACameraWithACertificateNobodyKnowsGetsNoRequest(t *testing.T) {
	web := httptest.NewTLSServer(nil) // for its self-signed certificate
	defer web.Close()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", web.TLS.Clone())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	got := make(chan int, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		n, _ := c.Read(make([]byte, 1))
		got <- n
	}()
	told := (&memory{}).watch(t, "rtsps://admin:pw@"+ln.Addr().String()+"/cam", "rtsp://127.0.0.1:1/unused")
	if f := next(t, told); f == nil || f.Reason != Unknown {
		t.Fatalf("told %+v, want %s", f, Unknown)
	}
	select {
	case n := <-got:
		if n != 0 {
			t.Fatal("the camera got a request")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no connection came")
	}
}

// playing is a camera that sends video after PLAY.
func playing(t *testing.T, answer func(*base.Request) *base.Response) *device {
	t.Helper()
	d := &device{played: sendsVideo}
	d.start(t, "127.0.0.1", answer)
	return d
}

// sendsVideo sends twenty H.264 keyframes.
func sendsVideo(c *conn.Conn) {
	for seq := range 20 {
		_ = c.WriteInterleavedFrame(&base.InterleavedFrame{Payload: []byte{0x80, 96, 0, byte(seq), 0, 0, 0, byte(seq), 0, 0, 0, 1, 0x65, 0x88, 0x84, 0}}, make([]byte, 64))
	}
}
