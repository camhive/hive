package pull

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/textproto"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"

	"github.com/camhive/hive/internal/testports"
)

// watched runs a pull and returns what it tells of its failures.
func watched(t *testing.T, cfg Config) <-chan *Failure {
	t.Helper()
	told := make(chan *Failure, 1000)
	cfg.OnFailure = func(f *Failure) { told <- f }
	cfg.MinBackoff = 50 * time.Millisecond
	if cfg.MaxBackoff == 0 {
		cfg.MaxBackoff = cfg.MinBackoff
	}
	if cfg.ReadTimeout == 0 {
		cfg.ReadTimeout = time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); Run(ctx, cfg) }()
	t.Cleanup(func() { cancel(); <-done })
	return told
}

func next(t *testing.T, told <-chan *Failure) *Failure {
	t.Helper()
	select {
	case f := <-told:
		return f
	case <-time.After(10 * time.Second):
		t.Fatal("nothing told in 10 s")
		return nil
	}
}

// answering is a camera that answers every DESCRIBE with the same text.
func answering(t *testing.T, describe string) string {
	t.Helper()
	return rtspServer(t, func(method string) string {
		if method == "OPTIONS" {
			return "RTSP/1.0 200 OK\r\nPublic: DESCRIBE, SETUP, PLAY\r\n"
		}
		return describe
	})
}

// rtspServer answers each request with a status line and headers ("" is no
// answer) and returns its address.
func rtspServer(t *testing.T, answer func(method string) string) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				r := textproto.NewReader(bufio.NewReader(conn))
				for {
					line, err := r.ReadLine()
					if err != nil {
						return
					}
					h, err := r.ReadMIMEHeader()
					if err != nil {
						return
					}
					if a := answer(strings.Fields(line)[0]); a != "" {
						_, _ = fmt.Fprintf(conn, "%sCSeq: %s\r\n\r\n", a, h.Get("CSeq"))
						if a == hangUp {
							return
						}
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// hangUp is a web server's answer: not RTSP, and the connection is closed.
const hangUp = "HTTP/1.1 400 Bad Request\r\n"

const wantsLogin = "RTSP/1.0 401 Unauthorized\r\nWWW-Authenticate: Digest realm=\"cam\", nonce=\"abc\"\r\n"

func TestRunSaysWhyACameraIsNotConnected(t *testing.T) {
	const free = "127.0.0.1:1" // nobody listens, and no server of a test is ever given it
	for name, tc := range map[string]struct {
		source string
		want   Reason
	}{
		"nobody listens":       {"rtsp://admin:pw@" + free + "/cam", Unreachable},
		"wrong login":          {"rtsp://admin:pw@" + answering(t, wantsLogin) + "/cam", LoginRefused},
		"no login given":       {"rtsp://" + answering(t, wantsLogin) + "/cam", LoginRefused},
		"login may not see it": {"rtsp://admin:pw@" + answering(t, "RTSP/1.0 403 Forbidden\r\n") + "/cam", LoginRefused},
		"no such path":         {"rtsp://admin:pw@" + answering(t, "RTSP/1.0 404 Not Found\r\n") + "/cam", StreamMissing},
		"path gone":            {"rtsp://admin:pw@" + answering(t, "RTSP/1.0 410 Gone\r\n") + "/cam", StreamMissing},
		"no answer":            {"rtsp://admin:pw@" + rtspServer(t, func(string) string { return "" }) + "/cam", NoVideo},
		"too many viewers":     {"rtsp://admin:pw@" + answering(t, "RTSP/1.0 453 Not Enough Bandwidth\r\n") + "/cam", Unknown},
		"its own trouble":      {"rtsp://admin:pw@" + answering(t, "RTSP/1.0 500 Internal Server Error\r\n") + "/cam", Unknown},
		"not RTSP":             {"rtsp://admin:pw@" + answering(t, hangUp) + "/cam", Unknown},
		"refers elsewhere":     {"rtsp://admin:pw@" + answering(t, "RTSP/1.0 302 Found\r\nLocation: rtsp://"+otherHost+":1/x\r\n") + "/cam", Redirect},
		"refers nowhere":       {"rtsp://admin:pw@" + answering(t, "RTSP/1.0 300 Multiple Choices\r\n") + "/cam", Redirect},
		"refers to dead port":  {"rtsp://admin:pw@" + answering(t, "RTSP/1.0 302 Found\r\nLocation: rtsp://"+free+"/x\r\n") + "/cam", Unknown}, // of its own; its address did answer
		"no URL":               {"rtsp://admin:p%w@h/cam", Unknown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			before := time.Now()
			told := watched(t, Config{Source: tc.source, Target: "rtsp://" + free + "/engine"})
			first, second := next(t, told), next(t, told)
			if first == nil || first.Reason != tc.want {
				t.Fatalf("told %+v, want %s", first, tc.want)
			}
			if first.At.Before(before) || second == nil || !second.At.After(first.At) {
				t.Fatalf("attempts at %v, then %+v; want the time of each", first.At, second)
			}
		})
	}
}

// A camera that accepts everything and sends no video is not connected: the
// engine hears nothing of it, and the Hive tries again with a new session,
// also when sound keeps the old one alive.
func TestRunACameraWithoutVideoIsNotConnected(t *testing.T) {
	for name, tc := range map[string]struct {
		cam                  *fakeCamera
		silentAfter, timeout time.Duration
	}{
		"sends nothing, the connection times out": {&fakeCamera{silent: true}, time.Minute, time.Second},
		"sends nothing, the session is ended":     {&fakeCamera{silent: true}, time.Second, time.Minute},
		"sends sound only":                        {&fakeCamera{soundFirst: math.MaxInt}, time.Second, time.Minute},
		"offers no video, only sound":             {&fakeCamera{noVideo: true}, time.Minute, time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ports := testports.Get(t, 2)
			tc.cam.start(t, ports[0])
			engine := startTarget(t, ports[1])
			told := watched(t, Config{Source: fmt.Sprintf("rtsp://127.0.0.1:%d/cam", ports[0]), Target: fmt.Sprintf("rtsp://127.0.0.1:%d/front/main", ports[1]),
				Audio: !tc.cam.noVideo, ReadTimeout: tc.timeout, SilentAfter: tc.silentAfter})
			first, second := next(t, told), next(t, told)
			if first == nil || first.Reason != NoVideo || second == nil || second.Reason != NoVideo || !second.At.After(first.At) {
				t.Fatalf("told %+v, then %+v; want %s for each attempt", first, second, NoVideo)
			}
			if n := tc.cam.setups(); !tc.cam.noVideo && n < 4 {
				t.Fatalf("%d setups, want the 2 media of two sessions", n)
			}
			if n := engine.announces(); n != 0 {
				t.Fatalf("published %d times without video", n)
			}
		})
	}
}

// A camera may take its time for the first picture: within the bound the
// first session connects it.
func TestRunLateVideoConnectsTheFirstSession(t *testing.T) {
	ports := testports.Get(t, 2)
	cam := &fakeCamera{soundFirst: 100}
	cam.start(t, ports[0])
	startTarget(t, ports[1])
	told := watched(t, Config{Source: fmt.Sprintf("rtsp://127.0.0.1:%d/cam", ports[0]), Target: fmt.Sprintf("rtsp://127.0.0.1:%d/front/main", ports[1]),
		Audio: true, ReadTimeout: 5 * time.Second, SilentAfter: 5 * time.Second})
	if f := next(t, told); f != nil {
		t.Fatalf("told %+v, want video", f)
	}
	if n := cam.setups(); n != 2 {
		t.Fatalf("%d setups, want the 2 media of one session", n)
	}
}

// Video that stops says nothing of its cause, whichever side of the pull
// notices first; the next attempt does.
func TestRunLosingVideoIsUnknown(t *testing.T) {
	for name, tc := range map[string]struct {
		stallAfter int
		lose       func(*fakeTarget)
		next       *Reason
	}{
		"the camera stalls on an open connection": {stallAfter: 50, lose: func(*fakeTarget) {}},
		"the engine goes away":                    {lose: func(tg *fakeTarget) { tg.close() }, next: ptr(Engine)},
	} {
		t.Run(name, func(t *testing.T) {
			ports := testports.Get(t, 2)
			(&fakeCamera{stallAfter: tc.stallAfter}).start(t, ports[0])
			engine := startTarget(t, ports[1])
			told := watched(t, Config{Source: fmt.Sprintf("rtsp://127.0.0.1:%d/cam", ports[0]), Target: fmt.Sprintf("rtsp://127.0.0.1:%d/front/main", ports[1])})
			if f := next(t, told); f != nil {
				t.Fatalf("told %+v, want video", f)
			}
			tc.lose(engine)
			if f := next(t, told); f == nil || f.Reason != Unknown {
				t.Fatalf("lost: %+v, want %s", f, Unknown)
			}
			if tc.next != nil {
				if f := next(t, told); f == nil || f.Reason != *tc.next {
					t.Fatalf("the next attempt: %+v, want %s", f, *tc.next)
				}
			}
		})
	}
}

// An engine that refuses the Stream is asked once per session, however many
// packets the camera sends, and the session ends.
func TestARefusedStreamIsNotAnnouncedAgain(t *testing.T) {
	ports := testports.Get(t, 2)
	startCamera(t, ports[0])
	engine := startTarget(t, ports[1])
	engine.mu.Lock()
	engine.refuse = true
	engine.mu.Unlock()
	cfg := Config{Source: fmt.Sprintf("rtsp://127.0.0.1:%d/cam", ports[0]), Target: fmt.Sprintf("rtsp://127.0.0.1:%d/front/main", ports[1])}
	cfg.applyDefaults()
	s := newSession(cfg)
	ended := make(chan error, 1)
	go func() { ended <- s.run(context.Background()) }()
	select {
	case err := <-ended:
		if r := reasonOf(err, false); r != Engine {
			t.Fatalf("ended with %v (%s), want %s", err, r, Engine)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the session hangs")
	}
	before := engine.announces()
	for range 3 { // packets on their way when the engine refused
		if len(s.errc) == cap(s.errc) {
			t.Fatal("the next packet would block the camera's connection")
		}
		if s.published(s.medias[0]) {
			t.Fatal("published to an engine that refused")
		}
	}
	if n := engine.announces(); before != 1 || n != 1 {
		t.Fatalf("%d announces, then %d, want 1", before, n)
	}
	if s.tooLate() {
		t.Fatal("the camera is called silent, and the engine refused it")
	}
}

// Video that comes as the session is given up is not published: the session
// ends as one without video.
func TestVideoAfterTheBoundIsNotPublished(t *testing.T) {
	s := newSession(Config{Target: "rtsp://127.0.0.1:1/x", Logger: slog.New(slog.DiscardHandler)})
	if !s.tooLate() {
		t.Fatal("a session without video goes on")
	}
	if s.published(&description.Media{Type: description.MediaTypeVideo}) || len(s.errc) != 0 {
		t.Fatal("the engine was asked")
	}
}

// The camera is fine and the Hive's own engine is away: not the camera's fault.
func TestRunTheEngineIsNotTheCamera(t *testing.T) {
	ports := testports.Get(t, 2)
	startCamera(t, ports[0])
	told := watched(t, Config{Source: fmt.Sprintf("rtsp://127.0.0.1:%d/cam", ports[0]), Target: fmt.Sprintf("rtsp://127.0.0.1:%d/front/main", ports[1])})
	if f := next(t, told); f == nil || f.Reason != Engine {
		t.Fatalf("told %+v, want %s", f, Engine)
	}
}

// Video clears the failure; losing it is Unknown until the next attempt says
// more.
// #294: only an engine that leaves the hive's stream without an answer may be ended for
// it. One that answers has judged the stream, and a camera that does not come as far says
// nothing about the engine; nor does a hive that has no socket left.
func TestAFailureSaysWhetherTheEngineLeftItUnanswered(t *testing.T) {
	const nobody = "127.0.0.1:1"
	port := testports.Get(t, 1)[0]
	startCamera(t, port)
	camera := fmt.Sprintf("rtsp://127.0.0.1:%d/cam", port)
	engine := func(announce string) string {
		return rtspServer(t, func(method string) string {
			if method == "OPTIONS" {
				return "RTSP/1.0 200 OK\r\nPublic: ANNOUNCE, SETUP, RECORD\r\n"
			}
			return announce
		})
	}
	dropping, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dropping.Close() })
	go func() {
		for {
			conn, err := dropping.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	for name, tc := range map[string]struct {
		source, target string
		reason         Reason
		unanswered     bool
	}{
		"silent":                  {camera, engine(""), Engine, true},
		"nobody listens":          {camera, nobody, Engine, true},
		"it drops the connection": {camera, dropping.Addr().String(), Engine, true},
		"it does not want it":     {camera, engine("RTSP/1.0 400 Bad Request\r\n"), Engine, false},
		"the camera is not there": {"rtsp://" + nobody + "/cam", engine(""), Unreachable, false},
		"the camera is silent":    {"rtsp://" + rtspServer(t, func(string) string { return "" }) + "/cam", engine(""), NoVideo, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := next(t, watched(t, Config{Source: tc.source, Target: "rtsp://" + tc.target + "/x", MaxBackoff: time.Hour}))
			if f == nil || f.Reason != tc.reason || f.Unanswered != tc.unanswered {
				t.Errorf("told %+v, want %s, unanswered %v", f, tc.reason, tc.unanswered)
			}
		})
	}
	var lost *Failure
	had := session{cfg: Config{OnFailure: func(f *Failure) { lost = f }}, playing: time.Now()}
	if had.end(engineError{io.EOF}); lost == nil || lost.Unanswered {
		t.Errorf("a session that had video is lost: %+v; the next attempt tells", lost)
	}
	if !unanswered(engineError{liberrors.ErrClientRequestTimedOut{}}) { // a path that waits for its disk
		t.Error("a request that timed out is an answer")
	}
	for _, no := range ownErrors {
		if unanswered(engineError{&net.OpError{Op: "dial", Err: os.NewSyscallError("socket", no)}}) {
			t.Errorf("%v is the hive's own", no)
		}
	}
}

func TestRunFollowsTheCameraAwayAndBack(t *testing.T) {
	ports := testports.Get(t, 2)
	cam := startCamera(t, ports[0])
	engine := startTarget(t, ports[1])
	// The library counts silence from the last packet's full second: with a
	// timeout of 1 s it gives up video now and then that never stopped.
	told := watched(t, Config{Source: fmt.Sprintf("rtsp://127.0.0.1:%d/cam", ports[0]), Target: fmt.Sprintf("rtsp://127.0.0.1:%d/front/main", ports[1]),
		ReadTimeout: 2 * time.Second, SilentAfter: 2 * time.Second})
	if f := next(t, told); f != nil {
		t.Fatalf("told %+v, want video", f)
	}
	waitFor(t, 10*time.Second, func() bool { return engine.packets(description.MediaTypeVideo) > 250 }, "video past the silent mark")
	cam.stop()
	if f := next(t, told); f == nil || f.Reason != Unknown {
		t.Fatalf("lost: %+v, want %s", f, Unknown)
	}
	if f := next(t, told); f == nil || f.Reason != Unreachable {
		t.Fatalf("away: %+v, want %s", f, Unreachable)
	}
	startCamera(t, ports[0])
	for f := next(t, told); f != nil; f = next(t, told) {
		if f.Reason != Unreachable {
			t.Fatalf("coming back: %+v", f)
		}
	}
}

// Video that lasted starts the waits afresh: the next outage is tried again
// soon. Video of a moment does not: a camera that breaks at once is not
// asked every second. Either way the outage is told again, although its
// error is the last one's.
func TestRunStartsAfreshAfterVideo(t *testing.T) {
	for name, tc := range map[string]struct {
		stableAfter time.Duration
		wait        string
	}{
		"video that lasted": {200 * time.Millisecond, "100ms"}, // the second of the short waits; the first follows the loss
		"video of a moment": {time.Hour, "400ms"},
	} {
		t.Run(name, func(t *testing.T) {
			ports := testports.Get(t, 2)
			startTarget(t, ports[1])
			var log lockedBuffer
			watched(t, Config{Source: fmt.Sprintf("rtsp://127.0.0.1:%d/cam", ports[0]), Target: fmt.Sprintf("rtsp://127.0.0.1:%d/front/main", ports[1]),
				MaxBackoff: 400 * time.Millisecond, StableAfter: tc.stableAfter,
				Logger: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))})
			refused := func(level, wait string) func() bool {
				return func() bool {
					for _, l := range strings.Split(log.String(), "\n") {
						if strings.Contains(l, "level="+level) && strings.Contains(l, "connection refused") && strings.HasSuffix(l, "retry_in="+wait) {
							return true
						}
					}
					return false
				}
			}
			waitFor(t, 5*time.Second, refused("INFO", "50ms"), "the first refusal told")
			waitFor(t, 5*time.Second, refused("DEBUG", "400ms"), "repeated ones not told, and waited out longer")
			cam := startCamera(t, ports[0])
			waitFor(t, 5*time.Second, func() bool { return strings.Contains(log.String(), "camera stream connected") }, "video")
			time.Sleep(300 * time.Millisecond)
			cam.stop()
			waitFor(t, 5*time.Second, refused("INFO", tc.wait), "the next refusal told, and tried again in "+tc.wait)
		})
	}
}

// Neither the URL the Hive uses nor one the camera writes into its answer
// takes a password into the log.
func TestRunKeepsPasswordsOutOfTheLog(t *testing.T) {
	var log lockedBuffer
	logger := slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	echo := answering(t, "RTSP/1.0 500 cannot open rtsp://admin:hunter2@10.0.0.9/x\r\n")
	for _, source := range []string{"rtsp://admin:hunter2@" + echo + "/cam", "rtsp://admin:hunter2%w@h/cam", "rtsp://admin:hunter2/7@h/cam",
		"rtsp://admin:hunter2 7@h/cam", "rtsp://admin:hunter2\n7@h/cam", "rtsp://" + echo + "/user=admin_password=hunter2.sdp"} {
		next(t, watched(t, Config{Source: source, Target: "rtsp://127.0.0.1:1/x", Logger: logger}))
	}
	waitFor(t, 5*time.Second, func() bool { return strings.Contains(log.String(), "500") }, "the camera's answer in the log")
	if s := log.String(); strings.Contains(s, "hunter2") {
		t.Fatalf("the log has the password:\n%s", s)
	}
}

func TestReasonOfADial(t *testing.T) {
	_, timeout := (&net.Dialer{Timeout: time.Nanosecond}).Dial("tcp", "127.0.0.1:1")
	dial := func(err error) error { return &net.OpError{Op: "dial", Net: "tcp", Err: err} }
	for name, tc := range map[string]struct {
		err  error
		want Reason
	}{
		"no answer in time":      {timeout, Unreachable},
		"no route":               {dial(os.NewSyscallError("connect", syscall.EHOSTUNREACH)), Unreachable},
		"no route, on Windows":   {dial(os.NewSyscallError("connectex", errors.New("A socket operation was attempted to an unreachable host."))), Unreachable},
		"no such name":           {dial(&net.DNSError{Err: "no such host", Name: "cam", IsNotFound: true}), Unreachable},
		"no free descriptor":     {dial(os.NewSyscallError("socket", syscall.EMFILE)), Unknown},
		"a slow read, no dial":   {&net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}, Unknown},
		"a read, not a dial":     {&net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, Unknown},
		"the engine's, not ours": {engineError{timeout}, Engine},
		"UDP fell silent":        {liberrors.ErrClientUDPTimeout{}, NoVideo},
		"ended without an error": {nil, Unknown},
	} {
		if got := reasonOf(tc.err, false); got != tc.want {
			t.Errorf("%s: %s, want %s (%v)", name, got, tc.want, tc.err)
		}
	}
	for _, err := range []error{timeout, liberrors.ErrClientTCPTimeout{}, liberrors.ErrClientUDPTimeout{}, engineError{timeout}, errSilent, errRedirected} {
		if got := reasonOf(err, true); got != Unknown {
			t.Errorf("a Stream that had video, then %v: %s, want %s", err, got, Unknown)
		}
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The closed list behind an update's health check (ADR-0018, amendment
// 2026-12-26): only what the hive itself decided against a camera that
// answers. A camera that refuses the login is none: a version that garbles
// logins looks the same.
//
// A rule that starts to refuse cameras it let through before needs a new name
// here (see rules); this test then changes with it.
func TestRefusalsAreTheReasonsOfTheHivesOwnRules(t *testing.T) {
	want := map[Reason]string{LoginDowngrade: "login_downgrade", Redirect: "redirect"}
	var names []string
	for _, r := range Reasons() {
		if got := r.Rule(); got != want[r] {
			t.Errorf("%s: rule %q, want %q", r, got, want[r])
		}
		if r.Rule() != "" {
			names = append(names, r.Rule())
		}
	}
	slices.Sort(names)
	// What the Hive announces is what its reasons carry, no name more or less.
	if got := Rules(); !slices.Equal(got, names) {
		t.Fatalf("announced %q, the reasons have %q", got, names)
	}
}
