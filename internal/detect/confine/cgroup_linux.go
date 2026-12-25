package confine

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/camhive/hive/internal/detect"
)

// group is the control group (cgroup v2) of the hive's service, which
// systemd leaves to the hive with Delegate=yes. The kernel allows processes
// only in the leaves of a tree that hands controllers down, so everything
// the service runs moves into a child, main, before the sibling for the
// sidecar, detect, can have a cap.
//
// write and mkdir change the tree; the tests put a kernel of their own there.
type group struct {
	fs        string // where the tree is mounted: "/sys/fs/cgroup"
	proc      string // which group this process is in: "/proc/self/cgroup"
	service   string // the name of the service's group
	delegated func(dir string) bool
	write     func(file, value string) error
	mkdir     func(dir string) error
}

// serviceUnit is the hive's service as `hive install` and the packages name it.
const serviceUnit = "camhive-hive.service"

var systemGroup = group{
	fs: "/sys/fs/cgroup", proc: "/proc/self/cgroup", service: serviceUnit, delegated: delegated,
	write: func(file, value string) error {
		f, err := os.OpenFile(file, os.O_WRONLY, 0) //nolint:gosec // a file of the service's own control group
		if err != nil {
			return err
		}
		_, err = f.WriteString(value)
		return errors.Join(err, f.Close())
	},
	mkdir: func(dir string) error { return os.Mkdir(dir, 0o755) }, //nolint:gosec // as the kernel's own
}

// delegated reports whether systemd has left the group dir to its service. It
// marks it so; systemd before 251 has only the attribute that root alone reads.
func delegated(dir string) bool {
	for _, mark := range []string{"user.delegate", "trusted.delegate"} {
		value := make([]byte, 8)
		if n, err := unix.Getxattr(dir, mark, value); err == nil && string(value[:n]) == "1" {
			return true
		}
	}
	return false
}

// divide makes the group for the sidecar and returns its directory. Every
// step may have been done before, by this hive or by the one before an
// update. It changes nothing before it knows that the group is the service's
// to divide; a failure after that leaves the processes where they run as well.
func (g group) divide() (string, error) {
	own, err := g.find()
	if err != nil {
		return "", err
	}
	if err := g.child(own, "main"); err != nil {
		return "", err
	}
	if err := g.enable(own); err != nil {
		return "", err
	}
	if err := g.child(own, "detect"); err != nil {
		return "", err
	}
	dir := filepath.Join(own, "detect")
	if err := g.cap(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// find is the service's group: the one this process is in, or its parent when
// it was moved into main already.
func (g group) find() (string, error) {
	raw, err := os.ReadFile(g.proc)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(g.fs, "cgroup.controllers")); err != nil {
		return "", errors.New("the system does not use cgroup v2 alone")
	}
	name, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "0::")
	if !ok {
		return "", errors.New("the system does not use cgroup v2")
	}
	if path.Base(name) == "main" {
		name = path.Dir(name)
	}
	dir := filepath.Join(g.fs, name)
	switch {
	case path.Base(name) != g.service:
		return "", fmt.Errorf("the hive runs in the control group %s, not the service's", name)
	case !g.delegated(dir):
		return "", errors.New("the service has no Delegate=yes, or was not restarted since")
	}
	controllers, err := os.ReadFile(filepath.Join(dir, "cgroup.controllers")) //nolint:gosec // see systemGroup
	if err != nil {
		return "", err
	}
	if !slices.Contains(strings.Fields(string(controllers)), "memory") {
		return "", errors.New("the kernel has no memory controller switched on")
	}
	return dir, nil
}

func (g group) child(own, name string) error {
	if err := g.mkdir(filepath.Join(own, name)); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

// tries is how often a step is done again because processes started meanwhile.
const tries = 20

// enable empties the service's own group into main and hands the memory
// controller down to the children. The kernel refuses that as long as the
// group holds a process.
func (g group) enable(own string) error {
	var err error
	for range tries {
		if err = g.empty(own); err != nil {
			return err
		}
		if err = g.write(filepath.Join(own, "cgroup.subtree_control"), "+memory"); !errors.Is(err, syscall.EBUSY) {
			break
		}
	}
	return err
}

// empty moves every process of the group into its child main. What a process
// in main starts is in main too.
func (g group) empty(own string) error {
	var failed error
	for range tries {
		raw, err := os.ReadFile(filepath.Join(own, "cgroup.procs")) //nolint:gosec // see systemGroup
		if err != nil {
			return err
		}
		pids := strings.Fields(string(raw))
		if len(pids) == 0 {
			return nil
		}
		failed = nil
		for _, pid := range pids {
			if err := g.write(filepath.Join(own, "main", "cgroup.procs"), pid); err != nil { // one that has ended is not listed again
				failed = fmt.Errorf("process %s: %w", pid, err)
			}
		}
	}
	if failed == nil {
		failed = errors.New("processes keep starting in it")
	}
	return failed
}

// cap limits the memory of what runs in dir to what the sidecar may hold.
func (g group) cap(dir string) error {
	if err := g.write(filepath.Join(dir, "memory.max"), strconv.Itoa(detect.MaxMemory)); err != nil {
		return err
	}
	return g.write(filepath.Join(dir, "memory.swap.max"), "0")
}
