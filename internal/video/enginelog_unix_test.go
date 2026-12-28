//go:build unix

package video

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/camhive/hive/internal/testports"
)

// Whatever an engine that ends has said is in its log once it is known to have ended.
func TestNothingOfTheEnginesOutputIsLostAtItsEnd(t *testing.T) {
	dir := t.TempDir()
	sh := filepath.Join(dir, "talks.sh")
	if err := os.WriteFile(sh, []byte("trap 'for i in $(seq 1000); do echo out $i; echo err $i >&2; done; exit' TERM\necho up\nwhile :; do sleep 0.01; done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "log")
	p, err := startProcess("/bin/sh", sh, dir, newEngineLog(log, quiet), 10*time.Second, quiet)
	if err != nil {
		t.Fatal(err)
	}
	read := func() string { b, _ := os.ReadFile(log); return string(b) }
	eventually(t, "its first line", func() bool { return read() == "up\n" })
	p.end()
	if out := read(); strings.Count(out, "\n") != 2001 || !strings.HasSuffix(out, "out 1000\nerr 1000\n") {
		t.Errorf("%d lines, the last ones %q", strings.Count(out, "\n"), out[max(0, len(out)-50):])
	}
}

var quiet = slog.New(slog.DiscardHandler)

// slowFile is a log on a disk that takes its time.
type slowFile struct {
	got    strings.Builder
	closed bool
}

func (f *slowFile) Write(p []byte) (int, error) {
	time.Sleep(100 * time.Millisecond)
	return f.got.Write(p)
}
func (f *slowFile) Close() error { f.closed = true; return nil }

func TestTheLogIsClosedWithItsEngine(t *testing.T) {
	slow := func() (*slowFile, *engineLog) {
		f := &slowFile{}
		return f, &engineLog{open: func(bool) (io.WriteCloser, error) { return f, nil }, log: quiet}
	}
	f, l := slow()
	if _, err := startProcess(filepath.Join(t.TempDir(), "none"), "", "", l, time.Second, quiet); err == nil || !f.closed {
		t.Errorf("no engine: %v, closed %v", err, f.closed)
	}
	f, l = slow()
	p, err := startProcess("/bin/echo", "bye", "", l, time.Second, quiet)
	if err != nil {
		t.Fatal(err)
	}
	<-p.exited
	if f.got.String() != "bye\n" || !f.closed {
		t.Errorf("it has ended: %q, closed %v", f.got.String(), f.closed)
	}
}

// The last words of an engine that died are kept through the starts of others that say
// nothing, and nobody else may read either file, also not one that an older hive made.
func TestTheLogBeforeIsKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	if err := os.WriteFile(path, []byte("of an older hive\n"), 0o644); err != nil { //nolint:gosec // as they did
		t.Fatal(err)
	}
	l := newEngineLog(path, quiet)
	for _, step := range []struct{ says, before string }{
		{"why it died\n", "of an older hive\n"},
		{"", "why it died\n"},
		{"", "why it died\n"},
		{"started\n", "why it died\n"},
		{"again\n", "started\n"},
	} {
		l.begin()
		l.say(step.says)
		l.end()
		for name, want := range map[string]string{path: step.says, path + ".1": step.before} {
			b, err := os.ReadFile(name) //nolint:gosec // the test's own
			if string(b) != want || err != nil {
				t.Errorf("after %q, %s: %q, %v", step.says, filepath.Base(name), b, err)
			}
			if st, err := os.Stat(name); err != nil || st.Mode().Perm() != 0o600 {
				t.Errorf("%s: %v, %v", filepath.Base(name), st.Mode(), err)
			}
		}
	}
	if err := errors.Join(os.Truncate(path, 0), os.Chmod(path, 0o644)); err != nil { //nolint:gosec // as an older hive left it when its engine was well
		t.Fatal(err)
	}
	l.begin()
	l.end()
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("an empty one: %v, %v", st.Mode(), err)
	}

	// One that cannot be kept is lost, but it does not go on into the next.
	if err := errors.Join(os.Remove(path+".1"), os.Mkdir(path+".1", 0o700)); err != nil {
		t.Fatal(err)
	}
	for _, says := range []string{"one\n", "two\n"} {
		l.begin()
		l.say(says)
		l.end()
		if b, err := os.ReadFile(path); string(b) != says || err != nil { //nolint:gosec // the test's own
			t.Errorf("%q, %v, want %q", b, err, says)
		}
	}
}

// #294: a start tells the log's writer that a new file begins, and waits for neither. This
// file does not open: it is a pipe without a reader.
func TestAnEngineStartsWhileItsLogDoesNotOpen(t *testing.T) {
	m := standIn(t, "")
	if err := os.MkdirAll(m.WorkDir, 0o750); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(m.WorkDir, "mediamtx.log")
	if err := syscall.Mkfifo(log, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 3 {
			if err := m.Start(t.Context()); err != nil || m.PID() == 0 {
				t.Errorf("Start: %v, engine %d", err, m.PID())
			}
			_ = m.Stop()
		}
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Error("the engine waits for its log")
	}
	reader, err := os.OpenFile(log, os.O_RDWR, 0) //nolint:gosec // the test's own; now it opens
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	<-done
}

// #294, with a real engine: each status of a path that it does not have is a line in its
// log. The log is a pipe that nobody reads, so it takes 64 KiB and then no more.
func TestTheEngineAnswersWhileItsLogStandsStill(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ports, work := testports.Get(t, 2), t.TempDir()
	m, err := NewMediaMTX(MediaMTXConfig{Host: "127.0.0.1", APIPort: ports[0], WebRTCPort: ports[1], ArchiveDir: t.TempDir(), WorkDir: work})
	if err != nil {
		t.Skip(err)
	}
	log := filepath.Join(work, "mediamtx.log")
	if err := syscall.Mkfifo(log, 0o600); err != nil {
		t.Fatal(err)
	}
	still, err := os.OpenFile(log, os.O_RDWR, 0) //nolint:gosec // the test's own
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = still.Close(); _ = m.Stop() }) // the disk is back: an engine that waits for it can end
	if err := m.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	for n := range 3000 { // about 300 KiB
		if _, err := m.Status(t.Context(), "nobody", Main); !errors.Is(err, ErrNotFound) {
			t.Fatalf("question %d: %v", n, err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := m.Answers(ctx); err != nil {
		t.Errorf("the engine does not answer: %v", err)
	}
	began := time.Now()
	if err := m.Stop(); err != nil || time.Since(began) > 5*time.Second {
		t.Errorf("Stop: %v after %v", err, time.Since(began))
	}
}
