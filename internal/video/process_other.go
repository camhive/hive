//go:build !linux && !windows

package video

import (
	"log/slog"
	"os"
	"os/exec"
	"syscall"
)

// startWithHive: nothing here ends the engine of a killed Hive.
func startWithHive(cmd *exec.Cmd, _ *slog.Logger) (release func(), err error) {
	return func() {}, cmd.Start()
}

func askToEnd(p *os.Process) error { return p.Signal(syscall.SIGTERM) }
