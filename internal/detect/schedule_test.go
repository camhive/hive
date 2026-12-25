package detect

import (
	"fmt"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

func at(s float64) time.Time { return t0.Add(time.Duration(s * float64(time.Second))) }

func open(q *queue, camera string, opened time.Time) *episode {
	e := &episode{Episode: Episode{Camera: camera}, opened: opened, cancel: func() {}}
	q.open(e)
	return e
}

func (j *job) name() string {
	if j == nil {
		return "nothing"
	}
	return fmt.Sprintf("%s %s", j.episode.Camera, j.request.payload)
}

// taken counts the keyframes of all tests: each is newer than the last.
var taken int

func picture(n string, kept bool) *job {
	taken++
	return &job{request: request{payload: []byte(n)}, at: t0.Add(time.Duration(taken)), kept: kept}
}

func wantNext(t *testing.T, q *queue, now time.Time, interval time.Duration, want string) {
	t.Helper()
	if j, _ := q.next(now, interval); j.name() != want {
		t.Fatalf("%s is next, want %s", j.name(), want)
	}
}

func TestANewerKeyframeReplacesTheWaitingOne(t *testing.T) {
	q := newQueue()
	e := open(q, "a", at(0))
	q.wait(at(0), e, picture("1", false))
	q.wait(at(0), e, picture("2", false))
	wantNext(t, q, at(0), pace, "a 2")
	if _, w := q.next(at(100), pace); w != forever {
		t.Fatalf("something still waits, %v", w)
	}
}

func TestRoundRobinWithABusyCamera(t *testing.T) {
	q := newQueue()
	busy, b, c := open(q, "busy", at(0)), open(q, "b", at(1)), open(q, "c", at(2))
	got := map[string]int{}
	for i := range 30 { // the sidecar takes 1 s; busy always has something new, the others too
		now := at(float64(3 + i))
		for _, e := range []*episode{busy, busy, busy, b, c} {
			q.wait(now, e, picture("x", false))
		}
		j, _ := q.next(now, 0)
		got[j.episode.Camera]++
	}
	if got["busy"] != 10 || got["b"] != 10 || got["c"] != 10 {
		t.Fatalf("served %v, want 10 each", got)
	}
}

func TestACameraGetsAtMostOneKeyframePerInterval(t *testing.T) {
	q := newQueue()
	e := open(q, "a", at(0))
	q.wait(at(0), e, picture("1", false))
	wantNext(t, q, at(0), pace, "a 1")
	q.wait(at(0), e, picture("2", false))
	if j, w := q.next(at(1), pace); j != nil || w != 1500*time.Millisecond {
		t.Fatalf("%s after 1 s, wait %v", j.name(), w)
	}
	if j, w := q.next(at(2.5), 4*time.Second); j != nil || w != 1500*time.Millisecond {
		t.Fatalf("%s before the stretched interval, wait %v", j.name(), w)
	}
	wantNext(t, q, at(2.5), pace, "a 2")
}

// The kept keyframes of an episode's beginning follow at once; they are only
// held back by what the budget stretches.
func TestKeptKeyframesAreNotPaced(t *testing.T) {
	q := newQueue()
	e := open(q, "a", at(0))
	q.wait(at(0), e, picture("1", true))
	wantNext(t, q, at(0), pace, "a 1")
	q.wait(at(0), e, picture("2", true))
	if j, w := q.next(at(0.1), pace+time.Second); j != nil || w != 900*time.Millisecond {
		t.Fatalf("%s, wait %v", j.name(), w)
	}
	wantNext(t, q, at(0.1), pace, "a 2")
}

// Under a stretched interval the first new keyframe comes as long after the
// last kept one as the kept ones after each other, the interval less the
// pace; not a full interval, as the new ones after it.
func TestTheFirstNewKeyframeIsStretchedLikeTheKeptOnes(t *testing.T) {
	q := newQueue()
	e := open(q, "a", at(0))
	for i, now := range []float64{0, 7.5, 15} {
		q.wait(at(now), e, picture(fmt.Sprint(i), true))
		wantNext(t, q, at(now), 10*time.Second, fmt.Sprintf("a %d", i))
	}
	q.wait(at(15), e, picture("new", false))
	if j, w := q.next(at(15), 10*time.Second); j != nil || w != 7500*time.Millisecond {
		t.Fatalf("%s, wait %v", j.name(), w)
	}
	wantNext(t, q, at(22.5), 10*time.Second, "a new")
	q.wait(at(22.5), e, picture("newer", false))
	if j, w := q.next(at(22.5), 10*time.Second); j != nil || w != 10*time.Second {
		t.Fatalf("%s, wait %v", j.name(), w)
	}
}

func TestTheFirstKeyframeOfAnEpisodeGoesFirst(t *testing.T) {
	q := newQueue()
	old := open(q, "old", at(0))
	q.wait(at(0), old, picture("1", false))
	wantNext(t, q, at(0), pace, "old 1")
	q.wait(at(0), old, picture("2", false))
	late, early := open(q, "late", at(10)), open(q, "early", at(9))
	q.wait(at(0), late, picture("1", false))
	q.wait(at(0), early, picture("1", false))
	wantNext(t, q, at(10), time.Hour, "early 1") // old is due since 2.5 s, or not at all when over budget
	q.wait(at(0), early, picture("2", true))
	wantNext(t, q, at(10), pace, "late 1")
	wantNext(t, q, at(10), pace, "old 2")
	wantNext(t, q, at(10), pace, "early 2")
}

// The pace is the Camera's, not the episode's: motion that stops and starts
// again within seconds gets no keyframe sooner and does not go first.
func TestTheNextEpisodeOfACameraIsPacedLikeTheLast(t *testing.T) {
	q := newQueue()
	e := open(q, "flaps", at(0))
	q.wait(at(0), e, picture("1", true))
	wantNext(t, q, at(0), pace, "flaps 1")
	other := open(q, "other", at(0))
	q.wait(at(0), other, picture("1", false))
	wantNext(t, q, at(0.5), pace, "other 1")

	q.close(e)
	e = open(q, "flaps", at(1))
	q.wait(at(0), e, picture("2", true))
	if j, w := q.next(at(1), pace); j != nil || w != 1500*time.Millisecond {
		t.Fatalf("%s, wait %v", j.name(), w)
	}
	if j, w := q.next(at(1), 10*time.Second); j != nil || w != 9*time.Second {
		t.Fatalf("%s before the stretched interval, wait %v", j.name(), w)
	}
	q.wait(at(0), other, picture("2", false))
	quiet := open(q, "quiet", at(3))
	q.wait(at(0), quiet, picture("1", true))
	wantNext(t, q, at(3), pace, "quiet 1")
	wantNext(t, q, at(3), pace, "flaps 2")
	q.wait(at(0), e, picture("3", true)) // the rest of its beginning follows at once, as ever
	wantNext(t, q, at(3), pace, "other 2")
	wantNext(t, q, at(3), pace, "flaps 3")
}

func TestAKeyframeIsSentOnce(t *testing.T) {
	q := newQueue()
	older, sent, dropped := picture("older", true), picture("sent", true), picture("dropped", true)
	e := open(q, "a", at(0))
	q.wait(at(0), e, sent)
	wantNext(t, q, at(0), pace, "a sent")
	q.wait(at(0), e, dropped) // the episode ends before it goes
	q.close(e)
	e = open(q, "a", at(1))
	if q.wait(at(0), e, older) || q.wait(at(0), e, sent) {
		t.Fatal("a keyframe up to the last one sent waits again")
	}
	if !q.wait(at(0), open(q, "b", at(1)), older) {
		t.Fatal("one Camera's keyframes hold up another's")
	}
	if !q.wait(at(0), e, dropped) {
		t.Fatal("a keyframe that was never sent is not taken")
	}
}

// What the queue knows of a Camera's last keyframe is forgotten after a
// minute. So it does not grow with every Camera there ever was, and a clock
// that stepped back does not silence one: its next keyframes seem older than
// the last one sent.
func TestTheQueueForgetsAfterAMinute(t *testing.T) {
	q := newQueue()
	older, sent := picture("older", true), picture("sent", true)
	gone, stays := open(q, "gone", at(0)), open(q, "stays", at(0))
	q.wait(at(0), gone, picture("x", true))
	wantNext(t, q, at(0), pace, "gone x")
	q.close(gone)
	q.wait(at(1), stays, sent)
	wantNext(t, q, at(1), pace, "stays sent")

	if q.wait(at(60.9), stays, older) {
		t.Fatal("forgotten within a minute: a stretched interval may be as long")
	}
	if _, ok := q.last["gone"]; ok || len(q.last) != 1 {
		t.Fatalf("%d Cameras remembered, want one: %v", len(q.last), q.last)
	}
	if !q.wait(at(61), stays, older) {
		t.Fatal("the Camera is still silent after a minute")
	}
	wantNext(t, q, at(61), time.Minute, "stays older")
}

func TestAnEndedEpisodeLeavesNothingWaiting(t *testing.T) {
	q := newQueue()
	ended := 0
	e := &episode{Episode: Episode{Camera: "a"}, cancel: func() { ended++ }}
	q.open(e)
	q.wait(at(0), e, picture("1", false))
	q.close(e)
	wantNext(t, q, at(0), pace, "nothing")
	if q.wait(at(0), e, picture("2", false)) {
		t.Fatal("an ended episode may still wait")
	}
	next := open(q, "a", at(1))
	q.wait(at(0), next, picture("3", false))
	q.close(e) // again, late: it must not end the next one
	wantNext(t, q, at(1), pace, "a 3")
	if ended != 2 {
		t.Fatalf("cancelled %d times", ended)
	}
}

func TestOpeningAgainEndsTheEpisodeBefore(t *testing.T) {
	q := newQueue()
	ended := false
	q.open(&episode{Episode: Episode{Camera: "a"}, cancel: func() { ended = true }})
	open(q, "a", at(1))
	if !ended || len(q.episodes) != 1 {
		t.Fatalf("ended %v, %d open", ended, len(q.episodes))
	}
}

// What waits when the sidecar fails is dropped with its episode; an episode
// with nothing waiting goes on.
func TestDropEndsTheEpisodesThatWait(t *testing.T) {
	q := newQueue()
	inFlight, waiting, idle := open(q, "f", at(0)), open(q, "w", at(0)), open(q, "i", at(0))
	q.wait(at(0), inFlight, picture("1", false))
	j, _ := q.next(at(0), pace)
	q.wait(at(0), waiting, picture("1", false))
	if n := q.drop(j); n != 2 {
		t.Fatalf("%d episodes dropped, want 2", n)
	}
	if q.wait(at(0), inFlight, picture("2", false)) || q.wait(at(0), waiting, picture("2", false)) || !q.wait(at(0), idle, picture("2", false)) {
		t.Fatal("the wrong episodes go on")
	}
	if n := q.drop(nil); n != 1 {
		t.Fatalf("%d dropped with nothing in flight, want 1", n)
	}
}

func TestNothingWaitsWhilePaused(t *testing.T) {
	q := newQueue()
	e := open(q, "a", at(0))
	q.paused = true
	if q.wait(at(0), e, picture("1", false)) {
		t.Fatal("waits in a pause")
	}
	q.paused = false
	if !q.wait(at(0), e, picture("2", false)) {
		t.Fatal("the episode does not go on after the pause")
	}
}

func TestBreaker(t *testing.T) {
	var b breaker
	for i, c := range []struct {
		at     float64
		wait   time.Duration
		paused bool
	}{
		{0, time.Second, false},
		{10, 2 * time.Second, false},
		{600, 2 * time.Second, false}, // the first is ten minutes old
		{602, time.Hour, true},
		{602 + 3600, time.Second, false}, // after the pause it starts afresh
		{602 + 3700, 2 * time.Second, false},
		{602 + 3800, time.Hour, true},
	} {
		if wait, paused := b.failed(at(c.at)); wait != c.wait || paused != c.paused {
			t.Errorf("failure %d: %v, paused %v", i+1, wait, paused)
		}
	}
}

func TestBudgetRoom(t *testing.T) {
	var b budget
	if b.room(at(0)) != 18*time.Second || b.interval(at(0), 1) != pace {
		t.Fatalf("an unused budget: room %v, interval %v", b.room(at(0)), b.interval(at(0), 1))
	}
	b.start(at(0), 4*time.Second)
	b.start(at(0.5), 6*time.Second)
	b.request(at(1), 4*time.Second)
	if w := b.wait(at(1)); w != 0 {
		t.Fatalf("wait %v with room for exactly one more", w)
	}
	b.request(at(2), 4*time.Second)
	if b.room(at(2)) != 0 {
		t.Fatalf("room %v", b.room(at(2)))
	}
	if w := b.wait(at(2)); w != 58*time.Second { // the first 4 s are a minute old, and exactly 4 s fit
		t.Fatalf("wait %v", w)
	}
	if w := b.wait(at(60)); w != 0 {
		t.Fatalf("wait %v once there is room", w)
	}
	if r := b.room(at(60)); r != 4*time.Second {
		t.Fatalf("room %v: the first 4 s are a minute old", r)
	}
}

func TestBudgetLearnsWhatARequestCosts(t *testing.T) {
	var b budget
	b.start(at(0), 5*time.Second) // a start says nothing about it
	for i, c := range []struct{ cpu, cost time.Duration }{{400, 400}, {800, 500}, {100, 400}} {
		b.request(at(1), c.cpu*time.Millisecond)
		if b.cost != c.cost*time.Millisecond {
			t.Errorf("request %d: %v, want %v ms", i, b.cost, int(c.cost))
		}
	}
}

// Every Camera in an episode all the time, on a Raspberry Pi: no minute
// takes more than 30 % of a core, all Cameras are stretched alike and
// steadily, and most of the budget is used.
func TestBudgetStretchesEveryCameraEvenly(t *testing.T) {
	const (
		cameras = 10
		cost    = 234 * time.Millisecond // ADR-0025, the Pi 400
	)
	var b budget
	q := newQueue()
	eps := make([]*episode, 0, cameras)
	for i := range cameras {
		eps = append(eps, open(q, fmt.Sprint(i), t0))
	}
	var sent []time.Time
	times := map[string][]time.Time{}
	kept := map[string]int{}
	end := t0.Add(10 * time.Minute)
	for now := t0; now.Before(end); {
		for _, e := range eps {
			if kept[e.Camera] < 3 { // the burst of an episode's beginning
				q.wait(now, e, picture("k", true))
			} else {
				q.wait(now, e, picture("n", false))
			}
		}
		wait := b.wait(now)
		if wait == 0 {
			var j *job
			if j, wait = q.next(now, b.interval(now, len(q.episodes))); j != nil {
				now = now.Add(cost)
				b.request(now, cost)
				sent = append(sent, now)
				times[j.episode.Camera] = append(times[j.episode.Camera], now)
				kept[j.episode.Camera]++
				continue
			}
		}
		now = now.Add(min(max(wait, time.Millisecond), pace)) // as the Detector does
	}
	for i := range sent {
		n := 0
		for _, s := range sent[i:] {
			if s.Sub(sent[i]) < time.Minute {
				n++
			}
		}
		if used := time.Duration(n) * cost; used > 18*time.Second {
			t.Fatalf("%v of CPU in the minute from %v", used, sent[i].Sub(t0))
		}
	}
	if used := time.Duration(len(sent)) * cost; used < 150*time.Second { // 27 % would be 162 s; the burst costs the rest
		t.Errorf("only %v of CPU used in ten minutes", used)
	}
	for cam, ts := range times {
		if d := len(ts) - len(times["0"]); d < -1 || d > 1 {
			t.Errorf("camera %s judged %d times, camera 0 %d times", cam, len(ts), len(times["0"]))
		}
		for i := 4; i < len(ts); i++ { // 10 × 0.234 s at 27 % is 8.7 s; longer while the burst counts
			limit := 12 * time.Second
			if ts[i].Sub(t0) < 80*time.Second {
				limit = 18 * time.Second
			}
			if gap := ts[i].Sub(ts[i-1]); gap < pace || gap > limit {
				t.Errorf("camera %s waited %v at %v", cam, gap, ts[i].Sub(t0))
			}
		}
	}
}
