//go:build unix

package ingest_test

import (
	"context"
	"errors"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/camhive/hive/internal/ingest"
)

// #290 with a real engine that records: stopped by its process id it is killed, for it
// does not hear that it shall end, and the next one records the camera again. The fourth
// time within the hour it is left as it is, and records on when it is woken.
func TestARealEngineThatIsFrozenIsReplacedAndRecordsAgain(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	hung := make(chan ingest.Hung, 4)
	l := runReal(t, ctx, ingest.Options{AskEvery: 100 * time.Millisecond, AskLimit: 300 * time.Millisecond, OnHung: func(h ingest.Hung) { hung <- h }})
	segments := func() int {
		all, _ := filepath.Glob(filepath.Join(l.archive, string(l.cam.ID), "main", "*.mp4"))
		return len(all)
	}
	freeze := func() int {
		t.Helper()
		pid := l.eng.PID() // this process's own child
		if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		return pid
	}
	for range 3 {
		before := segments()
		pid := freeze()
		if h := <-hung; h.Silent < 1500*time.Millisecond || h.Silent > 10*time.Second {
			t.Errorf("silent for %v", h.Silent)
		}
		waitFor(t, 20*time.Second, func() bool { return l.Down() == nil && l.ready(ctx) && segments() > before }, "recording again")
		if !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			t.Error("the frozen engine is still there")
		}
	}
	pid := freeze()
	waitFor(t, 20*time.Second, func() bool { return l.Down() != nil }, "why nothing is recorded")
	time.Sleep(3 * time.Second)
	if l.eng.PID() != pid || l.Down() == nil || len(l.Hangs().Restarts) != 3 {
		t.Errorf("the fourth time: engine %d, was %d; down %v; %+v", l.eng.PID(), pid, l.Down(), l.Hangs())
	}
	if err := syscall.Kill(pid, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 20*time.Second, func() bool { return l.Down() == nil && l.ready(ctx) }, "the engine that was woken")
}
