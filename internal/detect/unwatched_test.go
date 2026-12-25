package detect

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// told notes what Config.Unwatched is given and when.
type told struct {
	mu    sync.Mutex
	began time.Time
	of    []string
}

func (u *told) take(episode int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.of = append(u.of, fmt.Sprintf("%d@%v", episode, time.Since(u.began).Round(100*time.Millisecond).Seconds()))
}

func (u *told) want(t *testing.T, want ...string) {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if !slices.Equal(u.of, want) {
		t.Fatalf("unwatched episodes %q, want %q", u.of, want)
	}
}

// watchedLab runs l and tells u of the episodes nobody looks at.
func watchedLab(l *lab) (*Detector, *sinkOf, *told) {
	u := &told{began: time.Now()}
	d, sink := l.run(func(c *Config) { c.Unwatched = u.take })
	return d, sink, u
}

func gate(id int64, frames Keyframes) Episode {
	return Episode{ID: id, Camera: "gate", Start: time.Now(), Keyframes: frames}
}

// #226: who wants to hear of persons only must hear of an episode nobody
// looks at. One that got an answer, whatever it was, is looked at.
func TestAnEpisodeWithAnAnswerIsWatched(t *testing.T) {
	for _, picture := range []string{"nobody", "person 0.9", "person 0.1"} {
		synctest.Test(t, func(t *testing.T) {
			d, _, u := watchedLab(&lab{})
			defer d.Close()
			pass(time.Second)
			d.Begin(gate(1, always(picture)))
			pass(time.Minute)
			d.End("gate")
			pass(time.Minute)
			u.want(t)
		})
	}
}

func TestAnEpisodeWithoutAnAnswerIsUnwatchedOnce(t *testing.T) {
	silent := serves(func(ctx context.Context, _ func(string, bool) bool) { <-ctx.Done() })
	for name, c := range map[string]struct {
		frames Keyframes
		lacks  codec
		ends   time.Duration // the episode's length
		want   string
	}{
		"no keyframe":                         {frames: silent, ends: time.Minute, want: "1@16"},
		"no keyframe until an early end":      {frames: silent, ends: 5 * time.Second, want: "1@6"},
		"pictures the sidecar cannot decode":  {frames: always("refuse"), ends: time.Minute, want: "1@16"},
		"a codec the sidecar does not decode": {frames: always("nobody"), lacks: codecH264, ends: time.Minute, want: "1@16"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, _, u := watchedLab(&lab{lacks: c.lacks})
				defer d.Close()
				pass(time.Second)
				d.Begin(gate(1, c.frames))
				pass(c.ends)
				d.End("gate")
				pass(time.Minute)
				u.want(t, c.want)
			})
		})
	}
}

// steps sends each picture at its second of the episode, and then nothing
// until the episode ends.
func steps(at ...any) serves {
	return func(ctx context.Context, take func(string, bool) bool) {
		began := time.Now()
		for i := 0; i < len(at); i += 2 {
			time.Sleep(time.Until(began.Add(time.Duration(at[i].(float64) * float64(time.Second)))))
			take(at[i+1].(string), false)
		}
		<-ctx.Done()
	}
}

// A person may come after the first answer. So an episode is unwatched too
// when its answers stop for 15 s while the motion goes on (counted from the
// last one, or from the keyframe after it that got none), and when it ends
// with a keyframe that got none.
func TestAnEpisodeWhoseAnswersStopIsUnwatched(t *testing.T) {
	for name, c := range map[string]struct {
		frames Keyframes
		ends   time.Duration
		want   []string
	}{
		"the keyframes stop":                 {steps(0.0, "nobody", 5.0, "nobody"), time.Minute, []string{"1@21"}},
		"the first is the last, and late":    {steps(10.0, "nobody"), time.Minute, []string{"1@26"}},
		"they stop, and it ends before 15 s": {steps(0.0, "nobody", 5.0, "nobody"), 19 * time.Second, nil},
		"refusals after an answer":           {steps(0.0, "nobody", 5.0, "refuse", 10.0, "refuse", 15.0, "refuse", 25.0, "nobody"), time.Minute, []string{"1@21"}},
		"a refusal is the last of it":        {steps(0.0, "nobody", 5.0, "refuse"), 8 * time.Second, []string{"1@9"}},
		"one refusal among answers":          {steps(0.0, "nobody", 5.0, "refuse", 10.0, "nobody", 20.0, "nobody"), 30 * time.Second, nil},
		"answers up to 15 s apart":           {steps(0.0, "nobody", 14.0, "nobody", 28.0, "nobody"), 40 * time.Second, nil},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, _, u := watchedLab(&lab{})
				defer d.Close()
				pass(time.Second)
				d.Begin(gate(1, c.frames))
				pass(c.ends)
				d.End("gate")
				pass(time.Minute)
				u.want(t, c.want...)
			})
		})
	}
}

// A camera that is set to a codec the sidecar lacks in the middle of an
// episode gives no more answers either.
func TestAnEpisodeWhoseCodecChangesIsUnwatched(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{}
		d, _, u := watchedLab(l)
		defer d.Close()
		pass(time.Second)
		d.Begin(gate(1, always("nobody")))
		pass(6 * time.Second)
		l.mu.Lock()
		l.lacks = codecH264
		l.mu.Unlock()
		pass(4 * time.Second)
		u.want(t)
		d.End("gate")
		u.want(t, "1@11")
	})
}

// A keyframe that waits because the CPU budget is short has its turn: that
// is a slower look, not none. The interval grows beyond 15 s here.
func TestAKeyframeThatWaitsForTheBudgetIsNoSilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{takes: 1500 * time.Millisecond}
		d, _, u := watchedLab(l)
		defer d.Close()
		pass(time.Second)
		for id := range int64(4) {
			d.Begin(Episode{ID: id, Camera: fmt.Sprint("camera ", id), Start: time.Now(), Keyframes: always("nobody")})
		}
		pass(10 * time.Minute)
		u.want(t)
		if n := len(l.seen()); n < 40 || n > 4*10*60/15 {
			t.Fatalf("%d keyframes judged: the budget did not stretch the interval beyond 15 s", n)
		}
	})
}

// A failure ends detection for the episode whose keyframe it was and those
// that wait then; an idle one goes on with the next sidecar.
func TestAnEpisodeTheSidecarFailedOnIsUnwatched(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, sink, u := watchedLab(&lab{})
		defer d.Close()
		pass(time.Second)
		d.Begin(Episode{ID: 2, Camera: "yard", Start: time.Now(), Keyframes: serves(func(ctx context.Context, take func(string, bool) bool) {
			for ctx.Err() == nil {
				take("person 0.9", false)
				time.Sleep(10 * time.Second)
			}
		})})
		pass(time.Second)
		d.Begin(gate(1, serves(func(_ context.Context, take func(string, bool) bool) {
			take("nobody", false)
			time.Sleep(pace)
			take("hang", false)
		})))
		pass(time.Minute)
		u.want(t, "1@6.5")
		if n := len(sink.decisions()); n < 6 {
			t.Fatalf("%d decisions for the other camera", n)
		}
	})
}

// In a pause nobody looks, so every open episode is unwatched, also one that
// had an answer; so is every one when the Detector is closed. A sidecar
// that runs is what Works says.
func TestAPauseAndCloseLeaveEveryEpisodeUnwatched(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{start: func(n int) error {
			if n == 1 || n == 2 {
				return errors.New("broken")
			}
			return nil
		}}
		d, _, u := watchedLab(l)
		if d.Works() != false {
			t.Error("works before its start")
		}
		pass(time.Second)
		if !d.Works() {
			t.Error("does not work")
		}
		d.Begin(Episode{ID: 2, Camera: "yard", Start: time.Now(), Keyframes: serves(func(ctx context.Context, take func(string, bool) bool) { take("nobody", false); <-ctx.Done() })})
		pass(time.Second)
		d.Begin(gate(1, serves(func(_ context.Context, take func(string, bool) bool) { take("die later", false) })))
		pass(2 * time.Second) // one second after the keyframe it dies, idle, and starts again a second later
		u.want(t)
		pass(4 * time.Second)
		if d.Works() || !d.Ready() {
			t.Errorf("in the pause: works %v, ready %v", d.Works(), d.Ready())
		}
		u.mu.Lock()
		slices.Sort(u.of)
		u.mu.Unlock()
		u.want(t, "1@6", "2@6")
		pass(2 * time.Hour)
		if !d.Works() {
			t.Error("does not work after the pause")
		}
		d.End("gate")
		d.End("yard")
		d.Begin(gate(3, always("nobody")))
		pass(time.Minute)
		d.Close()
		if d.Works() {
			t.Error("works after Close")
		}
		d.Begin(gate(4, always("nobody")))
		if u.mu.Lock(); len(u.of) != 4 {
			t.Errorf("after Close: %q", u.of)
		}
		u.mu.Unlock()
	})
}
