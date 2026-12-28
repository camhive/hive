package video

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// asked is an engine whose control API is at addr; no process is started.
func asked(t *testing.T, addr string) *MediaMTX {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := strconv.Atoi(port)
	m, err := NewMediaMTX(MediaMTXConfig{Binary: self, Host: host, APIPort: p, ArchiveDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// #290: whatever the engine says, it lives; and it may take longer for it than the
// 5 s that the other calls have.
func TestAnyAnswerSaysThatTheEngineLives(t *testing.T) {
	var delay time.Duration
	status := http.StatusNotFound
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(delay)
		w.WriteHeader(status)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	m := asked(t, u.Host)
	for _, status = range []int{http.StatusOK, http.StatusNotFound, http.StatusUnauthorized, http.StatusInternalServerError} {
		if err := m.Answers(t.Context()); err != nil {
			t.Errorf("%d: %v", status, err)
		}
	}
	if testing.Short() {
		return
	}
	delay = 6 * time.Second
	if err := m.Answers(t.Context()); err != nil {
		t.Errorf("after %v: %v", delay, err)
	}
}

// One that takes the connection and is silent costs the time that the caller gives it;
// one that takes no connection fails at once. Both are the engine's.
func TestAnEngineThatDoesNotAnswerIsAnError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0") // nobody accepts: the kernel does, as for a frozen process
	if err != nil {
		t.Fatal(err)
	}
	m := asked(t, ln.Addr().String())
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	began := time.Now()
	if err := m.Answers(ctx); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrNotAsked) {
		t.Errorf("silent: %v", err)
	}
	if took := time.Since(began); took < 300*time.Millisecond || took > 5*time.Second {
		t.Errorf("it took %v", took)
	}
	_ = ln.Close()
	if err := m.Answers(t.Context()); err == nil || errors.Is(err, ErrNotAsked) {
		t.Errorf("refused: %v", err)
	}
}

// A hive that is out of files has not asked: an engine that records must not be ended
// for that.
func TestAHiveWithoutASocketHasNotAsked(t *testing.T) {
	m := asked(t, "127.0.0.1:1")
	m.patient.Transport = noFiles
	if err := m.Answers(t.Context()); !errors.Is(err, ErrNotAsked) {
		t.Error(err)
	}
}

// noFiles is a hive that has no socket left.
var noFiles = roundTrip(func(*http.Request) (*http.Response, error) {
	no := syscall.EMFILE
	if runtime.GOOS == "windows" {
		no = 10024 // WSAEMFILE
	}
	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("socket", no)}
})

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
