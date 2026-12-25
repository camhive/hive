package video

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

// startWithHive puts the engine into a job object that Windows ends with its
// last handle, which is the Hive's: also when the Hive is terminated, as
// hive-updater does it at every stop and update. An engine without the job
// records all the same.
func startWithHive(cmd *exec.Cmd, log *slog.Logger) (release func(), err error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	job, err := jobOf(cmd.Process.Pid)
	if err != nil {
		log.Warn("a hive that is terminated would leave its video engine behind", "err", err)
		return func() {}, nil
	}
	return func() { _ = windows.CloseHandle(job) }, nil
}

// jobOf makes a job object of the process that ends with the handle.
func jobOf(pid int) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("job object: %w", err)
	}
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE},
	}
	_, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))) //nolint:gosec // the call takes the structure's address
	if err == nil {
		err = assign(job, pid)
	}
	if err != nil {
		return 0, errors.Join(fmt.Errorf("job object: %w", err), windows.CloseHandle(job))
	}
	return job, nil
}

func assign(job windows.Handle, pid int) error {
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid)) //nolint:gosec // a process id
	if err != nil {
		return err
	}
	return errors.Join(windows.AssignProcessToJobObject(job, process), windows.CloseHandle(process))
}

// askToEnd ends the engine at once: Windows has no signal for a process
// without a console. Its files are written in fragments of a second, so at
// most the last second is lost.
func askToEnd(p *os.Process) error { return p.Kill() }
