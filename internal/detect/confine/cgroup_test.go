//go:build linux

package confine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// kernel is a control group tree in a temporary directory that keeps the
// rules of cgroup v2 that matter here: a process is in one group; a group
// whose children have controllers holds no process; a child has the memory
// files only when its parent hands the controller down.
type kernel struct {
	t       *testing.T
	group   // the one under test
	service string
	log     []string         // what was asked of it
	fail    map[string]error // of a write or a mkdir, by "<path below the service> <value>"
	forks   int              // processes that appear in the service's own group while it is emptied
}

const service = "camhive-hive.service"

func newKernel(t *testing.T, own string, pids ...int) *kernel {
	t.Helper()
	fs := t.TempDir()
	k := &kernel{t: t, service: filepath.Join(fs, "system.slice", service), fail: map[string]error{}}
	k.group = group{fs: fs, proc: filepath.Join(t.TempDir(), "cgroup"), service: service, delegated: func(string) bool { return true }, write: k.set, mkdir: k.make}
	k.put(filepath.Join(fs, "cgroup.controllers"), "cpu memory pids\n")
	if err := os.MkdirAll(k.service, 0o755); err != nil {
		t.Fatal(err)
	}
	k.populate(k.service, "cpu memory pids")
	k.put(filepath.Join(k.service, "cgroup.procs"), lines(pids))
	k.put(k.proc, "0::"+own+"\n")
	return k
}

func lines(pids []int) string {
	var b strings.Builder
	for _, p := range pids {
		fmt.Fprintln(&b, p)
	}
	return b.String()
}

func (k *kernel) put(path, content string) {
	k.t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		k.t.Fatal(err)
	}
}

func (k *kernel) populate(dir, controllers string) {
	k.put(filepath.Join(dir, "cgroup.controllers"), controllers+"\n")
	k.put(filepath.Join(dir, "cgroup.subtree_control"), "\n")
	k.put(filepath.Join(dir, "cgroup.procs"), "")
	if strings.Contains(controllers, "memory") {
		k.put(filepath.Join(dir, "memory.max"), "max\n")
		k.put(filepath.Join(dir, "memory.swap.max"), "max\n")
	}
}

func (k *kernel) read(name string) string {
	raw, err := os.ReadFile(filepath.Join(k.service, name))
	if err != nil {
		k.t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

func (k *kernel) asked(path, value string) error {
	rel, err := filepath.Rel(k.service, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		k.t.Errorf("touched %s, outside the service's own group", path)
	}
	what := strings.TrimSpace(rel + " " + value)
	k.log = append(k.log, what)
	return k.fail[what]
}

func (k *kernel) make(dir string) error {
	if err := k.asked(dir, ""); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	k.populate(dir, k.read("cgroup.subtree_control"))
	return nil
}

func (k *kernel) set(path, value string) error {
	if err := k.asked(path, value); err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		return err
	}
	switch filepath.Base(path) {
	case "cgroup.procs":
		return k.move(path, value)
	case "cgroup.subtree_control":
		if k.read("cgroup.procs") != "" {
			return syscall.EBUSY
		}
		value = strings.TrimPrefix(value, "+")
		for _, child := range []string{"main", "detect"} { // the files appear in the children that are there
			if dir := filepath.Join(k.service, child); os.WriteFile(filepath.Join(dir, "cgroup.controllers"), []byte(value), 0o600) == nil {
				k.put(filepath.Join(dir, "memory.max"), "max\n")
				k.put(filepath.Join(dir, "memory.swap.max"), "max\n")
			}
		}
	}
	k.put(path, value+"\n")
	return nil
}

func (k *kernel) move(to, pid string) error {
	if k.forks > 0 {
		k.forks--
		k.put(filepath.Join(k.service, "cgroup.procs"), k.read("cgroup.procs")+"\n"+strconv.Itoa(9000+k.forks)+"\n")
	}
	from := strings.Fields(k.read("cgroup.procs"))
	i := slices.Index(from, pid)
	if i < 0 {
		return syscall.ESRCH
	}
	k.put(filepath.Join(k.service, "cgroup.procs"), strings.Join(slices.Delete(from, i, i+1), "\n"))
	raw, _ := os.ReadFile(to)
	k.put(to, string(raw)+pid+"\n")
	return nil
}

// wantDivided: everything of the service is in main, and detect is empty and
// capped.
func (k *kernel) wantDivided(dir string, pids ...string) {
	k.t.Helper()
	main := strings.Fields(k.read("main/cgroup.procs"))
	slices.Sort(main)
	if dir != filepath.Join(k.service, "detect") || !slices.Equal(main, pids) || k.read("cgroup.procs") != "" || k.read("detect/cgroup.procs") != "" ||
		k.read("detect/memory.max") != "314572800" || k.read("detect/memory.swap.max") != "0" || k.read("main/memory.max") != "max" {
		k.t.Errorf("%s\nmain %v, own %q, detect: %q max %s swap %s; main's max %s\nasked: %q", dir, main, k.read("cgroup.procs"), k.read("detect/cgroup.procs"),
			k.read("detect/memory.max"), k.read("detect/memory.swap.max"), k.read("main/memory.max"), k.log)
	}
}

func TestTheServicesGroupIsDividedInOrder(t *testing.T) {
	k := newKernel(t, "/system.slice/"+service, 100, 101, 102)
	dir, err := k.divide()
	if err != nil {
		t.Fatal(err)
	}
	k.wantDivided(dir, "100", "101", "102")
	want := []string{
		"main", "main/cgroup.procs 100", "main/cgroup.procs 101", "main/cgroup.procs 102",
		"cgroup.subtree_control +memory", "detect", "detect/memory.max 314572800", "detect/memory.swap.max 0",
	}
	if !slices.Equal(k.log, want) {
		t.Errorf("asked %q\nwant %q", k.log, want)
	}
	// The next start, by this hive or by the one an update brought: it is in
	// main already, and nothing moves.
	k.put(k.proc, "0::/system.slice/"+service+"/main\n")
	k.log = nil
	if dir, err = k.divide(); err != nil {
		t.Fatal(err)
	}
	k.wantDivided(dir, "100", "101", "102")
	if strings.Contains(strings.Join(k.log, "\n"), "main/cgroup.procs") {
		t.Errorf("moved again: %q", k.log)
	}
}

// Processes come and go while the group is emptied.
func TestProcessesThatStartOrEndMeanwhile(t *testing.T) {
	k := newKernel(t, "/system.slice/"+service, 100, 101)
	k.forks = 2
	k.fail["main/cgroup.procs 101"] = syscall.ESRCH
	write := k.write
	k.write = func(path, value string) error {
		err := write(path, value)
		if value == "101" { // it has ended
			k.put(filepath.Join(k.service, "cgroup.procs"), strings.ReplaceAll(k.read("cgroup.procs"), "101", ""))
		}
		return err
	}
	dir, err := k.divide()
	if err != nil {
		t.Fatal(err)
	}
	k.wantDivided(dir, "100", "9000", "9001")
}

func TestWhereThereIsNoGroupToDivide(t *testing.T) {
	own := "/system.slice/" + service
	for name, c := range map[string]struct {
		change func(k *kernel)
		says   string
		moved  bool // the processes were moved before it failed, which harms nothing
	}{
		"cgroup v1":             {func(k *kernel) { k.put(k.proc, "4:memory:/x\n1:name=systemd:/x\n") }, "v2", false},
		"v1 and v2 together":    {func(k *kernel) { _ = os.Remove(filepath.Join(k.fs, "cgroup.controllers")) }, "v2", false},
		"no /proc":              {func(k *kernel) { _ = os.Remove(k.proc) }, "no such file", false},
		"a terminal's session":  {func(k *kernel) { k.put(k.proc, "0::/user.slice/user-0.slice/session-3.scope\n") }, "not the service's", false},
		"a container's root":    {func(k *kernel) { k.put(k.proc, "0::/\n") }, "not the service's", false},
		"another main":          {func(k *kernel) { k.put(k.proc, "0::/system.slice/other.service/main\n") }, "not the service's", false},
		"no Delegate=yes":       {func(k *kernel) { k.delegated = func(string) bool { return false } }, "Delegate", false},
		"no memory controller":  {func(k *kernel) { k.put(filepath.Join(k.service, "cgroup.controllers"), "cpu pids\n") }, "memory controller", false},
		"main not made":         {func(k *kernel) { k.fail["main"] = syscall.EROFS }, "read-only", false},
		"a process that stays":  {func(k *kernel) { k.fail["main/cgroup.procs 101"] = syscall.EPERM }, "not permitted", true},
		"processes without end": {func(k *kernel) { k.forks = 1 << 20 }, "processes", true},
		"controller refused":    {func(k *kernel) { k.fail["cgroup.subtree_control +memory"] = syscall.EINVAL }, "invalid", true},
		"detect not made":       {func(k *kernel) { k.fail["detect"] = syscall.EAGAIN }, "unavailable", true},
		"no cap":                {func(k *kernel) { k.fail["detect/memory.max 314572800"] = syscall.EACCES }, "denied", true},
		"no swap accounting":    {func(k *kernel) { k.fail["detect/memory.swap.max 0"] = os.ErrNotExist }, "not exist", true},
	} {
		t.Run(name, func(t *testing.T) {
			k := newKernel(t, own, 100, 101)
			c.change(k)
			dir, err := k.divide()
			if err == nil || dir != "" || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("%q, %v; want %q", dir, err, c.says)
			}
			if !c.moved && len(k.log) > 1 {
				t.Errorf("changed the group of a service it cannot divide: %q", k.log)
			}
		})
	}
}

// A process that appears between the last look and the switch of the
// controller is moved too.
func TestTheControllerIsTriedAgainAfterAStraggler(t *testing.T) {
	k := newKernel(t, "/system.slice/"+service, 100)
	write, late := k.write, true
	k.write = func(path, value string) error {
		if value == "+memory" && late {
			late = false
			k.put(filepath.Join(k.service, "cgroup.procs"), "200\n")
		}
		return write(path, value)
	}
	dir, err := k.divide()
	if err != nil {
		t.Fatal(err)
	}
	k.wantDivided(dir, "100", "200")
}

// systemd marks a group it has handed over; only the mark counts.
func TestDelegatedIsWhatSystemdMarked(t *testing.T) {
	dir := t.TempDir()
	if delegated(dir) {
		t.Fatal("without the mark")
	}
	for value, want := range map[string]bool{"0": false, "1": true} {
		if err := unix.Setxattr(dir, "user.delegate", []byte(value), 0); errors.Is(err, unix.ENOTSUP) {
			t.Skip("no extended attributes here")
		} else if err != nil {
			t.Fatal(err)
		}
		if delegated(dir) != want {
			t.Errorf("marked %q", value)
		}
	}
}
