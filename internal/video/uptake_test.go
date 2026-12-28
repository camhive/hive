package video

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/camhive/hive/internal/pull"
)

// api is the control API of an engine that answers as the test says; "" is no answer.
type api struct {
	mu     sync.Mutex
	answer func(call string) string
	calls  []string
	wait   func(call string) // before it answers; nil: at once
}

func (a *api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body) // else the end of the request is not seen
	a.mu.Lock()
	call := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/v3/")
	a.calls = append(a.calls, call)
	answer := a.answer(call)
	a.mu.Unlock()
	if a.wait != nil {
		a.wait(call)
	}
	switch answer {
	case "":
		<-r.Context().Done()
	case "404":
		w.WriteHeader(http.StatusNotFound)
	default:
		_, _ = w.Write([]byte(answer))
	}
}

// asked is every call so far.
func (a *api) asked() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.calls)
}

// deleted counts the paths that the engine was told to delete.
func (a *api) deleted() int {
	return len(slices.DeleteFunc(a.asked(), func(c string) bool { return !strings.HasPrefix(c, http.MethodDelete) }))
}

// running is an engine that is up, with that API; its sources are never connected.
func running(t *testing.T, answer func(call string) string) (*MediaMTX, *api) {
	t.Helper()
	a := &api{answer: answer}
	srv := httptest.NewServer(a)
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() }) // a question without an answer is still open
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	apiPort, _ := strconv.Atoi(port)
	client := srv.Client()
	client.Timeout = 200 * time.Millisecond
	m, err := NewMediaMTX(MediaMTXConfig{Binary: "/dev/null", Host: host, APIPort: apiPort, ArchiveDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	m.client, m.proc = client, &process{}
	t.Cleanup(m.stopPulls)
	return m, a
}

// #294: MediaMTX's path manager waits for a path that it deletes, the path for its
// recorder, that for the disk; and the question whether the engine lives waits for the path
// manager. So a path is deleted only once it has let go of its stream.
func TestAPathThatStillRecordsIsNotDeleted(t *testing.T) {
	const get = "GET paths/get/c/main"
	still := 0
	for name, tc := range map[string]struct {
		path    func() string
		deleted bool
	}{
		"it waits for its disk":       {func() string { return "" }, false},
		"it keeps the stream":         {func() string { return `{"ready":true}` }, false},
		"it closes the recording":     {func() string { still++; return `{"ready":` + strconv.FormatBool(still < 4) + `}` }, true},
		"nobody publishes to it":      {func() string { return `{"ready":false}` }, true},
		"the engine does not know it": {func() string { return "404" }, true},
	} {
		t.Run(name, func(t *testing.T) {
			m, a := running(t, func(call string) string {
				if call == get {
					return tc.path()
				}
				return "{}"
			})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			err := m.RemoveSource(ctx, "c", Main)
			if (err == nil) != tc.deleted || (a.deleted() == 1) != tc.deleted {
				t.Errorf("deleted %d times, %v", a.deleted(), err)
			}
		})
	}
}

// MediaMTX keeps a question, with its connection, until the path answers, though nobody
// waits for it any more. The health monitor asks every few seconds, and a disk may stand
// still for days: so the path is asked once, and all wait for that answer.
func TestAPathThatDoesNotAnswerIsAskedOnce(t *testing.T) {
	disk := make(chan struct{})
	m, a := running(t, func(string) string { return `{"ready":true}` })
	a.wait = func(call string) {
		if strings.HasPrefix(call, "GET paths/get/c/") {
			<-disk
		}
	}
	began := time.Now()
	for range 3 {
		ctx, cancel := context.WithCancel(t.Context())
		if _, err := m.Status(ctx, "c", Main); err == nil {
			t.Error("a status of a path that does not answer")
		}
		cancel() // who asked first goes away: the question stays, for the engine keeps it too
	}
	if waited := time.Since(began); waited > 5*time.Second {
		t.Errorf("three calls waited %v", waited)
	}
	if err := m.RemoveSource(t.Context(), "c", Main); err == nil {
		t.Error("deleted")
	}
	if _, err := m.Status(t.Context(), "other", Main); err != nil {
		t.Errorf("another path: %v", err)
	}
	if calls := a.asked(); len(calls) != 2 {
		t.Errorf("asked %v", calls)
	}
	waits, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := m.Status(waits, "c", Main); !errors.Is(err, context.Canceled) {
		t.Errorf("who no longer wants to know: %v", err)
	}
	close(disk)
	for range 2 {
		if st, err := m.Status(t.Context(), "c", Main); err != nil || !st.Ready {
			t.Errorf("the disk is back: %+v, %v", st, err)
		}
	}
	if calls := a.asked(); len(calls) < 3 {
		t.Errorf("an old answer is given: %v", calls)
	}
}

// The loop that adds the other cameras waits for it, so not for long.
func TestAPathThatKeepsItsStreamIsWaitedForBriefly(t *testing.T) {
	m, _ := running(t, func(string) string { return `{"ready":true}` })
	began := time.Now()
	if err := m.RemoveSource(t.Context(), "c", Main); err == nil || time.Since(began) > 10*time.Second {
		t.Errorf("%v after %s", err, time.Since(began))
	}
}

// What the engine does with a source follows from the last attempt of its pull.
func TestUptakeFollowsThePull(t *testing.T) {
	h := &pullHandle{src: Source{Camera: "c", Stream: Main}}
	m := &MediaMTX{pulls: map[string]*pullHandle{"c/main": h}}
	uptake := func() Uptake {
		t.Helper()
		got := m.Uptakes()
		if len(got) != 1 || got[0].Camera != "c" || got[0].Stream != Main {
			t.Fatalf("%+v", got)
		}
		return got[0].Uptake
	}
	if u := uptake(); u != Untold {
		t.Errorf("before the first attempt is over: %v", u)
	}
	for _, step := range []struct {
		told *pull.Failure
		want Uptake
	}{
		{&pull.Failure{Reason: pull.Engine, Unanswered: true}, Refused},
		{&pull.Failure{Reason: pull.Unreachable}, Untold},
		{nil, Taken},
		{&pull.Failure{Reason: pull.Unknown}, Untold}, // the session is over
		{&pull.Failure{Reason: pull.Engine}, Untold},  // it answered
	} {
		h.told(step.told)
		if u := uptake(); u != step.want {
			t.Errorf("after %+v: %v, want %v", step.told, u, step.want)
		}
	}
}

// A source that the engine did not add is refused, and offline for the engine's sake and
// not without a reason; until it is added, no longer wanted, or the engine is another one.
func TestASourceThatIsNotAddedIsRefused(t *testing.T) {
	hangs := true
	m, a := running(t, func(call string) string {
		if hangs && strings.HasPrefix(call, http.MethodPost) {
			return ""
		}
		return `{"ready":false}`
	})
	src := Source{Camera: "c", Stream: Main, URL: "rtsp://127.0.0.1:1/c"}
	set := func(h bool) { a.mu.Lock(); defer a.mu.Unlock(); hangs = h }
	refused := func() bool {
		u := m.Uptakes()
		return len(u) == 1 && u[0] == (SourceUptake{Camera: "c", Stream: Main, Uptake: Refused})
	}
	fail := func() {
		t.Helper()
		if err := m.AddSource(t.Context(), src); err == nil || !refused() {
			t.Fatalf("%v, %+v", err, m.Uptakes())
		}
	}
	fail()
	a.mu.Lock()
	listed := a.answer
	a.answer = func(string) string { return "404" }
	a.mu.Unlock()
	if st, err := m.Status(t.Context(), "c", Main); err != nil || st.Failure == nil || st.Failure.Reason != pull.Engine || time.Since(st.Failure.At) > time.Minute {
		t.Errorf("status %+v, %v", st, err)
	}
	a.mu.Lock()
	a.answer = listed
	a.mu.Unlock()
	set(false)
	if err := m.AddSource(t.Context(), src); err != nil || refused() || len(m.Uptakes()) != 1 {
		t.Errorf("added: %v, %+v", err, m.Uptakes())
	}
	m.stopPull("c/main")
	done := make(chan struct{})
	close(done)
	h := &pullHandle{src: src, cancel: func() {}, done: done} // of a camera that sends video
	h.told(nil)
	m.pulls["c/main"] = h
	set(true)
	other := src
	other.Audio = true
	if err := m.AddSource(t.Context(), other); err == nil || len(m.Uptakes()) != 1 || m.Uptakes()[0].Uptake != Taken {
		t.Errorf("its video still comes: %v, %+v", err, m.Uptakes())
	}
	_ = m.RemoveSource(t.Context(), "c", Main)
	fail()
	if err := m.RemoveSource(t.Context(), "c", Main); err != nil || len(m.Uptakes()) != 0 {
		t.Errorf("no longer wanted: %v, %+v", err, m.Uptakes())
	}
	fail()
	m.stopPulls()
	if u := m.Uptakes(); len(u) != 0 {
		t.Errorf("another engine: %+v", u)
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if err := m.AddSource(ended, src); err == nil || len(m.Uptakes()) != 0 {
		t.Errorf("the hive ended the call: %v, %+v", err, m.Uptakes())
	}
	m.proc = nil
	if err := m.AddSource(t.Context(), src); !errors.Is(err, ErrNotReady) || len(m.Uptakes()) != 0 {
		t.Errorf("no engine: %v, %+v", err, m.Uptakes())
	}
	m.proc = &process{}
	m.client.Transport = noFiles
	if err := m.AddSource(t.Context(), src); !errors.Is(err, ErrNotAsked) || len(m.Uptakes()) != 0 {
		t.Errorf("a hive without a socket: %v, %+v", err, m.Uptakes())
	}
}

// Pulls that hang cost a stop their time once, not one after the other.
func TestAllPullsEndTogether(t *testing.T) {
	m, _ := running(t, func(string) string { return "{}" })
	var told sync.WaitGroup
	told.Add(2)
	for _, name := range []string{"c/main", "c/sub"} {
		done := make(chan struct{})
		m.pulls[name] = &pullHandle{cancel: sync.OnceFunc(told.Done), done: done}
		go func() { told.Wait(); close(done) }()
	}
	stopped := make(chan struct{})
	go func() { defer close(stopped); m.stopPulls() }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("one is told only after the other has ended")
	}
}

// A pull may take 10 s to end, and the loop that asks for the uptakes, the person detector
// and the health monitor do not wait for it (#294). Meanwhile the old one is still there.
func TestNobodyWaitsForAPullThatEnds(t *testing.T) {
	src := Source{Camera: "c", Stream: Main, URL: "rtsp://127.0.0.1:1/old"}
	other := src
	other.URL = "rtsp://127.0.0.1:1/new"
	for name, tc := range map[string]struct {
		change func(m *MediaMTX)
		left   int
	}{
		"another address": {func(m *MediaMTX) { m.startPull("c/main", other) }, 1},
		"removed":         {func(m *MediaMTX) { m.stopPull("c/main") }, 0},
		"stopped":         {(*MediaMTX).stopPulls, 0},
	} {
		t.Run(name, func(t *testing.T) {
			m, _ := running(t, func(string) string { return "{}" })
			told, ended := context.WithCancel(t.Context())
			ring := pull.NewRing()
			old := &pullHandle{src: src, keyframes: ring, cancel: ended, done: make(chan struct{})}
			m.pulls["c/main"] = old
			changed := make(chan struct{})
			go func() { defer close(changed); tc.change(m) }()
			<-told.Done()
			looked := make(chan struct{})
			go func() {
				defer close(looked)
				got, _, _ := m.Keyframes("c")
				if u := m.Uptakes(); len(u) != 1 || got != ring || m.pullInto("c/main") != old {
					t.Errorf("while it ends: %+v", u)
				}
			}()
			select {
			case <-looked:
			case <-time.After(5 * time.Second):
				t.Error("they wait for it")
			}
			select {
			case <-changed:
				t.Error("the change did not wait for it")
			default:
			}
			close(old.done)
			<-changed
			<-looked
			if n := len(m.Uptakes()); n != tc.left {
				t.Errorf("%d pulls, want %d", n, tc.left)
			}
		})
	}
}
