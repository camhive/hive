//go:build unix

package video

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/camhive/hive/internal/testports"
	"github.com/camhive/hive/internal/video/enginetest"
)

// standIn is an engine on the stand-in for MediaMTX, which behaves as said.
func standIn(t *testing.T, behaviour string) *MediaMTX {
	t.Helper()
	t.Setenv(enginetest.Env, behaviour)
	dir := t.TempDir()
	ports := testports.Get(t, 3)
	m, err := NewMediaMTX(MediaMTXConfig{Binary: enginetest.Install(t, dir), APIPort: ports[0], WebRTCPort: ports[1], WebRTCUDPPort: ports[2],
		WorkDir: filepath.Join(dir, "engine"), ArchiveDir: filepath.Join(dir, "archive"), StopGrace: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if pid := enginetest.PID(m.WorkDir); pid != 0 && runs(pid) {
			t.Errorf("the engine %d is still there after the test", pid)
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return m
}

func runs(pid int) bool { return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

// #233: once Stop has returned the engine is gone, after it had the time to
// close its segments.
func TestStopWaitsUntilTheEngineHasEnded(t *testing.T) {
	m := standIn(t, "")
	if err := m.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	pid := m.PID()
	if err := m.Stop(); err != nil {
		t.Fatal(err)
	}
	if runs(pid) {
		t.Error("Stop returned while the engine was alive")
	}
	if !enginetest.Finished(m.WorkDir) {
		t.Error("the engine was killed before it had closed its segments")
	}
	if err := m.Stop(); err != nil {
		t.Errorf("a second Stop: %v", err)
	}
}

func TestStopKillsAnEngineThatIgnoresTheSignal(t *testing.T) {
	m := standIn(t, enginetest.Deaf)
	if err := m.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	pid, began := m.PID(), time.Now()
	stopped := make(chan error)
	go func() { stopped <- m.Stop() }()
	eventually(t, "the engine out of use", func() bool { return m.PID() == 0 })
	if waited := time.Since(began); waited > m.StopGrace/2 {
		t.Errorf("the hive's calls wait %v for an engine that ends", waited)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if runs(pid) {
		t.Error("Stop returned while the engine was alive")
	}
	if took := time.Since(began); took < m.StopGrace || took > m.StopGrace+3*time.Second {
		t.Errorf("Stop took %v with a grace of %v", took, m.StopGrace)
	}
}

// A hive stopped while its engine still starts.
func TestAStartThatIsCancelledEndsTheEngineFirst(t *testing.T) {
	for _, behaviour := range []string{enginetest.Silent, enginetest.Silent + "," + enginetest.Deaf} {
		t.Run(behaviour, func(t *testing.T) {
			m := standIn(t, behaviour)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() {
				for enginetest.PID(m.WorkDir) == 0 {
					time.Sleep(5 * time.Millisecond)
				}
				cancel()
			}()
			if err := m.Start(ctx); !errors.Is(err, context.Canceled) {
				t.Errorf("Start: %v", err)
			}
			if runs(enginetest.PID(m.WorkDir)) {
				t.Error("Start returned while the engine was alive")
			}
			if behaviour == enginetest.Silent && !enginetest.Finished(m.WorkDir) {
				t.Error("the engine was not asked to end")
			}
		})
	}
}

// An engine that hangs before its API answers is ended, so that the next start
// can do better.
func TestAnEngineThatHangsAtItsStartIsEnded(t *testing.T) {
	for _, behaviour := range []string{enginetest.Silent, enginetest.Silent + "," + enginetest.Deaf} {
		t.Run(behaviour, func(t *testing.T) {
			m := standIn(t, behaviour)
			m.StartLimit = 500 * time.Millisecond
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if err := m.Start(ctx); err == nil || ctx.Err() != nil || !strings.Contains(err.Error(), "within 500ms") {
				t.Errorf("Start: %v", err)
			}
			if pid := enginetest.PID(m.WorkDir); pid == 0 || runs(pid) || m.PID() != 0 {
				t.Errorf("the engine %d runs: %v; in use: %d", pid, runs(pid), m.PID())
			}
			t.Setenv(enginetest.Env, "")
			if err := m.Start(ctx); err != nil {
				t.Errorf("the next start: %v", err)
			}
			_ = m.Stop()
		})
	}
}

// An engine that ends before its API answers is a failed start, not one to
// wait for.
func TestAnEngineThatEndsAtOnceIsAFailedStart(t *testing.T) {
	m := standIn(t, enginetest.Broken)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := m.Start(ctx); err == nil || ctx.Err() != nil {
		t.Errorf("Start: %v", err)
	}
	if m.PID() != 0 {
		t.Error("an engine is said to run")
	}
}
