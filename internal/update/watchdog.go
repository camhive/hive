package update

import (
	"context"
	"errors"
	"time"
)

// The watchdog restarts a Hive that stands still (#283; ADR-0018, amendment
// 2026-12-27). It is part of the Supervisor's one goroutine: it neither acts nor
// asks during an update.

// When a Hive counts as one that stands still, in questions in a row, and how
// often it is restarted for that.
const (
	missedAnswers = 4         // silent, or saying that a part stands still
	missedBusy    = 20        // silent after it named a long task
	maxRestarts   = 3         // within watchHour, and of a new version before it goes back
	watchHour     = time.Hour // also how long a hang after an update may be the update's
	maxCleared    = 2         // so often the version before may hang too and clear the new one; the next time that one fails, or the two would take turns for ever
)

// Reasons of watchdog.restarted, beside noAnswer.
const stalled = "stalled" // the Hive answers, and says that a part of it stands still

// watchdog is what the updater has seen of the Hive's pulse.
type watchdog struct {
	running  watchedProcess
	restarts []time.Time // of the last hour, oldest first
	alone    bool        // it stands still, the restarts are used up, and that was told
}

// watchedProcess is what was seen of the process that runs; each start clears it.
type watchedProcess struct {
	answered bool      // its silence means something: before, it may be starting, or answer elsewhere
	moved    time.Time // when it last answered that everything moves
	busy     bool      // it named a long task then
	missed   int       // answers in a row that were none, or said that a part stands still
}

// hang is a Hive that stands still.
type hang struct {
	why, part string
	silent    time.Duration
}

// take takes in one answer and says whether the Hive stands still; settled: it
// has had its time to start.
func (w *watchdog) take(p Pulse, err error, settled bool, now time.Time) (hang, bool) {
	r := &w.running
	switch {
	case errors.Is(err, ErrNoPulse):
		return hang{}, false
	case err == nil && p.Stalled == "":
		*r, w.alone = watchedProcess{answered: true, moved: now, busy: len(p.Busy) > 0}, false
		return hang{}, false
	case err == nil && !r.answered: // it has never said that everything moves
		r.answered, r.moved = true, now.Add(-time.Duration(p.Seconds)*time.Second)
	}
	if !r.answered || !settled {
		return hang{}, false
	}
	r.missed++
	if err == nil {
		return hang{why: stalled, part: p.Stalled, silent: time.Duration(p.Seconds) * time.Second}, r.missed >= missedAnswers
	}
	return hang{why: noAnswer, silent: now.Sub(r.moved)}, r.missed >= r.patience()
}

// patience is how many times in a row it may be silent.
func (r *watchedProcess) patience() int {
	if r.busy {
		return missedBusy
	}
	return missedAnswers
}

// usedUp reports whether the last hour had all its restarts.
func (w *watchdog) usedUp(now time.Time) bool {
	for len(w.restarts) > 0 && now.Sub(w.restarts[0]) >= watchHour {
		w.restarts = w.restarts[1:]
	}
	return len(w.restarts) >= maxRestarts
}

// probation is the first time of a version that this updater installed, when its
// hangs may be its own.
type probation struct {
	report   map[string]any // of the update
	last     time.Time      // the update, or the last restart by the watchdog
	restarts int
	stays    string // why the version before is no way back, crashing or noAnswer: it did not work, and recording with restarts is better than none
}

// failed reports whether the version goes back when it stands still once more.
func (p *probation) failed() bool { return p != nil && p.restarts >= maxRestarts }

// lasting is the probation as of now: none once the version has moved for an hour.
func (p *probation) lasting(now time.Time) *probation {
	if p == nil || now.Sub(p.last) >= watchHour {
		return nil
	}
	return p
}

// watch asks the Hive whether it moves, and ends it when it does not.
func (s *Supervisor) watch(ctx context.Context) {
	if s.leaving != nil && s.leave(ctx) || s.cfg.Pulse == nil {
		return
	}
	p, err := s.cfg.Pulse(ctx)
	if ctx.Err() != nil {
		return
	}
	now := time.Now()
	h, still := s.dog.take(p, err, now.Sub(s.started) >= s.cfg.Settle, now)
	if !still {
		s.convict(now, err == nil && p.Stalled == "" || errors.Is(err, ErrNoPulse))
		return
	}
	select {
	case e := <-s.exited: // it ended by itself while it was asked: a crash
		s.ended(ctx, e)
		return
	default:
	}
	s.clear()
	s.trial = s.trial.lasting(now)
	s.endHang(ctx, h, now)
}

// endHang ends a Hive that stands still, unless it is left alone for now.
func (s *Supervisor) endHang(ctx context.Context, h hang, now time.Time) {
	failed := s.trial.failed() && s.leaving == nil
	if failed && s.trial.stays != "" {
		s.cfg.Logger.Error("the new version keeps standing still; it stays, the one before did not work", "before", s.trial.stays)
		s.notBack(s.trial.report, s.trial.stays)
		s.trial, failed = nil, false
	}
	switch {
	case failed:
		s.cfg.Logger.Error("the new version keeps standing still; going back", "why", h.why, "part", h.part, "silent", h.silent)
		s.abort()
		s.cond = condition{} // what was seen of this version
		s.goBack(ctx, leaving{report: s.trial.report, back: s.suspend})
	case !s.dog.usedUp(now):
		s.revive(ctx, h, now)
	case !s.dog.alone:
		s.leaveAlone(ctx, h)
	}
}

// A version that kept standing still after its health check is held, not failed: a
// machine that hangs takes every version with it. The version gone back to decides,
// and only by what the new one is held for. Once it has moved for an hour in all, the
// new one was at fault. If it stands still too, that one is cleared.

// holding is the hour of the version gone back to.
type holding struct {
	moved time.Duration // over all its starts
	seen  time.Time     // up to when that is counted
}

// suspend goes back from the version that runs: it is held, or fails when it was
// cleared as often as it may be.
func (s *Supervisor) suspend() (Version, error) {
	if cur, err := s.cfg.Versions.Current(); err == nil && s.cfg.Versions.Cleared(cur) >= maxCleared {
		return s.cfg.Versions.Rollback()
	}
	return s.cfg.Versions.Hold()
}

// hold begins the hour when a version is held.
func (s *Supervisor) hold() {
	s.held = nil
	if _, ok := s.cfg.Versions.Held(); ok {
		s.held = &holding{}
	}
}

// convict counts the time since the last question when the Hive moves, and fails the
// version held when the hour is full. A crash, a look without an answer and the wait
// for the data disk say nothing of hangs: they stop the clock, and do not set it back,
// or a Hive that has one of them now and then would never decide.
func (s *Supervisor) convict(now time.Time, moves bool) {
	if s.held == nil {
		return
	}
	since := s.held.seen
	if since.Before(s.started) {
		since = s.started
	}
	s.held.seen = now
	if moves && s.cond.mute == 0 && s.cond.waits == 0 {
		s.held.moved += now.Sub(since)
	}
	if s.held.moved >= watchHour {
		s.judge(true, "it moved for an hour")
	}
}

// clear lets the version held be offered again, by the checks as they come.
func (s *Supervisor) clear() {
	if s.held != nil {
		s.told = "" // it may be told again that it is available
		s.judge(false, "it stands still too")
	}
}

func (s *Supervisor) judge(failed bool, why string) {
	held, _ := s.cfg.Versions.Held()
	s.cfg.Logger.Warn("the version that kept standing still is judged", "version", held, "failed", failed, "the version that runs", why)
	if err := s.cfg.Versions.Judge(failed); err != nil {
		s.cfg.Logger.Error("update state", "err", err)
	}
	s.hold() // still held when that could not be written: then the hour begins anew
}

// undecided puts off the update when to is the version held, until that can be
// decided at the earliest.
func (s *Supervisor) undecided(verdict Verdict, from, to Version, asked bool) bool {
	v, ok := s.cfg.Versions.Held()
	if !ok || v.Compare(to) != 0 || verdict == UpToDate || verdict == UpdaterTooOld {
		return false
	}
	left := watchHour
	if s.held != nil {
		left -= s.held.moved
	}
	s.putOff(held, max(left, s.cfg.Settle), from, to, asked)
	return true
}

// revive ends a Hive that stands still and starts it again.
func (s *Supervisor) revive(ctx context.Context, h hang, now time.Time) {
	s.dog.restarts = append(s.dog.restarts, now)
	if s.trial != nil {
		s.trial.last = now
		s.trial.restarts++
	}
	data := s.hung(h)
	s.cfg.Logger.Error("the hive stands still; restarting it", "why", h.why, "part", h.part, "silent", h.silent)
	data["killed"] = !s.abort()
	s.start(ctx)
	s.cfg.Report("watchdog.restarted", data)
}

// leaveAlone says that the restarts are used up, and looks for an update: this
// version does not work (before).
func (s *Supervisor) leaveAlone(ctx context.Context, h hang) {
	s.dog.alone = true
	s.cfg.Logger.Error("the hive stands still again; it is not restarted before an hour has passed since the first of its restarts",
		"why", h.why, "part", h.part, "silent", h.silent, "restarts", len(s.dog.restarts))
	data := s.hung(h)
	data["restarts"] = len(s.dog.restarts)
	s.cfg.Report("watchdog.gave_up", data)
	s.check(ctx, false)
}

// hung is what every report of the watchdog says.
func (s *Supervisor) hung(h hang) map[string]any {
	data := map[string]any{"why": h.why, "silent_s": int(h.silent.Seconds())}
	if h.part != "" {
		data["part"] = h.part
	}
	if cur, err := s.cfg.Versions.Current(); err == nil {
		data["version"] = cur.String()
	}
	return data
}

// abort ends a child that stands still and returns once it is gone; asked as in
// Process.Abort. The start that follows makes its exit an old one's, no crash. One
// that the kernel cannot end holds the ports of the next: there is nothing to do but
// wait, and say so.
func (s *Supervisor) abort() (asked bool) {
	waits := time.AfterFunc(time.Minute, func() {
		s.cfg.Logger.Error("the hive cannot be ended, probably because its disk does not answer; it is started again when it is gone")
	})
	defer waits.Stop()
	asked = s.proc.Abort()
	s.proc = nil
	return asked
}
