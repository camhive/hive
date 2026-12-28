package video

import (
	"context"
	"log/slog"
	"os/exec"
	"runtime"
	"time"
)

// stopGrace is how long a stopped engine may take to close its segments. It
// needs a few milliseconds; ten seconds are for a disk that hardly answers.
// More would not fit: the camera pulls may take ten seconds to end before it,
// and hive-updater kills a hive that takes 30 (update.ExecRunner).
const stopGrace = 10 * time.Second

// startLimit is how long the engine may take to open its API. It needs about
// 40 ms of processor time, so less than two seconds with a fiftieth of a
// laptop's core; reading its 57 MB from a very slow SD card may take six. An
// engine that needs longer than the limit would never run, so there is room.
const startLimit = 30 * time.Second

// process is one run of the engine.
type process struct {
	cmd    *exec.Cmd
	stop   context.CancelFunc
	exited chan struct{} // closed when it has ended and was waited for
}

// startProcess starts the engine so that it cannot outlive the Hive
// (startWithHive) and ends in two steps: the signal to end, and grace later
// the kill, which no process survives.
//
// On Linux the kernel ends the engine when the thread that started it ends,
// not when the Hive does. So the engine gets a thread of its
// own that lasts as long as it: never unlocked, it runs nothing else.
//
// Its output goes to the log through a pipe.
func startProcess(binary, config, dir string, output *engineLog, grace time.Duration, log *slog.Logger) (*process, error) {
	ctx, stop := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, binary, config) //nolint:gosec // binary from validated config
	cmd.Dir = dir
	output.begin()
	cmd.Stdout, cmd.Stderr = output, output // the same one: one pipe, its lines in order
	cmd.Cancel = func() error { return askToEnd(cmd.Process) }
	cmd.WaitDelay = grace
	p := &process{cmd: cmd, stop: stop, exited: make(chan struct{})}
	started := make(chan error)
	go func() {
		runtime.LockOSThread()
		release, err := startWithHive(cmd, log)
		if err != nil {
			output.end()
			started <- err
			return
		}
		started <- nil
		_ = cmd.Wait() // it fails for every stopped engine, however it ended: the state says more
		release()
		output.end()
		log.Info("mediamtx exited", "state", cmd.ProcessState)
		close(p.exited)
	}()
	if err := <-started; err != nil {
		stop()
		return nil, err
	}
	return p, nil
}

// end asks the engine to end and returns once it has.
func (p *process) end() {
	p.stop()
	<-p.exited
}
