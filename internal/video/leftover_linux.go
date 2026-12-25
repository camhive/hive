package video

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// look is what /proc says of a process.
type look struct {
	exe    string   // its program, whatever name it was started by
	args   []string // its command line
	here   bool     // its working directory is this engine's, the same directory and not only the same path
	parent string   // the name of its parent, which is init once the Hive that started it is gone
}

// isEngineOf reports whether the process is an engine that a Hive started
// with this configuration. Only a Hive writes that file, and only for its
// engine. The program may be another version's: an update leaves it behind too.
func (l look) isEngineOf(binary, config string) bool {
	return len(l.args) == 2 && l.args[1] == config && l.here &&
		filepath.Base(strings.TrimSuffix(l.exe, " (deleted)")) == filepath.Base(binary)
}

// hasHive reports whether the Hive that started the process still runs; self
// is the name of this one.
func (l look) hasHive(self string) bool { return l.parent == self }

// lookAt reads what /proc says of a process; false when it is not an engine
// started in dir with config. Who may read the links below /proc/<pid> may
// signal the process.
func (m *MediaMTX) lookAt(pid int, config string) (l look, ok bool) {
	proc := filepath.Join("/proc", strconv.Itoa(pid))
	raw, _ := os.ReadFile(filepath.Join(proc, "cmdline")) //nolint:gosec // of a process
	l.args = strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	if len(l.args) != 2 || l.args[1] != config { // nearly all of them
		return l, false
	}
	l.exe, _ = os.Readlink(filepath.Join(proc, "exe"))
	cwd, err := os.Stat(filepath.Join(proc, "cwd"))
	dir, derr := os.Stat(filepath.Dir(config))
	l.here = err == nil && derr == nil && os.SameFile(cwd, dir)
	_, parent := stateOf(pid)
	l.parent = nameOf(parent)
	return l, l.isEngineOf(m.Binary, config)
}

// stateOf is a process's state and its parent; "" when there is none.
func stateOf(pid int) (state, parent string) {
	stat, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	f := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:])) // the name before it may have any character
	if len(f) < 2 {
		return "", ""
	}
	return f[0], f[1]
}

func nameOf(pid string) string {
	name, _ := os.ReadFile(filepath.Join("/proc", pid, "comm")) //nolint:gosec // of a process
	return strings.TrimSpace(string(name))
}

// endLeftovers ends the engines that earlier Hives of this data directory
// left behind: they hold the ports. It fails when another Hive runs one now.
func (m *MediaMTX) endLeftovers(ctx context.Context, config string) error {
	all, err := os.ReadDir("/proc")
	if err != nil {
		return nil //nolint:nilerr // no /proc, no proof: a taken port is told
	}
	for _, e := range all {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if _, ok := m.lookAt(pid, config); !ok {
			continue
		}
		if err := m.endLeftover(ctx, pid, config); err != nil {
			return err
		}
	}
	return nil
}

// endLeftover ends one. The process is held before it is looked at again, so
// the signals go to the one that was seen, never to a later one with its id.
func (m *MediaMTX) endLeftover(ctx context.Context, pid int, config string) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer p.Release() //nolint:errcheck // nothing to do about it
	l, ok := m.lookAt(pid, config)
	if !ok {
		return nil // it ended
	}
	if l.hasHive(nameOf("self")) {
		return fmt.Errorf("video: another hive runs with the same data directory: its engine is process %d", pid)
	}
	m.log.Warn("ending the video engine that an earlier hive left behind", "pid", pid, "program", l.exe)
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		_ = p.Signal(sig) // it only fails when the process is gone
		if err := gone(ctx, p, m.StopGrace); err == nil {
			m.leftover(pid)
			return nil
		} else if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return fmt.Errorf("video: the engine an earlier hive left behind, process %d, does not end", pid)
}

// gone waits until a process that is no child of the Hive has ended.
func gone(ctx context.Context, p *os.Process, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		if errors.Is(p.Signal(syscall.Signal(0)), os.ErrProcessDone) || unclaimed(p.Pid) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// unclaimed reports whether a process has ended and its parent has not asked
// how, which the init of a small container never does. While other threads
// than the first still end, the process keeps its ports.
func unclaimed(pid int) bool {
	state, _ := stateOf(pid)
	threads, _ := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	return state == "Z" && len(threads) <= 1
}
