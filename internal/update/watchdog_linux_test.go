package update_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/camhive/hive/internal/testports"
	"github.com/camhive/hive/internal/update"
)

// Abort asks a child what it is doing before it ends it, and ends one that does
// not answer.
func TestAbortAsksThenKills(t *testing.T) {
	exe, _ := os.Executable()
	for mode, told := range map[string]bool{"graceful": true, "stopped": false} {
		t.Setenv("UPDATE_TEST_CHILD", "graceful")
		ready, wrote := &readyWriter{ch: make(chan struct{})}, &lockedBuffer{}
		r := update.ExecRunner{Args: []string{"-test.run=^$"}, Grace: 2 * time.Second, Stdout: ready, Stderr: wrote}
		p, err := r.Start(t.Context(), update.Version{}, exe)
		if err != nil {
			t.Fatal(err)
		}
		<-ready.ch
		child := childOf(t, exe)
		if mode == "stopped" {
			if err := syscall.Kill(child, syscall.SIGSTOP); err != nil {
				t.Fatal(err)
			}
		}
		if got := p.Abort(); got != told {
			t.Fatalf("%s: told %v", mode, got)
		}
		if err := syscall.Kill(child, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("%s: still there: %v", mode, err)
		}
		if p.Wait() == nil {
			t.Fatalf("%s: ended well", mode)
		}
		if strings.Contains(wrote.String(), "goroutine 1 ") != told {
			t.Fatalf("%s: wrote %.300q", mode, wrote.String())
		}
	}
}

// childOf is the one child of this process that runs exe.
func childOf(t *testing.T, exe string) int {
	t.Helper()
	var seen []string
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		_, after, _ := strings.Cut(string(stat), ") ")
		fields := strings.Fields(after) // state, parent, ...
		if len(fields) > 1 && fields[1] == strconv.Itoa(os.Getpid()) {
			// The command line, because a hive hides its exe link: it is not dumpable.
			line, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
			name, _, _ := strings.Cut(string(line), "\x00")
			if name == exe {
				return pid
			}
			seen = append(seen, name)
		}
	}
	t.Fatalf("no child runs %s, only %q", exe, seen)
	return 0
}

// #283 with a real hive: one that is stopped by its process id is ended and
// started again; one that says that a part of it stands still leaves what it was
// doing in its log directory. The times are short, the hive is not a fake.
func TestARealHiveThatStandsStillIsRestarted(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (builds the hive)")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	ports := testports.Get(t, 4)
	data := t.TempDir()
	if err := os.WriteFile(filepath.Join(data, "hive.yaml"), fmt.Appendf(nil,
		"listen_addr: 127.0.0.1:%d\ntls_listen_addr: \"\"\nengine_api_port: %d\nengine_webrtc_port: %d\nengine_webrtc_udp_port: %d\n",
		ports[0], ports[1], ports[2], ports[3]), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CAMHIVE_DATA_DIR", data)
	t.Setenv("CAMHIVE_UPDATER_DIR", t.TempDir()) // the hive reads the journal there
	bundle := t.TempDir()
	buildHive(t, bundle, "0.1.90")
	standIns(t, bundle)
	versions := update.OpenVersions(t.TempDir())
	if err := versions.Seed(v(t, "0.1.90"), bundle); err != nil {
		t.Fatal(err)
	}
	exe := versions.File(v(t, "0.1.90"), "hive")

	base := fmt.Sprintf("http://127.0.0.1:%d", ports[0])
	client := &http.Client{Timeout: time.Second}
	pulse := update.HTTPPulse(base, client)
	var stalls atomic.Bool
	answers := make(chan struct{}, 1000)
	reports := make(chan string, 8)
	sup := update.NewSupervisor(update.SupervisorConfig{
		Versions: versions, Runner: update.ExecRunner{Stdout: &lockedBuffer{}, Stderr: &lockedBuffer{}, Grace: 5 * time.Second},
		Health: update.HTTPHealth(base, client),
		Pulse: func(ctx context.Context) (update.Pulse, error) {
			p, err := pulse(ctx)
			if err == nil && stalls.Load() {
				p = update.Pulse{Stalled: "health", Seconds: 301}
			}
			if err == nil {
				answers <- struct{}{}
			}
			return p, err
		},
		Hive: "hv_e2e", Updater: v(t, "0.1.90"), Logger: slog.New(slog.NewTextHandler(t.Output(), nil)),
		HealthTimeout: time.Minute, Settle: time.Second, Probe: 250 * time.Millisecond, Restart: time.Second,
		Report: func(kind string, data map[string]any) {
			stalls.Store(false)
			raw, _ := json.Marshal(data)
			reports <- kind + " " + string(raw)
		},
	})
	done := make(chan struct{})
	go func() { defer close(done); sup.Run(ctx) }()
	defer func() { cancel(); <-done }()
	next := func() string {
		t.Helper()
		select {
		case r := <-reports:
			return r
		case <-ctx.Done():
			t.Fatal("timed out")
			return ""
		}
	}
	answered := func() {
		t.Helper()
		for len(answers) > 0 {
			<-answers
		}
		select {
		case <-answers:
		case <-ctx.Done():
			t.Fatal("the hive does not answer")
		}
	}

	answered()
	first := childOf(t, exe)
	if err := syscall.Kill(first, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	if r := next(); !strings.HasPrefix(r, "watchdog.restarted ") || !strings.Contains(r, `"killed":true`) || !strings.Contains(r, `"why":"no_answer"`) {
		t.Fatalf("stopped: %s", r)
	}
	if err := syscall.Kill(first, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("the hive that hung is still there: %v", err)
	}
	answered()
	if second := childOf(t, exe); second == first {
		t.Fatal("the same process")
	}
	stalls.Store(true)
	if r := next(); !strings.Contains(r, `"killed":false`) || !strings.Contains(r, `"part":"health"`) {
		t.Fatalf("stalled: %s", r)
	}
	answered()
	if raw, err := os.ReadFile(filepath.Join(data, "logs", "goroutines.last.txt")); err != nil || !strings.Contains(string(raw), "health.(*Monitor).Run") {
		t.Fatalf("what it was doing: %v, %.200s", err, raw)
	}
}
