package update

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"
)

// Process is a running Hive.
type Process interface {
	Wait() error // returns when the process exits
	Stop() error // asks it to exit, then makes it
	// Abort ends one that stands still, by asking it what it is doing where that
	// can be. asked: it ended by that, and wrote it if it could; else it was killed.
	Abort() (asked bool)
}

// Runner starts a Hive version's executable.
type Runner interface {
	Start(ctx context.Context, v Version, exe string) (Process, error)
}

// HealthFunc asks the running Hive how it is.
type HealthFunc func(ctx context.Context) (Health, error)

// Channel is where updates come from: the signed target for this platform
// and its download (Source and Offer behind it).
type Channel interface {
	Check(ctx context.Context) (Target, error)
	Fetch(ctx context.Context, dst string) error
}

// Policy is how the owner wants updates (ADR-0018 §6, #82): the mode, the
// window, and the channel's source (nil: no updates, a dev build or no
// trusted root).
type Policy struct {
	Mode   Mode
	Window Window
	Source Channel
}

// SupervisorConfig wires a Supervisor.
type SupervisorConfig struct {
	Versions *Versions
	Runner   Runner
	Health   HealthFunc
	Pulse    PulseFunc // whether the running Hive moves; nil: it is not watched
	// Policy is asked at every check, so a changed setting applies at the
	// next one without a restart.
	Policy        func() Policy
	Hive          string        // the Hive's id, for the rollout
	Updater       Version       // this updater's version
	CheckEvery    time.Duration // default 1 h
	HealthTimeout time.Duration // default 5 min (ADR-0005)
	Settle        time.Duration // a started Hive's time to connect its Cameras before an update is judged by them; default HealthTimeout
	Look          time.Duration // how often a running Hive is asked whether it works at all; default 5 min
	Probe         time.Duration // how often a running Hive is asked for its Pulse; default 30 s
	Poll          time.Duration // health polling; default 5 s
	Restart       time.Duration // pause before restarting a crashed Hive; default 5 s
	Report        func(kind string, data map[string]any)
	Logger        *slog.Logger
	Now           func() time.Time
	// NotBefore: no update check while the clock reads earlier (the
	// updater's build time). A clock in the past would accept expired
	// metadata (security review).
	NotBefore time.Time
}

// Supervisor runs the current Hive version, restarts it when it dies, and
// installs updates with a health check and a rollback (ADR-0018 §4). One
// goroutine owns the child process: Run.
type Supervisor struct {
	cfg    SupervisorConfig
	proc   Process
	gen    int
	exited chan exit
	checks chan checkRequest
	told   string // the version last reported as available

	started time.Time        // when the child was started
	cond    condition        // whether the version that runs works at all
	dog     watchdog         // whether it moves
	trial   *probation       // the version that runs came with an update; nil: it did not, or has lasted
	leaving *leaving         // the version that runs is to go back, which could not be written yet
	held    *holding         // the version that runs is to show whether it hangs as the one held did; nil: none is held
	rescued time.Time        // the last check made because it had stopped again
	waited  int              // the gen that an update already waited for because of an untried Camera
	again   <-chan time.Time // the check after an update was put off; nil: none
	asked   bool             // the owner asked for the update that was put off
	toldOff string           // the reason and version last reported as put off without being asked
}

type checkRequest struct {
	asked bool
	done  chan struct{}
}

type exit struct {
	gen int
	err error
}

// NewSupervisor fills defaults.
func NewSupervisor(cfg SupervisorConfig) *Supervisor {
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&cfg.CheckEvery, time.Hour)
	def(&cfg.HealthTimeout, 5*time.Minute)
	def(&cfg.Settle, cfg.HealthTimeout) // the old version gets as long as the new one
	def(&cfg.Look, 5*time.Minute)
	def(&cfg.Probe, 30*time.Second)
	def(&cfg.Poll, 5*time.Second)
	def(&cfg.Restart, 5*time.Second)
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Report == nil {
		cfg.Report = func(string, map[string]any) {}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Policy == nil {
		cfg.Policy = func() Policy { return Policy{} }
	}
	return &Supervisor{cfg: cfg, exited: make(chan exit, 4), checks: make(chan checkRequest)}
}

// Run starts the Hive, checks for updates at once and then every
// CheckEvery, and stops the Hive when ctx ends.
func (s *Supervisor) Run(ctx context.Context) {
	s.hold()
	if !s.finish(ctx) {
		s.start(ctx)
	}
	s.check(ctx, false)
	t := time.NewTicker(s.cfg.CheckEvery)
	defer t.Stop()
	look := time.NewTicker(s.cfg.Look)
	defer look.Stop()
	probe := time.NewTicker(s.cfg.Probe)
	defer probe.Stop()
	for {
		select {
		case <-ctx.Done():
			s.stop()
			return
		case e := <-s.exited:
			s.ended(ctx, e)
		case <-look.C:
			s.look(ctx)
		case <-probe.C:
			s.watch(ctx)
		case <-t.C:
			s.check(ctx, false)
		case <-s.again:
			s.check(ctx, false)
		case req := <-s.checks:
			s.check(ctx, req.asked)
			close(req.done)
		}
	}
}

// ended starts a Hive again that ended by itself.
func (s *Supervisor) ended(ctx context.Context, e exit) {
	if e.gen != s.gen {
		return // a process we stopped ourselves
	}
	s.cfg.Logger.Warn("hive exited; restarting", "err", e.err)
	s.proc = nil
	s.cond.stopped(s.started, s.cfg.Settle)
	if s.rescue(ctx); s.gen != e.gen {
		return // an update was tried; a version runs
	}
	if sleep(ctx, s.cfg.Restart) {
		s.start(ctx)
	}
}

// rescue looks for an update when the running version has stopped once more and
// keeps doing so: the only moment to tell that from one that stumbled and runs
// again. Not at every stop, they may be seconds apart.
func (s *Supervisor) rescue(ctx context.Context) {
	if !s.cond.crashing(s.cfg.Settle) || time.Since(s.rescued) < s.cfg.Settle {
		return
	}
	s.rescued = time.Now()
	s.check(ctx, false)
}

// CheckNow runs one update check in Run's goroutine and waits for it.
func (s *Supervisor) CheckNow(ctx context.Context) { s.request(ctx, false) }

// AskNow is the owner asking to update now (`hive update`): in manual mode
// it installs what is offered, in any mode it ignores the window.
func (s *Supervisor) AskNow(ctx context.Context) { s.request(ctx, true) }

func (s *Supervisor) request(ctx context.Context, asked bool) {
	req := checkRequest{asked: asked, done: make(chan struct{})}
	select {
	case s.checks <- req:
		<-req.done
	case <-ctx.Done():
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// start runs the current version; a start error counts as an exit.
func (s *Supervisor) start(ctx context.Context) {
	s.gen++
	gen := s.gen
	s.started = time.Now()
	s.dog.running = watchedProcess{}
	cur, err := s.cfg.Versions.Current()
	if err != nil {
		s.exited <- exit{gen: gen, err: err}
		return
	}
	if err := s.cfg.Versions.Verify(cur); err != nil {
		// Never run a bundle that changed since it was installed; go back.
		s.cfg.Logger.Error("refusing to start a changed bundle", "version", cur, "err", err)
		s.cfg.Report("update.integrity_failed", map[string]any{"version": cur.String()})
		if prev, rerr := s.cfg.Versions.Rollback(); rerr == nil && s.cfg.Versions.Verify(prev) == nil {
			cur, s.trial, s.leaving = prev, nil, nil // they were of the changed one
		} else {
			s.exited <- exit{gen: gen, err: err}
			return
		}
	}
	p, err := s.cfg.Runner.Start(ctx, cur, s.cfg.Versions.File(cur, BundleFiles[0]))
	if err != nil {
		s.exited <- exit{gen: gen, err: err}
		return
	}
	s.proc = p
	go func() { s.exited <- exit{gen: gen, err: p.Wait()} }()
}

func (s *Supervisor) stop() {
	if s.proc != nil {
		_ = s.proc.Stop()
		s.proc = nil
	}
	s.gen++ // its exit is ours, not a crash
}

func (s *Supervisor) restart(ctx context.Context) {
	s.stop()
	s.start(ctx)
}

// check asks the channel and installs what the policy says to.
func (s *Supervisor) check(ctx context.Context, asked bool) {
	if s.leaving != nil {
		s.leave(ctx) // first: an update from here would forget the version to go back to
		return
	}
	policy := s.cfg.Policy()
	if policy.Source == nil {
		return // no channel: a dev build or no trusted root
	}
	if now := s.cfg.Now(); now.Before(s.cfg.NotBefore) {
		s.cfg.Logger.Warn("update check skipped: the clock reads earlier than this updater was built", "now", now, "built", s.cfg.NotBefore)
		return
	}
	target, err := policy.Source.Check(ctx)
	if err != nil {
		s.cfg.Logger.Info("update check", "err", err)
		return
	}
	cur, err := s.cfg.Versions.Current()
	if err != nil {
		return
	}
	if asked {
		s.toldOff = "" // who asks is told, also what is no news
	}
	asked = asked || s.asked
	s.asked, s.again = false, nil
	verdict := s.decide(policy, cur, target, asked)
	if s.undecided(verdict, cur, target.Version, asked) {
		return
	}
	s.cfg.Logger.Info("update check", "running", cur, "offered", target.Version, "verdict", verdict)
	switch verdict {
	case UpToDate:
	case Install:
		s.install(ctx, policy.Source, cur, target, asked)
	case Available, Wait, UpdaterTooOld:
		s.tell(verdict, cur, target.Version)
	}
}

// decide applies the policy; when the owner asked, nobody waits for the
// window.
func (s *Supervisor) decide(policy Policy, cur Version, target Target, asked bool) Verdict {
	verdict := Decide(Situation{Hive: s.cfg.Hive, Running: cur, Updater: s.cfg.Updater, Failed: s.cfg.Versions.Failed(),
		Window: policy.Window, Mode: policy.Mode, Asked: asked, Now: s.cfg.Now()}, target)
	if asked && verdict == Wait {
		return Install
	}
	return verdict
}

// tell reports an update the owner should know about, once per version,
// not hourly: available (manual mode, or waiting for the window in
// automatic mode) or needing a newer updater from a package.
func (s *Supervisor) tell(verdict Verdict, cur, offered Version) {
	if s.told == offered.String() {
		return
	}
	s.told = offered.String()
	s.cfg.Report("update."+map[Verdict]string{Available: "available", Wait: "available", UpdaterTooOld: "needs_package"}[verdict],
		map[string]any{"running": cur.String(), "offered": offered.String()})
}

// install downloads, switches, and keeps the new version only when it is
// healthy in time; otherwise it rolls back and marks the version failed.
// Without a measure for that it puts the update off, before the download when
// it can.
func (s *Supervisor) install(ctx context.Context, src Channel, from Version, t Target, asked bool) {
	if _, ok := s.measure(ctx, from, t.Version, asked); !ok {
		return
	}
	tmp, err := os.MkdirTemp(s.cfg.Versions.dir, "download-") // fresh, never a path someone prepared
	if err != nil {
		s.cfg.Logger.Warn("update download", "err", err)
		return
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := src.Fetch(ctx, tmp); err != nil {
		s.cfg.Logger.Warn("update download", "version", t.Version, "err", err)
		return
	}
	if err := s.cfg.Versions.Add(t.Version, tmp); err != nil {
		s.cfg.Logger.Warn("update stage", "version", t.Version, "err", err)
		return
	}
	old, ok := s.measure(ctx, from, t.Version, asked)
	if !ok {
		return
	}
	if err := s.cfg.Versions.Switch(t.Version); err != nil {
		s.cfg.Logger.Warn("update switch", "err", err)
		return
	}
	s.restart(ctx)
	data := map[string]any{"from": from.String(), "to": t.Version.String()}
	v := s.healthy(ctx, t.Version, old)
	if v.kept {
		s.keep(from, t.Version, old, v, data)
		return
	}
	s.takeBack(ctx, old, v, data)
}

// takeBack ends an update that failed its check; data is the report of it.
func (s *Supervisor) takeBack(ctx context.Context, old before, v verdict, data map[string]any) {
	// The version gone back to reads the report, and up to v0.1.13 sends all of
	// it to the cloud. It is the one that listed these cameras (before), so it is
	// newer and leaves them out.
	if len(v.missing) > 0 {
		data["cameras"] = v.missing
	}
	l := leaving{report: data, back: s.cfg.Versions.Rollback}
	if v.silent && old.broken == noAnswer {
		l.back, l.clears = s.cfg.Versions.Hold, true
	}
	if !s.goBack(ctx, l) {
		s.cond, s.dog, s.held = condition{}, watchdog{}, nil // what was seen of the old version
		if v.silent {                                        // it has to do for now, and is watched only once it answers
			s.restart(ctx)
		}
	}
}

// keep ends an update that passed its check; data is the report of it.
func (s *Supervisor) keep(from, to Version, old before, v verdict, data map[string]any) {
	s.cond, s.dog, s.held = condition{}, watchdog{}, nil // what was seen of the old version
	s.trial = &probation{report: map[string]any{"from": from.String(), "to": to.String()}, last: time.Now()}
	if old.broken == crashing || old.broken == noAnswer { // one that only waited for its disk had nothing wrong with it
		s.trial.stays = old.broken
	}
	if old.broken != "" {
		data["not_compared"] = old.broken
	}
	_ = s.cfg.Versions.Prune()
	s.cfg.Logger.Info("update applied", "from", from, "to", to, "not_compared", old.broken)
	if len(v.refused) > 0 {
		s.cfg.Logger.Warn("the new version refuses cameras that recorded before", "version", to, "cameras", v.refused)
	}
	s.cfg.Report("update.applied", data)
}

// Reasons of update.not_rolled_back, beside crashing and noAnswer: the version before
// did not work.
const (
	notWritten = "not_written" // it is tried again
	noVersion  = "no_version"  // the version before is not stored any more
)

// leaving is a going back to the version before.
type leaving struct {
	report map[string]any
	back   func() (Version, error) // Rollback or Hold
	clears bool                    // the version before did as this one does
}

// goBack runs the version before this one again. When that cannot be written, this
// one runs on, and the probes try it again.
func (s *Supervisor) goBack(ctx context.Context, l leaving) bool {
	if _, err := l.back(); err != nil {
		s.stay(l, err)
		if s.proc == nil {
			s.start(ctx)
		}
		return false
	}
	s.dog, s.trial, s.leaving = watchdog{}, nil, nil
	s.hold()
	if l.clears {
		s.clear()
	}
	s.restart(ctx)
	s.cfg.Logger.Warn("update rolled back", "from", l.report["from"], "to", l.report["to"], "cameras", l.report["cameras"])
	s.cfg.Report("update.rolled_back", l.report)
	return true
}

// stay takes in that a going back failed. It is told the first time.
func (s *Supervisor) stay(l leaving, err error) {
	reason, first := notWritten, s.leaving == nil
	s.leaving = &l
	if errors.Is(err, ErrNoVersion) { // not to be tried again: a newer version is the way out
		reason, s.leaving, s.trial = noVersion, nil, nil
	}
	if first {
		s.cfg.Logger.Error("the update cannot be rolled back", "from", l.report["from"], "to", l.report["to"], "err", err)
		s.notBack(l.report, reason)
	}
}

// notBack reports a version that does not run well and stays.
func (s *Supervisor) notBack(report map[string]any, reason string) {
	s.cfg.Report("update.not_rolled_back", map[string]any{"from": report["from"], "to": report["to"], "reason": reason})
}

// leave tries a going back again.
func (s *Supervisor) leave(ctx context.Context) bool {
	back := s.goBack(ctx, *s.leaving)
	if back {
		s.cond = condition{} // what was seen of the version left
	}
	return back
}

// finish takes up a going back that the updater before this one did not finish: the
// version that it left does not run again, unless that still cannot be written. Any
// other change that was not finished is dropped.
func (s *Supervisor) finish(ctx context.Context) bool {
	if cur, prev, back, ok := s.cfg.Versions.Unfinished(); ok {
		s.goBack(ctx, leaving{report: map[string]any{"from": prev.String(), "to": cur.String()}, back: back})
		return true
	}
	if to, dropped, err := s.cfg.Versions.Settle(); dropped {
		s.cfg.Logger.Warn("a change of version that was begun before this start is not carried on", "to", to, "err", err)
	}
	return false
}

// healthy waits until the new version answers with its version and every
// Camera that recorded before is accounted for (judge), within HealthTimeout.
// Its last answer says which are missing when the time runs out; a version
// that died was not taken back for them. After an old version that does not
// work no Cameras are compared: the new one has to stay up for all of
// HealthTimeout and to answer at its end.
func (s *Supervisor) healthy(ctx context.Context, want Version, old before) (last verdict) {
	deadline := time.NewTimer(s.cfg.HealthTimeout)
	defer deadline.Stop()
	poll := time.NewTicker(s.cfg.Poll)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return verdict{}
		case <-deadline.C:
			return last
		case e := <-s.exited:
			if e.gen == s.gen {
				s.proc = nil
				return verdict{}
			}
		case <-poll.C:
			last = verdict{silent: true} // no answer now: what the one before it said may be over
			if h, err := s.cfg.Health(ctx); err == nil && h.Version.Compare(want) == 0 {
				if old.broken != "" {
					last = verdict{kept: true}
				} else if last = judge(old.Health, h); last.kept {
					return last
				}
			}
		}
	}
}
