package detect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	niceness    = 10
	memoryEvery = time.Second
	endsIn      = time.Second // for a sidecar that closed its pipe to be gone
)

// starter starts sidecars.
type starter struct {
	binary, model string
	startIn       time.Duration // until the ready message
	deadline      time.Duration // for each request
	memory        int64         // resident, in bytes
	addressSpace  uint64        // RLIMIT_AS without a control group; 0: none
	prepare       func() (cgroup string, err error)
	user          *User // nil: the Hive's
	unconfined    bool  // development only: a sidecar without confinement is used too
	log           *slog.Logger
	said          string // why it does not start in its control group, as last logged
}

// newSpawner checks that there is a sidecar to start, and who would run it.
func newSpawner(cfg Config) (spawner, error) {
	s, err := newStarter(cfg)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) (sidecar, error) {
		p, err := s.spawn(ctx)
		if err != nil {
			return nil, err // not a nil *process in the interface
		}
		return p, nil
	}, nil
}

// newStarter makes the starter of cfg. The paths may be relative to the
// Hive's directory, which is not the sidecar's.
func newStarter(cfg Config) (starter, error) {
	s := starter{
		startIn: cfg.StartIn, deadline: cfg.Deadline, memory: MaxMemory, addressSpace: cfg.addressSpace,
		prepare: cfg.Prepare, user: cfg.User, unconfined: unconfinedBuild, log: cfg.Logger,
	}
	if s.unconfined {
		s.addressSpace = 0 // AddressSanitizer reserves terabytes
	}
	var err error
	if s.binary, err = filepath.Abs(cfg.Binary); err != nil {
		return s, err
	}
	if s.model, err = filepath.Abs(cfg.Model); err != nil {
		return s, err
	}
	if _, err := os.Stat(s.binary); err != nil && s.prepare == nil {
		return s, fmt.Errorf("detect: no sidecar: %w", err)
	}
	return s, mayRun(cfg.euid(), cfg.User)
}

// mayRun checks that a Hive with this uid can start the sidecar as u, and not
// with the user or the group of root.
func mayRun(euid int, u *User) error {
	switch {
	case u == nil && euid == 0, u != nil && (u.UID == 0 || u.GID == 0):
		return ErrRoot
	case u != nil && euid != 0:
		return ErrUser
	}
	return nil
}

// attributes has the kernel kill the sidecar when its starting thread ends,
// and run it as u, without any supplementary group; nil: as the Hive.
func attributes(u *User) *syscall.SysProcAttr {
	a := &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if u != nil {
		a.Credential = &syscall.Credential{Uid: u.UID, Gid: u.GID}
	}
	return a
}

// process is one running sidecar. handshake, judge and end are for one
// goroutine.
type process struct {
	starter
	cgroup string // that caps its memory; "": none does
	killed int    // processes the kernel had killed there before
	cmd    *exec.Cmd
	in     io.Writer
	out    *os.File
	says   *stderrLog
	gone   chan struct{} // closed when the process has ended and was waited for

	ready  ready
	serves bool // the ready message was accepted
	lastID uint32

	mu    sync.Mutex
	cause error // why the Hive killed it
}

// spawn prepares the start and starts the sidecar, in its control group when
// it has one. A kernel that cannot start it there (clone3 came with Linux
// 5.7) starts it without.
func (s *starter) spawn(ctx context.Context) (*process, error) {
	cgroup, err := "", ctx.Err()
	if err != nil {
		return nil, err // the Hive stops: nothing to prepare
	}
	if s.prepare != nil {
		if cgroup, err = s.prepare(); err != nil {
			return nil, err
		}
	}
	p, err := s.launch(ctx, cgroup)
	if err != nil && cgroup != "" && ctx.Err() == nil {
		if err.Error() != s.said { // such a kernel says so at every start
			s.said = err.Error()
			s.log.Warn("object detector does not start in its control group: its memory has a bound, no cap", "err", err)
		}
		return s.launch(ctx, "")
	}
	return p, err
}

// launch starts the sidecar at low priority, with no environment, no
// descriptor but its three pipes, a limit on its memory and a watch on it. It
// ends with ctx, and it dies when the Hive does.
func (s *starter) launch(ctx context.Context, cgroup string) (*process, error) {
	out, stdout, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer stdout.Close()                               //nolint:errcheck // the sidecar has its own
	cmd := exec.CommandContext(ctx, s.binary, s.model) //nolint:gosec // paths of the Hive's own bundle
	cmd.Dir = "/"
	cmd.Env = []string{"MALLOC_ARENA_MAX=2"}
	cmd.Stdout = stdout
	says := &stderrLog{log: s.log}
	cmd.Stderr = says
	cmd.SysProcAttr = attributes(s.user)
	cmd.WaitDelay = endsIn
	if cgroup != "" {
		group, err := os.Open(cgroup) //nolint:gosec // the Hive's own control group
		if err != nil {
			_ = out.Close()
			return nil, err
		}
		defer group.Close() //nolint:errcheck // it was only named
		cmd.SysProcAttr.UseCgroupFD, cmd.SysProcAttr.CgroupFD = true, int(group.Fd())
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		_ = out.Close()
		return nil, err
	}
	p := &process{starter: *s, cgroup: cgroup, killed: kills(cgroup), cmd: cmd, in: in, out: out, says: says, gone: make(chan struct{})}
	if err := p.start(); err != nil {
		_ = out.Close()
		return nil, err
	}
	return p, nil
}

// start runs the command on a thread of its own, which lasts as long as the
// sidecar: the kernel sends Pdeathsig when the thread that started a process
// ends, not when the process does. The thread is nice, so the sidecar is from
// its first moment; it is never unlocked, so it ends with the goroutine and
// nothing else of the Hive runs on it.
//
// TestSidecarDiesWithTheHive passes without the lock too, however many threads
// come and go: the goroutine hardly ever leaves its thread between Start and
// Wait, and in Wait it blocks it. So another test looks at the lock itself.
func (p *process) start() error {
	keepDescriptors()
	started := make(chan error)
	go func() {
		runtime.LockOSThread()
		beNice()
		err := p.cmd.Start()
		if err == nil {
			err = p.limit()
		}
		started <- err
		if p.cmd.Process != nil {
			_ = p.cmd.Wait() // end reads the state; stderr is read to its end
			p.says.flush()
			close(p.gone)
		}
	}()
	if err := <-started; err != nil {
		if p.cmd.Process != nil {
			<-p.gone
		}
		return err
	}
	go p.watchMemory()
	return nil
}

// limit puts RLIMIT_AS on a sidecar that no control group caps: it catches one
// that takes a lot between two looks at its memory. It has read nothing yet
// but its own files. One without the limit does not run.
//
// It is called before Wait, so the process id is still the sidecar's.
func (p *process) limit() error {
	if p.cgroup != "" || p.addressSpace == 0 {
		return nil
	}
	err := unix.Prlimit(p.pid(), unix.RLIMIT_AS, &unix.Rlimit{Cur: p.addressSpace, Max: p.addressSpace}, nil)
	if err != nil {
		p.kill(err)
		return fmt.Errorf("limit of its address space: %w", err)
	}
	return nil
}

// beNice lowers the priority of the calling thread, and with it that of the
// processes it starts. One that is lower already stays.
func beNice() {
	if prio, err := unix.Getpriority(unix.PRIO_PROCESS, 0); err == nil && prio > 20-niceness { // the call returns 20 - nice
		_ = unix.Setpriority(unix.PRIO_PROCESS, 0, niceness) // everybody may lower their own
	}
}

// keepDescriptors marks everything the Hive has open to be closed in the
// programs it starts. Go does so for what it opens itself; this is for what
// the Hive was started with.
func keepDescriptors() {
	fds, _ := os.ReadDir("/proc/self/fd")
	for _, f := range fds {
		if fd, err := strconv.Atoi(f.Name()); err == nil && fd > 2 {
			syscall.CloseOnExec(fd)
		}
	}
}

func (p *process) pid() int { return p.cmd.Process.Pid }

// exited is closed when the process is gone.
func (p *process) exited() <-chan struct{} { return p.gone }

// handshake waits for the ready message, checks it, and has the sidecar test
// itself.
func (p *process) handshake() error {
	err := p.within(p.startIn, func() error {
		text, rest, err := readFrame(p.out)
		if err != nil {
			return err
		}
		p.ready, err = parseReady(text, rest, p.unconfined)
		return err
	})
	if err != nil {
		return err
	}
	p.serves = true
	log := p.log.With("version", p.ready.Version, "model", p.ready.Model, "pid", p.pid())
	if !p.ready.confined() {
		log.Warn("object detector runs without its confinement: this development build allows it")
	}
	if _, err := p.ask(request{}, 3*p.deadline); err != nil { // it takes as long as three requests
		return err
	}
	log.Info("object detector is ready", "landlock", p.ready.Confinement.Landlock, "user", p.runsAs(), "memory", p.capped())
	return nil
}

// runsAs and capped say for the log which parts of its box the sidecar has.
func (p *process) runsAs() string {
	if p.user == nil {
		return "the hive's"
	}
	return fmt.Sprintf("%d:%d", p.user.UID, p.user.GID)
}

func (p *process) capped() string {
	if p.cgroup != "" {
		return "capped in " + p.cgroup
	}
	return "bound, no cap"
}

// offers reports whether the sidecar decodes c.
func (p *process) offers(c codec) bool { return p.ready.offers(c) }

// model says what the sidecar runs.
func (p *process) model() Model {
	return Model{Name: p.ready.Model, Version: p.ready.Version, MinScore: p.ready.MinScore}
}

// judge sends one picture and returns the answer. After an error the
// sidecar cannot be used any longer: call end.
func (p *process) judge(r request) (answer, error) {
	r.crop = p.ready.person
	return p.ask(r, p.deadline)
}

func (p *process) ask(r request, limit time.Duration) (a answer, err error) {
	p.lastID = p.lastID%math.MaxUint32 + 1
	err = p.within(limit, func() error {
		for _, b := range [][]byte{r.header(p.lastID), r.payload} {
			if _, err := p.in.Write(b); err != nil {
				return fmt.Errorf("%w: %w", errClosed, err)
			}
		}
		text, rest, err := readFrame(p.out)
		if err != nil {
			return err
		}
		a, err = p.ready.parse(p.lastID, r, text, rest)
		return err
	})
	return a, err
}

// within kills the sidecar when talk takes longer than limit. That also
// ends talk: the pipes close.
func (p *process) within(limit time.Duration, talk func() error) error {
	timer := time.AfterFunc(limit, func() { p.kill(errDeadline) })
	err := talk()
	if !timer.Stop() {
		return errDeadline
	}
	return err
}

// kill ends the process at once; the first cause is the one that counts.
func (p *process) kill(cause error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cause == nil {
		p.cause = cause
	}
	_ = p.cmd.Process.Kill() // it only fails when the process is gone
}

// end makes sure that the process is gone and returns why. err is what
// went wrong as the Hive saw it.
func (p *process) end(err error) error {
	if errors.Is(err, errClosed) {
		select {
		case <-p.gone:
		case <-time.After(endsIn):
			p.kill(fmt.Errorf("%w: %w", errMalformed, err))
		}
	} else {
		p.kill(err)
	}
	<-p.gone
	_ = p.out.Close()
	status, _ := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
	if p.serves && status.Signaled() && status.Signal() == syscall.SIGSYS {
		p.log.Error("object detector made a system call that a healthy one never makes: possible attack through a camera's picture")
	}
	return p.why(status, err)
}

// why is the reason for the end: the Hive's own when it killed the process.
func (p *process) why(status syscall.WaitStatus, err error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cause != nil {
		return p.cause
	}
	if status.Signaled() && status.Signal() == syscall.SIGKILL && kills(p.cgroup) > p.killed {
		return fmt.Errorf("%w: the kernel killed it at the cap of its control group", errMemory)
	}
	return fmt.Errorf("%w: %s (%w)", errEnded, describe(status), err)
}

// describe names an end by the exit codes of docs/protocol/detect.md.
func describe(s syscall.WaitStatus) string {
	if s.Signaled() {
		return "crashed: " + s.Signal().String()
	}
	means, ok := map[int]string{
		0: "nobody ended it",
		1: "the start failed",
		2: "it lost step with the requests",
		3: "an internal failure",
	}[s.ExitStatus()]
	if !ok {
		means = "unknown"
	}
	return fmt.Sprintf("exit code %d: %s", s.ExitStatus(), means)
}

// cpu is the CPU time the process has used so far, or in all once it is
// gone.
func (p *process) cpu() time.Duration {
	select {
	case <-p.gone:
		return p.cmd.ProcessState.UserTime() + p.cmd.ProcessState.SystemTime()
	default:
	}
	var used unix.Timespec
	clock := int32(^p.pid()<<3 | 2) //nolint:gosec // the CPU clock of a process, as clock_getcpuclockid(3) makes it
	if err := unix.ClockGettime(clock, &used); err != nil {
		return 0 // gone this moment
	}
	return time.Duration(used.Nano())
}

// watchMemory kills the sidecar when it holds more memory than it may. It
// is a bound, not a cap: a process can take a lot in a second.
func (p *process) watchMemory() {
	tick := time.NewTicker(memoryEvery)
	defer tick.Stop()
	for {
		select {
		case <-p.gone:
			return
		case <-tick.C:
			if used := residentMemory(p.pid()); used > p.memory {
				p.kill(fmt.Errorf("%w: %d MiB, allowed %d", errMemory, used>>20, p.memory>>20))
			}
		}
	}
}

// kills is how many processes the kernel has killed for their memory in a
// control group; 0 without one.
func kills(cgroup string) int {
	if cgroup == "" {
		return 0
	}
	events, _ := os.ReadFile(filepath.Join(cgroup, "memory.events")) //nolint:gosec // the Hive's own control group
	for line := range strings.Lines(string(events)) {
		if n, ok := strings.CutPrefix(line, "oom_kill "); ok {
			count, _ := strconv.Atoi(strings.TrimSpace(n))
			return count
		}
	}
	return 0
}

// residentMemory is VmRSS of /proc/<pid>/status in bytes; 0 for a process
// that is gone.
func residentMemory(pid int) int64 {
	status, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	_, after, _ := bytes.Cut(status, []byte("VmRSS:"))
	line, _, _ := bytes.Cut(after, []byte("kB"))
	kib, _ := strconv.ParseInt(string(bytes.TrimSpace(line)), 10, 64)
	return kib << 10
}
