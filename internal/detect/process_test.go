//go:build linux

package detect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/camhive/hive/internal/events"
)

// logged is a logger's output, readable while others write.
type logged struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logged) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logged) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func self(t testing.TB) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// fakeStart is how the tests start the fake sidecar.
func fakeStart(t testing.TB, mode string) (starter, *logged) {
	log := &logged{}
	return starter{
		binary: self(t), model: "/fake-" + mode, startIn: 20 * time.Second, deadline: 10 * time.Second, memory: 1 << 30,
		log: slog.New(slog.NewTextHandler(log, nil)),
	}, log
}

func spawn(t testing.TB, s starter) *process {
	t.Helper()
	p, err := s.spawn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.end(context.Canceled) })
	return p
}

func ready4(t testing.TB, mode string, change func(*starter)) (*process, *logged) {
	t.Helper()
	s, log := fakeStart(t, mode)
	if change != nil {
		change(&s)
	}
	p := spawn(t, s)
	if err := p.handshake(); err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	return p, log
}

func say4(p *process, picture string) (answer, error) {
	return p.judge(request{codec: codecH264, payload: []byte(picture)})
}

// gone reports whether no process of this id runs any more.
func gone(pid int) bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

func TestSidecarAnswers(t *testing.T) {
	p, _ := ready4(t, "ok", nil)
	a, err := say4(p, "person 0.7")
	if err != nil || a.best == nil || a.best.score != 0.7 {
		t.Fatalf("%+v, %v", a, err)
	}
	if a, err := say4(p, "refuse decode_failed"); err != nil || a.refused != "decode_failed" {
		t.Fatalf("%+v, %v", a, err)
	}
	if a, err := say4(p, "nobody\n"+strings.Repeat("x", 3<<20)); err != nil || a.best != nil { // far more than a pipe holds
		t.Fatalf("%+v, %v", a, err)
	}
	p.lastID = math.MaxUint32 // the next id is not 0, which the protocol forbids
	if a, err := say4(p, "nobody"); err != nil || a.refused != "" {
		t.Fatalf("%+v, %v", a, err)
	}
	if cpu := p.cpu(); cpu <= 0 || cpu > time.Minute {
		t.Errorf("%v of CPU used", cpu)
	}
	if err := p.end(context.Canceled); !errors.Is(err, context.Canceled) {
		t.Errorf("ended: %v", err)
	}
	if !gone(p.pid()) {
		t.Error("the process is still there")
	}
	if cpu := p.cpu(); cpu <= 0 || cpu > time.Minute {
		t.Errorf("%v of CPU used, asked after its end", cpu)
	}
	if _, err := p.out.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
		t.Errorf("its pipe stays open: %v", err)
	}
}

func TestAnAnswerAtTheDeadlineIsTooLate(t *testing.T) {
	p, _ := ready4(t, "ok", nil)
	err := p.within(50*time.Millisecond, func() error {
		<-p.exited() // the sidecar was killed while the answer was read
		return nil
	})
	if !errors.Is(err, errDeadline) {
		t.Fatal(err)
	}
	if err := p.end(errMalformed); !errors.Is(err, errDeadline) {
		t.Fatalf("%v is not the first cause", err)
	}
}

func TestSidecarThatDoesNotStart(t *testing.T) {
	for mode, c := range map[string]struct {
		want error
		says string
	}{
		"silent":     {errDeadline, ""},
		"exit1":      {errEnded, "exit code 1: the start failed"},
		"sigsys":     {errEnded, "bad system call"},
		"protocol2":  {errProtocol, ""},
		"unconfined": {errUnconfined, ""},
		"selftest":   {errSelfTest, "person at 0.1"},
	} {
		t.Run(mode, func(t *testing.T) {
			s, log := fakeStart(t, mode)
			if mode == "silent" {
				s.startIn = 200 * time.Millisecond
			}
			p := spawn(t, s)
			err := p.end(p.handshake())
			if !errors.Is(err, c.want) || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("%v, want %v %q", err, c.want, c.says)
			}
			if !gone(p.pid()) {
				t.Fatal("the process is still there")
			}
			if mode == "exit1" && !strings.Contains(log.String(), "no such model") {
				t.Errorf("the reason on stderr is not in the log: %s", log)
			}
			if strings.Contains(log.String(), "attack") {
				t.Errorf("called an attack before the ready message: %s", log)
			}
		})
	}
}

func TestSidecarThatIsNotThere(t *testing.T) {
	s, _ := fakeStart(t, "ok")
	s.binary = filepath.Join(t.TempDir(), "camhive-detect")
	if _, err := s.spawn(t.Context()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestUnconfinedSidecarRunsOnlyWithTheLoggedOverride(t *testing.T) {
	if unconfinedBuild {
		t.Fatal("this build runs an unconfined sidecar: the tag camhive_detect_unconfined is set")
	}
	_, log := ready4(t, "unconfined", func(s *starter) { s.unconfined = true })
	if !strings.Contains(log.String(), "level=WARN") || !strings.Contains(log.String(), "without its confinement") {
		t.Fatalf("not logged: %s", log)
	}
}

func TestEveryEndOfASidecarIsToldApart(t *testing.T) {
	for picture, c := range map[string]struct {
		want error
		says string
	}{
		"hang":        {errDeadline, ""},
		"late 700ms":  {errDeadline, ""},
		"wrongid":     {errMalformed, ""},
		"garbage":     {errMalformed, ""},
		"oversized":   {errMalformed, ""},
		"internal":    {errGaveUp, "out of memory"},
		"exit 0":      {errEnded, "exit code 0: nobody ended it"},
		"exit 1":      {errEnded, "exit code 1: the start failed"},
		"exit 2":      {errEnded, "exit code 2: it lost step"},
		"exit 3":      {errEnded, "exit code 3: an internal failure"},
		"exit 7":      {errEnded, "exit code 7: unknown"},
		"signal SEGV": {errEnded, "crashed: segmentation fault"},
		"signal KILL": {errEnded, "crashed: killed"},
		"signal SYS":  {errEnded, "crashed: bad system call"},
		"cut":         {errEnded, "crashed: segmentation fault"},
		"cutexit":     {errEnded, "inside an answer"},
		"mute":        {errMalformed, "closed its pipe"},
	} {
		t.Run(picture, func(t *testing.T) {
			p, log := ready4(t, "ok", nil)
			if c.want == errDeadline { //nolint:errorlint // the table's own value
				p.deadline = 200 * time.Millisecond
			}
			_, err := say4(p, picture)
			if err == nil {
				t.Fatal("an answer")
			}
			err = p.end(err)
			if !errors.Is(err, c.want) || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("%v, want %v %q", err, c.want, c.says)
			}
			if !gone(p.pid()) {
				t.Fatal("the process is still there")
			}
			attack := strings.Contains(log.String(), "level=ERROR") && strings.Contains(log.String(), "possible attack")
			if attack != (picture == "signal SYS") {
				t.Errorf("logged as an attack: %v\n%s", attack, log)
			}
		})
	}
}

func TestAHungSidecarThatDoesNotEvenRead(t *testing.T) {
	p, _ := ready4(t, "ok", nil)
	p.deadline = 300 * time.Millisecond
	if err := syscall.Kill(p.pid(), syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	_, err := say4(p, "nobody\n"+strings.Repeat("x", 1<<20)) // the pipe is full long before
	if err := p.end(err); !errors.Is(err, errDeadline) {
		t.Fatal(err)
	}
	if d := time.Since(began); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestASidecarThatDiesIdleIsNoticed(t *testing.T) {
	p, log := ready4(t, "ok", nil)
	if _, err := say4(p, "later SYS"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.exited():
	case <-time.After(10 * time.Second):
		t.Fatal("not noticed")
	}
	if err := p.end(errClosed); !errors.Is(err, errEnded) || !strings.Contains(log.String(), "possible attack") {
		t.Fatalf("%v\n%s", err, log)
	}
}

func TestSidecarIsKilledAboveItsMemoryLimit(t *testing.T) {
	p, _ := ready4(t, "ok", func(s *starter) { s.memory = 200 << 20 })
	if _, err := say4(p, "eat 1"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.exited():
		t.Fatal("killed under the limit")
	case <-time.After(1200 * time.Millisecond): // it was looked at once
	}
	_, _ = say4(p, "eat 250") // it may be killed before it answers
	select {
	case <-p.exited():
	case <-time.After(5 * time.Second):
		t.Fatal("still running above its limit")
	}
	if err := p.end(errClosed); !errors.Is(err, errMemory) {
		t.Fatal(err)
	}
}

func TestSidecarGetsNothingFromTheHive(t *testing.T) {
	t.Setenv("CAMHIVE_SECRET", "x")
	secret := filepath.Join(t.TempDir(), "hive.key")
	fd, err := syscall.Open(secret, syscall.O_CREAT|syscall.O_RDWR, 0o600) // without O_CLOEXEC, as a C library or a parent leaves it
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	p, _ := ready4(t, "ok", nil)
	proc := fmt.Sprintf("/proc/%d/", p.pid())
	if env, err := os.ReadFile(proc + "environ"); err != nil || string(env) != "MALLOC_ARENA_MAX=2\x00" {
		t.Errorf("environment %q, %v", env, err)
	}
	if dir, err := os.Readlink(proc + "cwd"); err != nil || dir != "/" {
		t.Errorf("works in %s, %v: that keeps a disk busy", dir, err)
	}
	fds, err := os.ReadDir(proc + "fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fds {
		to, _ := os.Readlink(proc + "fd/" + f.Name())
		if to == secret {
			t.Errorf("descriptor %s is the hive's %s", f.Name(), to)
		}
		if n, _ := strconv.Atoi(f.Name()); n <= 2 && !strings.HasPrefix(to, "pipe:") {
			t.Errorf("descriptor %s is %s, not a pipe", f.Name(), to)
		}
	}
}

// nices is the nice value of each thread of a process.
func nices(t *testing.T, pid int) map[string]string {
	t.Helper()
	tasks, err := filepath.Glob(fmt.Sprintf("/proc/%d/task/*", pid))
	if err != nil || len(tasks) == 0 {
		t.Fatalf("no threads of %d: %v", pid, err)
	}
	n := map[string]string{}
	for _, task := range tasks {
		if stat, err := os.ReadFile(task + "/stat"); err == nil { // else the thread is gone
			n[filepath.Base(task)] = strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))[16] // field 19
		}
	}
	return n
}

// The sidecar is nice from its first moment, in every thread, and nothing of
// the Hive is but the thread that waits for it, which ends with it. The Hive's
// own value is not 0 when the tests themselves run at a lower priority; a
// thread the Go runtime adds meanwhile has it too.
func TestTheSidecarIsNiceAndTheHiveIsNot(t *testing.T) {
	before := nices(t, os.Getpid())
	own := 19 // the lowest of all: this very thread may be one a sidecar was started on
	for _, nice := range before {
		n, err := strconv.Atoi(nice)
		if err != nil {
			t.Fatal(err)
		}
		own = min(own, n)
	}
	lowered := func() (threads []string) {
		for thread, nice := range nices(t, os.Getpid()) {
			if nice != strconv.Itoa(own) && before[thread] != nice {
				threads = append(threads, thread)
			}
		}
		return threads
	}
	p, _ := ready4(t, "ok", nil)
	for thread, nice := range nices(t, p.pid()) {
		if nice != strconv.Itoa(max(own, niceness)) {
			t.Errorf("the sidecar's thread %s has the nice value %s", thread, nice)
		}
	}
	if own >= niceness {
		return // the thread that waits has no other value than the rest
	}
	if l := lowered(); len(l) != 1 {
		t.Fatalf("threads of the Hive at a lower priority: %v, want one", l)
	}
	_ = p.end(context.Canceled)
	until(t, 5*time.Second, func() bool {
		l := lowered()
		return len(l) == 0 || l[0] == strconv.Itoa(os.Getpid()) // Go parks a program's first thread for good instead
	}, "the thread ends with the sidecar")
}

// Pdeathsig depends on it: the kernel sends it when the thread ends that
// started the sidecar.
func TestTheThreadThatStartedTheSidecarIsHeld(t *testing.T) {
	ready4(t, "ok", nil)
	var stacks bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&stacks, 2)
	for g := range strings.SplitSeq(stacks.String(), "\n\n") {
		if state, _, _ := strings.Cut(g, "\n"); strings.Contains(g, "exec.(*Cmd).Wait") {
			if !strings.Contains(state, "locked to thread") {
				t.Fatalf("not held:\n%s", g)
			}
			return
		}
	}
	t.Fatalf("nobody waits for the sidecar:\n%s", &stacks)
}

func TestARootHiveNeedsAUserForTheSidecar(t *testing.T) {
	root, other := func() int { return 0 }, func() int { return 1000 }
	for name, c := range map[string]struct {
		euid func() int
		user *User
		want error
	}{
		"root, no user":         {root, nil, ErrRoot},
		"root, a user":          {root, &User{UID: 990, GID: 991}, nil},
		"root, root again":      {root, &User{UID: 0, GID: 991}, ErrRoot},
		"root, root's group":    {root, &User{UID: 990, GID: 0}, ErrRoot},
		"not root, no user":     {other, nil, nil},
		"not root, a user":      {other, &User{UID: 990, GID: 991}, ErrUser},
		"not root, asks for it": {other, &User{}, ErrRoot},
	} {
		d, err := New(Config{euid: c.euid, User: c.user, Binary: self(t), Model: "/fake-ok", Sink: &sinkOf{}})
		if err == nil {
			d.Close()
		}
		if !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	user := &User{UID: 990, GID: 991}
	cfg := Config{euid: root, User: user, Binary: self(t)}
	cfg.applyDefaults()
	if s, err := newStarter(cfg); err != nil || s.user != user || s.memory != 300<<20 || s.addressSpace != 192<<20 {
		t.Errorf("%+v, %v", s, err)
	}
	if c := attributes(user).Credential; c.Uid != 990 || c.Gid != 991 || len(c.Groups) != 0 || c.NoSetGroups {
		t.Errorf("%+v", c)
	}
}

// What only root can do: the sidecar runs as the other user, with none of
// root's groups. Run it in a container (docs/dev/hive-internals.md).
func TestAsRootTheSidecarRunsAsItsUser(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	p, _ := ready4(t, "ok", func(s *starter) { s.user = &User{UID: 990, GID: 991} })
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", p.pid()))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"\nUid:\t990\t990\t990\t990\n", "\nGid:\t991\t991\t991\t991\n", "\nGroups:\t \n", "\nCapEff:\t0000000000000000\n"} {
		if !strings.Contains(string(status), want) {
			t.Errorf("no %q in\n%s", want, status)
		}
	}
	if err := p.end(context.Canceled); !errors.Is(err, context.Canceled) || !gone(p.pid()) {
		t.Errorf("ended: %v", err)
	}
}

// Every start is prepared, also the one after a failure, and one that cannot
// be is a failed start whose reason the Degradation keeps.
func TestEveryStartIsPrepared(t *testing.T) {
	asked, broken := 0, errors.New("no space")
	line := &timeline{}
	d, _, log := realDetector(t, func(c *Config) {
		c.Binary = filepath.Join(t.TempDir(), "camhive-detect") // not there yet
		c.Degraded = events.NewCondition(line, "", KindDegraded)
		c.Prepare = func() (string, error) {
			if asked++; asked < 3 {
				return "", broken
			}
			return "", fmt.Errorf("%w: camhive-detect", ErrFilesChanged)
		}
	})
	until(t, 20*time.Second, func() bool { return strings.Contains(log.String(), "object detection pauses") }, "the pause")
	d.Close()
	if asked != 3 || strings.Count(log.String(), broken.Error()) != 2 || len(line.data) != 1 || line.data[0] != `{"reason":"files_changed"}` {
		t.Fatalf("prepared %d times, degraded %s\n%s", asked, line.data, log)
	}
	bin := filepath.Join(t.TempDir(), "camhive-detect")
	d, _, _ = realDetector(t, func(c *Config) {
		exe := c.Binary
		c.Binary = bin
		c.Prepare = func() (string, error) { return "", os.Symlink(exe, bin) }
	})
	until(t, 20*time.Second, d.Ready, "what Prepare brought runs")
}

func limits(t *testing.T, pid int) string {
	t.Helper()
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/limits", pid))
	if err != nil {
		t.Fatal(err)
	}
	_, after, _ := strings.Cut(string(raw), "Max address space")
	line, _, _ := strings.Cut(after, "\n")
	return strings.Join(strings.Fields(line), " ")
}

// ADR-0025, decision 7: RLIMIT_AS, soft and hard, where no control group caps
// the memory. The fake is a Go program, which reserves far more than the real
// sidecar, so the value here is only a number.
func TestTheAddressSpaceIsLimitedWithoutAControlGroup(t *testing.T) {
	p, log := ready4(t, "ok", func(s *starter) { s.addressSpace = 1 << 50 })
	if got := limits(t, p.pid()); got != "1125899906842624 1125899906842624 bytes" {
		t.Errorf("limit: %s", got)
	}
	if !strings.Contains(log.String(), "bound, no cap") {
		t.Errorf("the log does not say how its memory is limited:\n%s", log)
	}
	p, _ = ready4(t, "ok", nil)
	if got := limits(t, p.pid()); got == "1125899906842624 1125899906842624 bytes" {
		t.Errorf("without one: %s", got)
	}
}

// A limit that cannot be set is a failed start: the sidecar does not go on
// without.
func TestASidecarWithoutItsLimitDoesNotRun(t *testing.T) {
	wantNothingLeft(t)
	s, _ := fakeStart(t, "ok")
	s.addressSpace = 1 << 50
	hard := unix.Rlimit{}
	if err := unix.Getrlimit(unix.RLIMIT_AS, &hard); err != nil {
		t.Fatal(err)
	}
	if hard.Max != unix.RLIM_INFINITY {
		t.Skip("this process has a limit itself")
	}
	p := &process{starter: s, cmd: exec.Command("/bin/sleep", "60")}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = p.cmd.Process.Kill()
	_ = p.cmd.Wait() // it is gone: the kernel knows no such process
	if err := p.limit(); !errors.Is(err, syscall.ESRCH) || !errors.Is(p.cause, syscall.ESRCH) {
		t.Fatalf("%v, killed for %v", err, p.cause)
	}
}

// A control group that does not take the sidecar: it runs without the cap,
// under the limit, and the log says so.
func TestAStartOutsideItsControlGroup(t *testing.T) {
	for name, dir := range map[string]string{"gone": "/sys/fs/cgroup/nowhere", "not one": t.TempDir()} {
		s, log := fakeStart(t, "ok")
		s.addressSpace, s.prepare = 1<<50, func() (string, error) { return dir, nil }
		p := spawn(t, s)
		if err := p.handshake(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := limits(t, p.pid()); !strings.HasPrefix(got, "1125899906842624 ") || !strings.Contains(log.String(), "level=WARN") || !strings.Contains(log.String(), "has a bound, no cap") {
			t.Errorf("%s: limit %s\n%s", name, got, log)
		}
	}
}

// A kernel or a container that never takes the sidecar into its group says no
// at every start; the log says it once.
func TestTheLogSaysOnceThatThereIsNoCap(t *testing.T) {
	fake, log := fakeStart(t, "ok")
	dir := t.TempDir()
	start, err := newSpawner(Config{Binary: fake.binary, Model: fake.model, StartIn: fake.startIn, Deadline: fake.deadline, Logger: fake.log,
		euid: func() int { return 1000 }, Prepare: func() (string, error) { return dir, nil }})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		p, err := start(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		_ = p.end(context.Canceled)
	}
	if n := strings.Count(log.String(), "has a bound, no cap"); n != 1 {
		t.Errorf("said %d times:\n%s", n, log)
	}
}

// delegatedGroup divides the control group that systemd left to this test,
// as package confine does for the Hive, and returns one with this cap.
func delegatedGroup(t *testing.T, limit string) string {
	t.Helper()
	if os.Getenv("CAMHIVE_DELEGATED") == "" {
		t.Skip("CAMHIVE_DELEGATED is not set: no control group of its own (tools/detect-delegated.sh)")
	}
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	own := strings.TrimSuffix("/sys/fs/cgroup"+strings.TrimPrefix(strings.TrimSpace(string(raw)), "0::"), "/main")
	dir := filepath.Join(own, t.Name())
	for _, step := range []struct{ file, value string }{
		{"main/cgroup.procs", strconv.Itoa(os.Getpid())}, {"cgroup.subtree_control", "+memory"},
		{t.Name() + "/memory.max", limit}, {t.Name() + "/memory.swap.max", "0"},
	} {
		path := filepath.Join(own, step.file)
		if d := filepath.Dir(path); d != own {
			_ = os.Mkdir(d, 0o755)
		}
		if err := os.WriteFile(path, []byte(step.value), 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.Remove(dir) }) // empty by then: the sidecar's end comes first
	return dir
}

// For real, in a control group of its own: the sidecar is in it from its first
// moment, and the kernel kills it at the cap, long before the Hive looks.
func TestTheKernelKillsTheSidecarAtItsCap(t *testing.T) {
	dir := delegatedGroup(t, "209715200")
	s, log := fakeStart(t, "ok")
	s.addressSpace, s.prepare = 1<<50, func() (string, error) { return dir, nil }
	p := spawn(t, s)
	if in, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", p.pid())); err != nil || !strings.HasSuffix(strings.TrimSpace(string(in)), "/"+t.Name()) {
		t.Fatalf("it is in %s, %v", in, err)
	}
	if err := p.handshake(); err != nil {
		t.Fatal(err)
	}
	if got := limits(t, p.pid()); strings.HasPrefix(got, "1125899906842624 ") {
		t.Errorf("an address limit beside the cap: %s", got)
	}
	if _, err := say4(p, "eat 1"); err != nil {
		t.Fatal(err)
	}
	_, err := say4(p, "eat 400")
	if err == nil {
		t.Fatal("it holds 400 MiB in a group of 200")
	}
	if err := p.end(err); !errors.Is(err, errMemory) || Reason(err) != "memory" || !strings.Contains(err.Error(), "kernel") {
		t.Fatalf("%v\n%s", err, log)
	}
	// Another end in the same group is not for its memory.
	p = spawn(t, s)
	if err := p.handshake(); err != nil {
		t.Fatal(err)
	}
	_, err = say4(p, "signal KILL")
	if err := p.end(err); !errors.Is(err, errEnded) {
		t.Fatal(err)
	}
}

func TestSidecarsStderrCannotFloodTheLog(t *testing.T) {
	p, log := ready4(t, "chatty", nil)
	_ = p.end(context.Canceled)
	if n := strings.Count(log.String(), "camhive-detect says"); n != maxLines || len(log.String()) > maxLines*(maxText+200) {
		t.Fatalf("%d lines, %d bytes", n, len(log.String()))
	}
}

func TestSidecarEndsWithItsContext(t *testing.T) {
	s, _ := fakeStart(t, "silent")
	ctx, cancel := context.WithCancel(t.Context())
	p, err := s.spawn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(100*time.Millisecond, cancel)
	began := time.Now()
	_ = p.end(p.handshake())
	if d := time.Since(began); d > 5*time.Second || !gone(p.pid()) {
		t.Fatalf("after %v, gone %v", d, gone(p.pid()))
	}
}

// hive is the parent in TestSidecarDiesWithTheHive.
func hive(mode string) {
	exe, _ := os.Executable()
	s := starter{binary: exe, model: "/fake-" + mode, startIn: 20 * time.Second, deadline: 10 * time.Second, memory: 1 << 30, log: slog.New(slog.DiscardHandler)}
	if os.Geteuid() == 0 {
		s.user = &User{UID: 990, GID: 991} // the change of user must not lose the signal
	}
	p, err := s.spawn(context.Background())
	if err == nil {
		err = p.handshake()
	}
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	fmt.Println(p.pid())
	select {}
}

func TestSidecarDiesWithTheHive(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), self(t), "hive:deaf")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line := make([]byte, 64)
	n, _ := out.Read(line)
	pid, err := strconv.Atoi(strings.TrimSpace(string(line[:n])))
	if err != nil || gone(pid) {
		t.Fatalf("no sidecar: %q", line[:n])
	}
	time.Sleep(500 * time.Millisecond) // the hive's threads come and go: the sidecar must not go with one
	if gone(pid) {
		t.Fatal("the sidecar did not outlive a thread")
	}
	_ = cmd.Process.Kill() // no chance to clean up
	_ = cmd.Wait()
	until(t, 5*time.Second, func() bool { return gone(pid) }, "the sidecar ended with the hive")
}
