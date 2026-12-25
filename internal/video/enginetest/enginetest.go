// Package enginetest is a stand-in for MediaMTX in tests of how the Hive
// starts and ends its video engine (#233): the test's own binary under the
// engine's name. It answers the control API and records nothing.
package enginetest

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Env says how the stand-in behaves: Silent, Deaf and Broken, separated by
// commas.
const Env = "CAMHIVE_FAKE_ENGINE"

// What the stand-in can do wrong.
const (
	Silent = "silent" // its API never opens
	Deaf   = "deaf"   // it ignores the signal to end
	Broken = "broken" // it ends as soon as it starts
)

// Files it writes into its working directory.
const (
	pidFile      = "fake.pid"
	finishedFile = "fake.finished" // it was asked to end and took its time for it
)

// finishing is how long the stand-in takes to end, as the engine takes a
// moment to close its segments.
const finishing = 300 * time.Millisecond

func name() string {
	if runtime.GOOS == "windows" {
		return "mediamtx.exe"
	}
	return "mediamtx"
}

// Main is for TestMain: in a process started as the engine it is the
// stand-in and does not return.
func Main() {
	if filepath.Base(os.Args[0]) == name() {
		os.Exit(run(os.Args[1], os.Getenv(Env)))
	}
}

func run(config, behaviour string) int {
	if strings.Contains(behaviour, Broken) {
		return 1
	}
	asked := make(chan os.Signal, 1)
	signal.Notify(asked, os.Interrupt, syscall.SIGTERM)
	_ = os.Remove(finishedFile)
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return 1
	}
	if !strings.Contains(behaviour, Silent) {
		if err := serve(config); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	forgotten := time.After(5 * time.Minute) // by a test that was killed
	for ended := false; !ended; {
		select {
		case <-asked:
			ended = !strings.Contains(behaviour, Deaf)
		case <-forgotten:
			return 1
		}
	}
	time.Sleep(finishing)
	if err := os.WriteFile(finishedFile, nil, 0o600); err != nil {
		return 1
	}
	return 0
}

// serve answers the control API at the address in config.
func serve(config string) error {
	raw, err := os.ReadFile(config) //nolint:gosec // the test's own file
	if err != nil {
		return err
	}
	_, rest, _ := strings.Cut(string(raw), "apiAddress: ")
	addr, _, _ := strings.Cut(rest, "\n")
	ln, err := net.Listen("tcp", addr) //nolint:noctx // for the life of the process
	if err != nil {
		return err
	}
	go func() {
		_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{}") })) //nolint:gosec // loopback, in a test
	}()
	return nil
}

// Install puts the stand-in into dir and returns its path.
func Install(t testing.TB, dir string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name())
	if os.Link(self, path) == nil {
		return path
	}
	raw, err := os.ReadFile(self) //nolint:gosec // this test's binary
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o755); err != nil { //nolint:gosec // an executable
		t.Fatal(err)
	}
	return path
}

// PID is the process id of the stand-in that last started in workDir; 0 while
// none has.
func PID(workDir string) int {
	raw, _ := os.ReadFile(filepath.Join(workDir, pidFile)) //nolint:gosec // the test's own directory
	pid, _ := strconv.Atoi(string(raw))
	return pid
}

// Finished reports whether that one ended by itself after it was asked to.
func Finished(workDir string) bool {
	_, err := os.Stat(filepath.Join(workDir, finishedFile))
	return err == nil
}
