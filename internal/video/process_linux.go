package video

import (
	"log/slog"
	"os"
	"os/exec"
	"syscall"
)

// startWithHive has the kernel ask the engine to end when the Hive is killed:
// it closes its segments and leaves its ports to the next one.
func startWithHive(cmd *exec.Cmd, _ *slog.Logger) (release func(), err error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	return func() {}, cmd.Start()
}

func askToEnd(p *os.Process) error { return p.Signal(syscall.SIGTERM) }
