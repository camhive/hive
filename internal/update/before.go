package update

import (
	"context"
	"errors"
	"time"
)

// before is what the running version says of itself ahead of an update: the
// measure for the new one (ADR-0018, amendment 2026-12-26, points 6 and 7).
type before struct {
	Health
	// broken says why no Cameras are compared: the running version does not
	// work at all. "" for one that answers.
	broken string
}

// Reasons why the version that runs is not compared with.
const (
	crashing     = "crashing"       // it keeps stopping by itself
	noAnswer     = "no_answer"      // it does not answer, or not as the version that was started
	waitsForDisk = "waits_for_disk" // it waits for its data disk, and records nothing
)

// Reasons of update.put_off, beside noAnswer.
const (
	starting = "starting" // the Hive has not run long enough to know its Cameras
	disk     = "disk"     // it waits for its data disk
	held     = "held"     // the version offered kept standing still here, and the one that runs has not shown yet that it does not
)

// When a version counts as one that does not work.
const (
	brokenStarts = 3   // starts in a row that ended before Settle, over Settle or longer
	brokenLooks  = 24  // looks in a row without an answer: two hours
	brokenWaits  = 288 // looks that found it waiting for its disk, and no other answer in between: a day
)

// condition is what the updater has seen of the running version. The zero
// value knows nothing against it.
type condition struct {
	stops int       // starts in a row that ended by themselves before Settle
	since time.Time // when the first of them began
	mute  int       // looks in a row without an answer
	waits int       // looks that found it waiting for its disk, since another answer
}

// stopped takes in that a process started at started has ended by itself.
func (c *condition) stopped(started time.Time, settle time.Duration) {
	switch {
	case time.Since(started) >= settle:
		c.stops = 0
		return
	case c.stops == 0:
		c.since = started
	}
	c.stops++
}

// crashing reports whether it keeps stopping. True also while it runs once
// more: ask only when it has just stopped.
func (c *condition) crashing(settle time.Duration) bool {
	return c.stops >= brokenStarts && time.Since(c.since) >= settle
}

// ask gets the running version's answer; an error when it gives none as from.
// An answer clears what was held against it; that it waits for its disk leaves
// how long it has.
func (s *Supervisor) ask(ctx context.Context, from Version) (Health, error) {
	h, err := s.cfg.Health(ctx)
	if err == nil && h.Version.Compare(from) != 0 {
		err = errors.New("update: another version answers")
	}
	switch {
	case err == nil && h.WaitsForDisk:
		s.cond = condition{waits: s.cond.waits}
	case err == nil:
		s.cond = condition{}
	}
	return h, err
}

// look asks a Hive that has had time to start whether it works. Only looks
// count against it, so that no number of update requests makes that shorter.
func (s *Supervisor) look(ctx context.Context) {
	cur, err := s.cfg.Versions.Current()
	if err != nil || time.Since(s.started) < s.cfg.Settle {
		return
	}
	switch h, err := s.ask(ctx, cur); {
	case err != nil:
		s.cond.mute++
	case h.WaitsForDisk:
		s.cond.waits++
	}
}

// measure is before for the update to version to, which it puts off without one.
// A version that hung as the one before it did is no repair for a Hive that does
// not work: it waits for one that does.
func (s *Supervisor) measure(ctx context.Context, from, to Version, asked bool) (before, bool) {
	b, why, wait := s.before(ctx, from)
	switch {
	case (b.broken != "" || why != "" && why != starting) && s.cfg.Versions.Cleared(to) > 0:
		s.putOff(held, s.cfg.CheckEvery, from, to, asked)
		return b, false
	case why != "":
		s.putOff(why, wait, from, to, asked)
		return b, false
	}
	return b, true
}

// before asks the running version, from, for the measure of the next one. When
// there is none yet it says why, and after what time to try again.
func (s *Supervisor) before(ctx context.Context, from Version) (b before, why string, wait time.Duration) {
	if s.proc == nil && s.cond.crashing(s.cfg.Settle) {
		return before{broken: crashing}, "", 0
	}
	if left := s.cfg.Settle - time.Since(s.started); left > 0 {
		return before{}, starting, left
	}
	h, err := s.ask(ctx, from)
	switch {
	case err != nil && (s.cond.mute >= brokenLooks || s.dog.alone):
		return before{broken: noAnswer}, "", 0
	case err != nil:
		return before{}, noAnswer, s.cfg.CheckEvery
	case h.WaitsForDisk && s.cond.waits >= brokenWaits:
		return before{broken: waitsForDisk}, "", 0
	case h.WaitsForDisk: // at the latest when the day is over; the hourly checks go on
		return before{}, disk, time.Duration(brokenWaits-s.cond.waits) * s.cfg.Look
	case h.untried() && s.waited != s.gen: // once: a Camera that is never tried must not hold updates back
		s.waited = s.gen
		return before{}, starting, s.cfg.Settle
	}
	return before{Health: h}, "", 0
}

// putOff leaves an update for later. Who asked for it is told, and need not ask
// again; otherwise a start is no news, and the other reasons are once per version.
func (s *Supervisor) putOff(why string, wait time.Duration, from, to Version, asked bool) {
	s.asked, s.again = asked, time.After(wait)
	until := s.cfg.Now().Add(wait)
	s.cfg.Logger.Info("update put off", "version", to, "why", why, "until", until)
	news := why + " " + to.String()
	if why == starting && !asked || why != starting && s.toldOff == news {
		return
	}
	s.toldOff = news
	s.cfg.Report("update.put_off", map[string]any{"running": from.String(), "offered": to.String(), "reason": why, "until": until.UTC().Format(time.RFC3339Nano)})
}
