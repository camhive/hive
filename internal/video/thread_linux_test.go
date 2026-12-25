package video

import (
	"runtime"
	"strings"
	"testing"
)

// The kernel signals the engine when the thread that started it ends, so a
// thread that the Go runtime ends would stop the recording. That hardly ever
// happens, so this looks at the lock itself.
func TestTheThreadThatStartedTheEngineIsHeld(t *testing.T) {
	m := standIn(t, "")
	if err := m.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Stop() }()
	stacks := make([]byte, 1<<20)
	stacks = stacks[:runtime.Stack(stacks, true)]
	for _, g := range strings.Split(string(stacks), "\n\n") {
		if state, _, _ := strings.Cut(g, "\n"); strings.Contains(g, "video.startProcess.func") && strings.Contains(g, "(*Cmd).Wait") {
			if !strings.Contains(state, "locked to thread") {
				t.Errorf("the goroutine that waits for the engine: %s", state)
			}
			return
		}
	}
	t.Error("no goroutine waits for the engine")
}
