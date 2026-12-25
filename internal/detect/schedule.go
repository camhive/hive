package detect

import (
	"maps"
	"math"
	"slices"
	"time"
)

// What ADR-0025, decision 7, sets.
const (
	pace = 2500 * time.Millisecond // a Camera's keyframes, once its episode has begun

	perMinute = 18 * time.Second // the sidecar's CPU time in any minute: 30 % of one core
	// reserve is the part of it that keyframes after an episode's beginning
	// leave alone, so that a new episode finds room at once.
	reserve = perMinute / 10

	failWindow  = 10 * time.Minute
	failLimit   = 3
	pauseFor    = time.Hour
	firstRetry  = time.Second // doubles with each failure in failWindow
	forever     = time.Duration(math.MaxInt64)
	minute      = time.Minute
	costSamples = 4 // a request's CPU time is averaged over about so many
)

// job is one keyframe on its way to the sidecar.
type job struct {
	request request
	at      time.Time // the keyframe's
	kept    bool      // from the beginning of the episode: only its first is paced
	episode *episode
	found   chan bool // gets whether a person was in it; never waited for
}

// queue holds the open episodes, at most one per Camera, each with at most
// one keyframe waiting.
type queue struct {
	episodes map[string]*episode
	last     map[string]sent // by Camera, whatever the episode; for a minute
	paused   bool            // nothing may wait

	unwatched func(episode int64) // Config.Unwatched; may be nil
}

// sent is the last keyframe of a Camera that went to the sidecar. It outlives
// the episode: motion that stops and starts again within seconds finds the
// same keyframes in the ring, and is no reason to look more often. After a
// minute it says nothing any more: no interval is longer, and the ring keeps
// no keyframe so long.
type sent struct {
	when time.Time
	at   time.Time // the keyframe's
}

func newQueue() *queue { return &queue{episodes: map[string]*episode{}, last: map[string]sent{}} }

// open adds an episode; one of the same Camera that is still open ends.
func (q *queue) open(e *episode) {
	if old, ok := q.episodes[e.Camera]; ok {
		q.close(old)
	}
	q.episodes[e.Camera] = e
}

// close ends an episode; what waits of it is dropped.
func (q *queue) close(e *episode) {
	e.cancel()
	if !e.judged {
		q.blind(e)
	}
	if q.episodes[e.Camera] == e {
		delete(q.episodes, e.Camera)
	}
}

// blind tells once that nobody looks for persons in e.
func (q *queue) blind(e *episode) {
	if q.unwatched != nil && !e.blind {
		e.blind = true
		q.unwatched(e.ID)
	}
}

// overdue gives up on an open episode that was not looked at for answerIn,
// and returns in how long to ask again; 0: never. A keyframe that waits its
// turn after an answer is a slower look, however long the budget makes it.
func (q *queue) overdue(now time.Time, e *episode) time.Duration {
	if q.episodes[e.Camera] != e || e.blind {
		return 0
	}
	e.turn(now)
	left := e.looked.Add(answerIn).Sub(now)
	if left <= 0 {
		q.blind(e)
	}
	return max(0, left)
}

// turn counts the time that a keyframe waits its turn after an answer as
// looked at.
func (e *episode) turn(now time.Time) {
	if e.judged && e.waiting != nil {
		e.looked = now
	}
}

// giveUp is blind for every open episode.
func (q *queue) giveUp() {
	for _, e := range q.episodes {
		q.blind(e)
	}
}

// wait lets j wait, in place of an older keyframe of its episode. It returns
// false when the episode is over, detection is paused, or the Camera's
// keyframes up to this one were sent already.
func (q *queue) wait(now time.Time, e *episode, j *job) bool {
	maps.DeleteFunc(q.last, func(_ string, s sent) bool { return now.Sub(s.when) >= minute })
	if q.paused || q.episodes[e.Camera] != e || !j.at.After(q.last[e.Camera].at) {
		return false
	}
	j.episode = e
	e.waiting = j
	return true
}

// next takes the keyframe that goes to the sidecar now: of the Cameras whose
// interval is over, the one served longest ago, so the first keyframe after a
// quiet time goes before all others. With none due it returns in how long
// the next one is.
func (q *queue) next(now time.Time, interval time.Duration) (*job, time.Duration) {
	var first *episode
	wait := forever
	for _, e := range q.episodes {
		if e.waiting == nil {
			continue
		}
		if left := q.due(e, interval).Sub(now); left > 0 {
			wait = min(wait, left)
		} else if first == nil || q.before(e, first) {
			first = e
		}
	}
	if first == nil {
		return nil, wait
	}
	first.turn(now)
	j := first.waiting
	first.waiting = nil
	if first.paced.IsZero() || !j.kept {
		first.paced = now
	}
	q.last[first.Camera] = sent{when: now, at: j.at}
	return j, 0
}

// drop ends the episodes a failed sidecar leaves without an answer: the one
// of j, which was in flight (nil: none), and all that wait. They stay
// motion-only (ADR-0025), so a picture that kills the sidecar is not followed
// by the next one of the same scene. It returns how many.
func (q *queue) drop(j *job) int {
	n := 0
	for _, e := range q.episodes {
		if e.waiting != nil || j != nil && j.episode == e {
			q.blind(e)
			q.close(e)
			n++
		}
	}
	return n
}

// due is when the keyframe that waits in e may go. An episode's first goes an
// interval after the Camera's last one, whatever episode that was of. The
// kept ones that follow go at once, only held back by what the budget
// stretches. A new one is held back by that too, and goes an interval after
// the episode's first or the new one before it: what the kept ones cost does
// not delay it.
func (q *queue) due(e *episode, interval time.Duration) time.Time {
	last := q.last[e.Camera].when
	if e.paced.IsZero() {
		return last.Add(interval)
	}
	at := last.Add(interval - pace)
	if next := e.paced.Add(interval); !e.waiting.kept && next.After(at) {
		return next
	}
	return at
}

// before reports whether e's Camera was served longer ago than o's.
func (q *queue) before(e, o *episode) bool {
	a, b := q.last[e.Camera].when, q.last[o.Camera].when
	if !a.Equal(b) {
		return a.Before(b)
	}
	return e.opened.Before(o.opened)
}

// budget counts the sidecar's CPU time over the last minute.
type budget struct {
	spent []spend // oldest first
	cost  time.Duration
}

type spend struct {
	at  time.Time // when it was counted, so not before it was used
	cpu time.Duration
}

// start counts the CPU time of a start or an end of the sidecar.
func (b *budget) start(at time.Time, cpu time.Duration) { b.spent = append(b.spent, spend{at, cpu}) }

// request counts one request's, and learns what a request costs.
func (b *budget) request(at time.Time, cpu time.Duration) {
	b.start(at, cpu)
	if b.cost == 0 {
		b.cost = cpu
	}
	b.cost += (cpu - b.cost) / costSamples
}

// room is what is left for the minute that ends now.
func (b *budget) room(now time.Time) time.Duration {
	b.spent = slices.DeleteFunc(b.spent, func(s spend) bool { return now.Sub(s.at) >= minute })
	room := perMinute
	for _, s := range b.spent {
		room -= s.cpu
	}
	return room
}

// wait is how long it takes until there is room for one more request.
func (b *budget) wait(now time.Time) time.Duration {
	room := b.room(now)
	for _, s := range b.spent {
		if room >= b.cost {
			break
		}
		room += s.cpu
		if room >= b.cost {
			return s.at.Add(minute).Sub(now)
		}
	}
	return 0
}

// rate is the share of a core that can be used from now on without any
// coming minute going over perMinute, less the reserve; 0 when there is none.
func (b *budget) rate(now time.Time) float64 {
	left := b.room(now) - reserve
	rate := math.Inf(1)
	for _, s := range b.spent { // until s is a minute old, only left can be used
		rate = min(rate, float64(left)/float64(s.at.Add(minute).Sub(now)))
		left += s.cpu
	}
	return max(0, min(rate, float64(left)/float64(minute)))
}

// interval is the time between two keyframes of a Camera with so many
// Cameras in an episode. It is the same for all, and it grows before the
// budget is used up, so that no Camera waits for a minute to pass.
func (b *budget) interval(now time.Time, cameras int) time.Duration {
	round := float64(cameras) * float64(b.cost) // the CPU time to serve each Camera once
	if round == 0 {
		return pace
	}
	return max(pace, time.Duration(min(round/b.rate(now), float64(minute))))
}

// breaker decides how long detection rests after a failure of the sidecar.
type breaker struct{ failures []time.Time }

// failed notes a timeout, a crash or a start that failed. After the third
// in ten minutes detection pauses for an hour.
func (b *breaker) failed(now time.Time) (wait time.Duration, paused bool) {
	b.failures = slices.DeleteFunc(b.failures, func(t time.Time) bool { return now.Sub(t) >= failWindow })
	b.failures = append(b.failures, now)
	if n := len(b.failures); n < failLimit {
		return firstRetry << (n - 1), false
	}
	return pauseFor, true
}
