package ingest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/camhive/hive/internal/video"
)

// The loop asks the engine whether it lives, and ends and starts one that does not
// answer (#290), or answers and takes no Camera (#294), like one that died. ADR-0002,
// both amendments of 2026-12-27, has the reasons and what was measured for these numbers.
const (
	askEvery    = 10 * time.Second // Options.AskEvery
	askLimit    = 10 * time.Second // Options.AskLimit
	maxMissed   = 6                // questions in a row without one: the engine hangs
	maxRefused  = 30               // answers in a row while it takes no Camera, or one Source is refused
	maxRestarts = 3                // for either Trouble, within hangHour
	hangHour    = time.Hour
)

// Asked is implemented by engines that can be asked whether they live: any answer says
// so. video.ErrNotAsked says nothing about the engine.
type Asked interface {
	Answers(ctx context.Context) error
}

// Taking is implemented by engines whose Uptake of each Source is known.
type Taking interface {
	Uptakes() []video.SourceUptake
}

// Trouble is what an engine is given up for.
type Trouble string

// Troubles.
const (
	NoAnswer Trouble = "no_answer"       // it does not answer (#290)
	NoCamera Trouble = "takes_no_camera" // it answers, and takes the video of no Camera (#294)
)

// Hung is an engine that was ended for its Trouble.
type Hung struct {
	At     time.Time // when it was given up
	Why    Trouble
	Silent time.Duration // since its last answer, or since it takes no Camera
}

// Hangs is what the loop has seen of engines that hang.
type Hangs struct {
	Restarts []Hung    // the last ones since the Hive started, at most maxRestarts, oldest first
	Silent   time.Time // since when the engine that runs now is in Trouble; zero otherwise
	Why      Trouble   // which; empty with a zero Silent
}

// Within counts the restarts of the hour before now.
func (h Hangs) Within(now time.Time) int {
	n := 0
	for _, r := range h.Restarts {
		if now.Sub(r.At) < hangHour {
			n++
		}
	}
	return n
}

// Hangs says how often the engine hung lately, and whether it does now.
func (i *Ingest) Hangs() Hangs {
	if h := i.hangs.Load(); h != nil {
		return *h
	}
	return Hangs{}
}

// listen asks the engine until ctx ends. An error is an engine that is to be started
// again.
func (i *Ingest) listen(ctx context.Context, exited <-chan struct{}) error {
	engine, ok := i.engine.(Asked)
	if !ok {
		return nil
	}
	tick := time.NewTicker(i.opts.AskEvery)
	defer tick.Stop()
	h := heard{answered: time.Now()} // Start returned: its API is open
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		i.hear(&h, i.ask(ctx, engine))
		why, since := h.trouble()
		if why == "" || over(ctx, exited) {
			continue
		}
		if err := i.givenUp(why, since); err != nil {
			return err
		}
	}
}

// heard is what one engine has said to the questions, and what it did meanwhile.
type heard struct {
	answered time.Time // last
	missed   int       // questions in a row
	refused  refusals
}

// hear notes the answer to a question, or that there was none.
func (i *Ingest) hear(h *heard, err error) {
	switch {
	case err == nil:
		h.answered, h.missed = time.Now(), 0
		i.lives(NoAnswer)
		i.look(&h.refused)
	case !errors.Is(err, video.ErrNotAsked):
		h.missed++
	}
}

// trouble is what the engine is to be given up for, and since when; empty for nothing.
func (h *heard) trouble() (Trouble, time.Time) {
	switch {
	case h.missed >= maxMissed:
		return NoAnswer, h.answered
	case h.refused.all >= maxRefused:
		return NoCamera, h.refused.since
	}
	return "", time.Time{}
}

func (i *Ingest) ask(ctx context.Context, engine Asked) error {
	ctx, cancel := context.WithTimeout(ctx, i.opts.AskLimit)
	defer cancel()
	return engine.Answers(ctx)
}

// over reports whether the engine has ended, or is about to: then its silence is no hang.
func over(ctx context.Context, exited <-chan struct{}) bool {
	select {
	case <-ctx.Done():
	case <-exited:
	default:
		return false
	}
	return true
}

// refusals counts the answers in a row at which Sources were refused.
type refusals struct {
	all   int               // while none was taken
	since time.Time         // the first of them
	one   map[sourceKey]int // of each Source
}

// look counts what the engine does with the Sources, at a question that it answered. One
// that it has refused for long while it takes another is added again: its restart would
// end the recordings of all.
func (i *Ingest) look(r *refusals) {
	engine, ok := i.engine.(Taking)
	if !ok {
		return
	}
	uptakes := engine.Uptakes()
	taken := slices.ContainsFunc(uptakes, func(u video.SourceUptake) bool { return u.Uptake == video.Taken })
	one := map[sourceKey]int{}
	for _, u := range uptakes {
		if key := (sourceKey{u.Camera, u.Stream}); u.Uptake == video.Refused {
			one[key] = r.one[key] + 1
		}
	}
	r.one = one
	if taken || len(uptakes) == 0 {
		i.lives(NoCamera)
	}
	switch {
	case taken:
		r.all = 0
		i.addAgain(one)
	case len(one) == 0: // the cameras are not there
		r.all = 0
	default:
		if r.all++; r.all == 1 {
			r.since = time.Now()
		}
	}
}

// addAgain has the loop delete and add the Sources that were refused for long, and
// counts for them anew.
func (i *Ingest) addAgain(refused map[sourceKey]int) {
	for key, n := range refused {
		if n >= maxRefused {
			delete(refused, key)
			i.again.Store(key, true)
			i.log.Warn("the video engine does not take one stream; adding it again", "camera", key.cam, "stream", key.stream)
			i.Notify()
		}
	}
}

// lives notes that the engine is out of a Trouble: one that was left alone is back.
func (i *Ingest) lives(why Trouble) {
	h := i.Hangs()
	if h.Why != why {
		return
	}
	i.log.Info("the video engine is back", "from", why, "after", time.Since(h.Silent).Round(time.Second))
	i.hangs.Store(&Hangs{Restarts: h.Restarts})
	i.down.Store(nil)
}

// givenUp is an engine in Trouble since then: why it is to be started again, or nil while
// the restarts of the hour are used up. Then it is left as it is, and Down says so until
// it is out of it or its next restart is due.
func (i *Ingest) givenUp(why Trouble, since time.Time) error {
	h, now := i.Hangs(), time.Now()
	reason := errSilent
	if why == NoCamera {
		reason = errRefuses
	}
	if h.Within(now) < maxRestarts {
		r := Hung{At: now, Why: why, Silent: now.Sub(since)}
		last := h.Restarts[max(0, len(h.Restarts)-maxRestarts+1):]
		i.hangs.Store(&Hangs{Restarts: append(slices.Clone(last), r), Silent: since, Why: why})
		i.opts.OnHung(r)
		return fmt.Errorf("%w (for %s)", reason, r.Silent.Round(time.Second))
	}
	if h.Why == why {
		return nil // told
	}
	i.hangs.Store(&Hangs{Restarts: h.Restarts, Silent: since, Why: why})
	err := fmt.Errorf("%w since %s; it was started again %d times within an hour, the next time is at %s",
		reason, since.Format("15:04:05"), maxRestarts, h.Restarts[0].At.Add(hangHour).Format("15:04:05"))
	i.down.Store(&err)
	i.log.Error("no video engine: nothing is recorded; it is left alone for now", "err", err)
	return nil
}
