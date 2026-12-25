package pull

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// taker records what it is given; found answers per keyframe number.
type taker struct {
	mu    sync.Mutex
	got   []int // first data byte of each keyframe
	at    []time.Time
	found map[int]bool
	slow  time.Duration
}

func (c *taker) Take(_ context.Context, k Keyframe) bool {
	time.Sleep(c.slow)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got, c.at = append(c.got, int(k.Data[0])), append(c.at, time.Now())
	return c.found[int(k.Data[0])]
}

func (c *taker) numbers() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.got)
}

func numbered(n int) Keyframe { return Keyframe{At: time.Now(), Codec: H264, Data: []byte{byte(n)}} }

func (r *Ring) held() (n, size int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.frames), r.bytes
}

// kept is what an episode that began at start gets first.
func (r *Ring) kept(start time.Time) []Keyframe {
	ks, _ := r.episode(start, time.Now())
	return ks
}

func numbersOf(ks []Keyframe) []int {
	out := make([]int, 0, len(ks))
	for _, k := range ks {
		out = append(out, int(k.Data[0]))
	}
	return out
}

func wantNumbers(t *testing.T, got []int, want ...int) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("keyframes %v, want %v", got, want)
	}
}

// every keeps keyframes from..to, one per step, waiting after each.
func every(r *Ring, step time.Duration, from, to int) {
	for n := from; n <= to; n++ {
		r.keep(numbered(n))
		time.Sleep(step)
	}
}

func TestRingKeepsFiveKeyframesOfTheLastNineSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRing()
		every(r, 1800*time.Millisecond, 1, 4)
		every(r, 500*time.Millisecond, 5, 7) // 7 takes the place of 6
		if n, _ := r.held(); n != 5 {
			t.Fatalf("%d held, want 5", n)
		}
		wantNumbers(t, numbersOf(r.kept(time.Time{})), 2, 3, 4) // a query gives three
		time.Sleep(4500 * time.Millisecond)                     // 5 and 7 are 6 and 5 s old, 4 is 7.8, 3 is 9.6
		wantNumbers(t, numbersOf(r.kept(time.Time{})), 4, 5, 7)
	})
}

func TestRingDropsAgedKeyframesWithoutNewOnes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRing()
		every(r, 2*time.Second, 1, 2) // then the camera goes away
		if n, _ := r.held(); n != 2 {
			t.Fatalf("%d held, want 2", n)
		}
		time.Sleep(5*time.Second + time.Millisecond) // the first is 9 s old
		if n, _ := r.held(); n != 1 {
			t.Fatalf("%d held, want 1", n)
		}
		time.Sleep(2 * time.Second)
		if n, size := r.held(); n != 0 || size != 0 {
			t.Fatalf("%d keyframes, %d bytes still held after 9 s", n, size)
		}
	})
}

func TestRingHoldsAtMostOneMiB(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRing()
		large := func(n, size int) Keyframe {
			k := numbered(n)
			k.Data = append(k.Data, make([]byte, size-1)...)
			return k
		}
		for n := 1; n <= 20; n++ {
			r.keep(large(n, 400<<10))
			time.Sleep(1800 * time.Millisecond)
			if held, size := r.held(); held > 2 || size > 1<<20 {
				t.Fatalf("%d keyframes, %d bytes held", held, size)
			}
		}
		wantNumbers(t, numbersOf(r.kept(time.Time{})), 19, 20)
		r.keep(large(21, 1<<20))
		wantNumbers(t, numbersOf(r.kept(time.Time{})), 21)
	})
}

func TestEpisodeGetsTheKeyframeBeforeItsStartAndThoseAfterOldestFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRing()
		every(r, 2*time.Second, 1, 4) // now is 2 s after 4; they are 8, 6, 4, 2 s old
		for ago, want := range map[time.Duration][]int{
			time.Second:             {4},
			2 * time.Second:         {3, 4}, // at the start counts as after it
			3 * time.Second:         {3, 4},
			5 * time.Second:         {2, 3, 4},
			7 * time.Second:         {1, 2, 3}, // at most three
			8500 * time.Millisecond: {1, 2, 3}, // nothing kept from before the start
		} {
			if got := numbersOf(r.kept(time.Now().Add(-ago))); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("started %v ago: %v, want %v", ago, got, want)
			}
		}
	})
}

func TestEpisodeGetsAtMostThreeKeptKeyframes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRing()
		every(r, 1800*time.Millisecond, 1, 4)
		wantNumbers(t, numbersOf(r.kept(time.Now().Add(-6*time.Second))), 1, 2, 3)
	})
}

// How often the ring still has a keyframe from before an episode's start,
// over all moments the episode may be confirmed at. Low sensitivity confirms
// 4 s after the start; calmed, it is 6 s and up to a second more, because
// each window ends with a frame and the camera's reports are read once a
// second.
func TestRingReachesTheKeyframeBeforeAnEpisodesStart(t *testing.T) {
	const phases = 60                                                // moments looked at between two keyframes
	confirmed := []time.Duration{4000, 6000, 6250, 6500, 7000, 7200} // ms after the start
	for interval, want := range map[time.Duration][]int{             // percent
		500 * time.Millisecond:  {100, 100, 100, 100, 75, 65}, // the count decides
		time.Second:             {100, 100, 100, 100, 100, 90},
		1500 * time.Millisecond: {100, 100, 92, 83, 67, 60}, // thinned to 3 s
		2 * time.Second:         {100, 100, 100, 100, 100, 90},
		2500 * time.Millisecond: {100, 100, 100, 100, 80, 72},
		3 * time.Second:         {100, 100, 92, 83, 67, 60},
		4 * time.Second:         {100, 75, 69, 63, 50, 45},
	} {
		t.Run(interval.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := NewRing()
				every(r, interval, 1, 20)
				reached, moments := make([]int, len(confirmed)), 0
				for n := range 12 {
					r.keep(numbered(n))
					for range phases {
						time.Sleep(interval / phases / 2)
						moments++
						for i, after := range confirmed {
							if start := time.Now().Add(-after * time.Millisecond); r.kept(start)[0].At.Before(start) {
								reached[i]++
							}
						}
						time.Sleep(interval / phases / 2)
					}
				}
				for i, n := range reached {
					if got := 100 * float64(n) / float64(moments); math.Abs(got-float64(want[i])) > 1.5 {
						t.Errorf("confirmed after %d ms: reached in %.1f %%, want %d", confirmed[i], got, want[i])
					}
				}
			})
		})
	}
}

// The newest keyframe is held whatever the interval.
func TestRingAlwaysHoldsTheNewest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRing()
		for n := range 30 {
			r.keep(numbered(n))
			wantNumbers(t, numbersOf(r.kept(time.Now().Add(time.Second))), n)
			time.Sleep(700 * time.Millisecond)
		}
	})
}

// A 2 s interval is not thinned, also when the network makes some arrive
// a little early.
func TestRingKeepsEveryKeyframeAboutTwoSecondsApart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRing()
		for n, wait := range []time.Duration{1990, 2010, 1800, 0} {
			r.keep(numbered(n))
			time.Sleep(wait * time.Millisecond)
		}
		if n, _ := r.held(); n != 4 {
			t.Fatalf("%d held, want 4", n)
		}
	})
}

// serve runs an episode against c for d and waits for it to end.
func serve(r *Ring, start time.Time, c Consumer, d time.Duration, during func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Serve(ctx, start, c) }()
	synctest.Wait() // it has taken the kept ones
	if during != nil {
		during()
	}
	time.Sleep(d)
	cancel()
	<-done
}

// The issue's case: the episode is confirmed 3 s after it began.
func TestServeGivesKeptKeyframesThenNewOnesAtThePace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRing()
		every(r, 2*time.Second, 1, 3) // 6, 4 and 2 s old
		c := &taker{}
		begin := time.Now()
		serve(r, begin.Add(-3*time.Second), c, 0, func() { time.Sleep(100 * time.Millisecond); every(r, time.Second, 4, 13) })
		// 2 is the one before the start, 3 the one after; then every 2.5 s the newest there is.
		wantNumbers(t, c.numbers(), 2, 3, 6, 8, 11, 13)
		for i, at := range c.at[2:] {
			if want := time.Duration(i+1) * 2500 * time.Millisecond; at.Sub(begin) != want {
				t.Errorf("new keyframe %d taken after %v, want %v", i, at.Sub(begin), want)
			}
		}
	})
}

// The pace counts from the first kept keyframe: what c needs for the kept
// ones does not push the first new one back, until it needs longer than the
// pace for them.
func TestServeCountsThePaceFromTheFirstKeptKeyframe(t *testing.T) {
	for _, tc := range []struct{ slow, first, second time.Duration }{
		{300 * time.Millisecond, takeEvery, 2 * takeEvery}, // a picture on a Raspberry Pi
		{time.Second, 3 * time.Second, 3*time.Second + takeEvery},
	} {
		t.Run(tc.slow.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := NewRing()
				every(r, 2*time.Second, 1, 3)
				c := &taker{slow: tc.slow}
				begin := time.Now()
				serve(r, begin.Add(-4*time.Second), c, 0, func() { every(r, 2*time.Second, 4, 7) })
				wantNumbers(t, c.numbers()[:3], 1, 2, 3)
				for i, want := range []time.Duration{0, tc.slow, 2 * tc.slow, tc.first, tc.second} {
					if at := c.at[i].Add(-tc.slow).Sub(begin); at != want {
						t.Errorf("keyframe %d given after %v, want %v", i+1, at, want)
					}
				}
			})
		})
	}
}

func TestServeSkipsTheRestOfTheKeptOnceFound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRing()
		every(r, 2*time.Second, 1, 3)
		c := &taker{found: map[int]bool{1: true}}
		serve(r, time.Now().Add(-5*time.Second), c, 0, func() { time.Sleep(3 * time.Second); every(r, time.Second, 4, 4) })
		wantNumbers(t, c.numbers(), 1, 4) // 2 and 3 were kept, not new
	})
}

// Four are held and three given: the newest is not known to c yet.
func TestServeGivesTheFourthKeptKeyframeAtThePace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRing()
		every(r, 1800*time.Millisecond, 1, 4)
		c := &taker{}
		begin := time.Now()
		serve(r, begin.Add(-6*time.Second), c, 3*time.Second, nil) // the camera sends no more
		wantNumbers(t, c.numbers(), 1, 2, 3, 4)
		if d := c.at[3].Sub(begin); d != takeEvery {
			t.Fatalf("the newest was taken after %v, want %v", d, takeEvery)
		}
	})
}

func TestServeGivesTheFirstNewKeyframeAtOnceWhenNoneWasKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRing()
		c := &taker{}
		begin := time.Now()
		serve(r, begin, c, time.Second, func() { time.Sleep(time.Second); r.keep(numbered(1)) })
		wantNumbers(t, c.numbers(), 1)
		if d := c.at[0].Sub(begin); d != time.Second {
			t.Fatalf("taken after %v, want 1 s", d)
		}
	})
}

func TestServeGivesEachKeyframeAsItArrivesWhenTheyAreFarApart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRing()
		c := &taker{}
		begin := time.Now()
		serve(r, begin, c, 0, func() { every(r, 4*time.Second, 1, 4) })
		wantNumbers(t, c.numbers(), 1, 2, 3, 4)
		for i, at := range c.at {
			if want := time.Duration(i) * 4 * time.Second; at.Sub(begin) != want {
				t.Errorf("keyframe %d taken after %v, want %v", i+1, at.Sub(begin), want)
			}
		}
	})
}

func TestASlowConsumerNeverHoldsUpThePacketPath(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRing()
		r.keep(numbered(0))
		c := &taker{slow: 5 * time.Second}
		serve(r, time.Now(), c, 0, func() {
			time.Sleep(100 * time.Millisecond)
			for n := 1; n <= 12; n++ {
				before := time.Now()
				r.keep(numbered(n))
				if d := time.Since(before); d != 0 {
					t.Errorf("keep took %v", d)
				}
				time.Sleep(time.Second)
			}
		})
		wantNumbers(t, c.numbers(), 0, 5, 10) // the newest replaces the ones it missed
	})
}

func TestServeWaitsOnWhenTheNewestAgedOutUnseen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRing()
		r.keep(numbered(1))
		c := &taker{slow: 20 * time.Second}
		serve(r, time.Now(), c, 0, func() {
			time.Sleep(time.Second)
			r.keep(numbered(2)) // gone when c is ready again
			time.Sleep(25 * time.Second)
			r.keep(numbered(3))
			time.Sleep(time.Second)
		})
		wantNumbers(t, c.numbers(), 1, 3)
	})
}

func TestServeEndsWithItsContextBetweenKeptKeyframes(t *testing.T) {
	r := NewRing()
	r.keep(numbered(1))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &taker{}
	r.Serve(ctx, time.Time{}, c)
	wantNumbers(t, c.numbers())
}

func TestCadenceSaysWhetherKeyframesServe(t *testing.T) {
	// units sends a unit every 100 ms for d, a keyframe every gop (none when 0).
	units := func(r *Ring, d, gop time.Duration) {
		for at := time.Duration(0); at < d; at += 100 * time.Millisecond {
			r.unit(time.Now())
			if gop > 0 && at%gop == 0 {
				r.keyframe(time.Now(), true)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	for name, tc := range map[string]struct {
		play func(*Ring)
		want Cadence
	}{
		"nothing seen":     {func(*Ring) {}, Cadence{State: CadenceUnknown}},
		"too short to say": {func(r *Ring) { units(r, 4300*time.Millisecond, 0) }, Cadence{State: CadenceUnknown}},
		// One lost keyframe doubles the only interval there is.
		"none for one lost":             {func(r *Ring) { units(r, 8200*time.Millisecond, 0) }, Cadence{State: CadenceUnknown}},
		"none for longer than sparse":   {func(r *Ring) { units(r, 59*time.Second, 0) }, Cadence{State: CadenceSparse}},
		"one, then none for longer":     {func(r *Ring) { units(r, time.Second, 2*time.Second); units(r, 8*time.Second, 0) }, Cadence{State: CadenceSparse}},
		"a regular one misses a moment": {func(r *Ring) { units(r, 5*time.Second, 2*time.Second); units(r, 10*time.Second, 0) }, Cadence{CadenceRegular, 2 * time.Second}},
		"one keyframe":                  {func(r *Ring) { units(r, time.Second, 2*time.Second) }, Cadence{State: CadenceUnknown}},
		"one interval":                  {func(r *Ring) { units(r, 3*time.Second, 2*time.Second) }, Cadence{CadenceRegular, 2 * time.Second}},
		"the second of two doubled": {func(r *Ring) {
			units(r, 2100*time.Millisecond, 2*time.Second)
			units(r, 3900*time.Millisecond, 0)
			units(r, 100*time.Millisecond, time.Second)
		}, Cadence{CadenceRegular, 2 * time.Second}},
		"one interval of 5 s":  {func(r *Ring) { units(r, 6*time.Second, 5*time.Second) }, Cadence{CadenceUnknown, 5 * time.Second}},
		"two intervals of 5 s": {func(r *Ring) { units(r, 11*time.Second, 5*time.Second) }, Cadence{CadenceSparse, 5 * time.Second}},
		"one interval of 9 s":  {func(r *Ring) { units(r, 10*time.Second, 9*time.Second) }, Cadence{CadenceSparse, 9 * time.Second}},
		"every 2 s":            {func(r *Ring) { units(r, 5*time.Second, 2*time.Second) }, Cadence{CadenceRegular, 2 * time.Second}},
		"every 4 s":            {func(r *Ring) { units(r, 30*time.Second, 4*time.Second) }, Cadence{CadenceRegular, 4 * time.Second}},
		"every 5 s":            {func(r *Ring) { units(r, 30*time.Second, 5*time.Second) }, Cadence{CadenceSparse, 5 * time.Second}},
		"never":                {func(r *Ring) { units(r, time.Minute+100*time.Millisecond, 0) }, Cadence{State: CadenceNone}},
		"only at the start": {func(r *Ring) { units(r, 5*time.Second, 2*time.Second); units(r, 61*time.Second, 0) },
			Cadence{CadenceNone, 2 * time.Second}},
		"one lost to a gap": {func(r *Ring) {
			units(r, 4*time.Second, 2*time.Second)
			units(r, 2*time.Second, 0)
			units(r, 6*time.Second, 2*time.Second)
		}, Cadence{CadenceRegular, 2 * time.Second}},
		"changed long ago": {func(r *Ring) { units(r, time.Minute, 2*time.Second); units(r, 30*time.Second, 5*time.Second) },
			Cadence{CadenceSparse, 5 * time.Second}},
		"after a reconnect": {func(r *Ring) {
			units(r, 30*time.Second, 5*time.Second)
			r.restart(H264)
			units(r, 5*time.Second, 2*time.Second)
		}, Cadence{CadenceRegular, 2 * time.Second}},
		"none decodes": {func(r *Ring) { r.unit(time.Now()); r.keyframe(time.Now(), false) }, Cadence{State: CadenceUndecodable}},
		"parameter sets came late": {func(r *Ring) {
			r.keyframe(time.Now(), false)
			time.Sleep(2 * time.Second)
			units(r, 3*time.Second, 2*time.Second)
		}, Cadence{CadenceRegular, 2 * time.Second}},
		"undecodable, then none": {func(r *Ring) { r.keyframe(time.Now(), false); units(r, 61*time.Second, 0) },
			Cadence{State: CadenceNone}},
		"offline after a while": {func(r *Ring) { units(r, 5*time.Second, 2*time.Second); time.Sleep(time.Hour) },
			Cadence{CadenceRegular, 2 * time.Second}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := NewRing()
				tc.play(r)
				if got := r.Cadence(); got != tc.want {
					t.Fatalf("%+v, want %+v", got, tc.want)
				}
			})
		})
	}
}

// A Camera whose keyframes serve is never asked for a snapshot (ADR-0025), so
// at no moment after a reconnect may a 4 s interval look sparse: not when the
// first keyframe is lost, or the second, nor when one comes late.
func TestAReconnectDoesNotMakeKeyframesSparse(t *testing.T) {
	const ms = time.Millisecond
	for name, keyframes := range map[string][]time.Duration{
		"all come":            {0, 4000 * ms, 8000 * ms, 12000 * ms},
		"the first is lost":   {4000 * ms, 8000 * ms, 12000 * ms},
		"lost after a wait":   {7900 * ms, 11900 * ms, 15900 * ms},
		"the second is lost":  {0, 8000 * ms, 12000 * ms, 16000 * ms},
		"the second is late":  {0, 4600 * ms, 8000 * ms, 12000 * ms},
		"the first ones late": {100 * ms, 4500 * ms, 8200 * ms, 12100 * ms},
	} {
		t.Run(name, func(t *testing.T) {
			r, t0 := NewRing(), time.Now()
			r.restart(H264)
			for at := time.Duration(0); at < 12*time.Second; at += 100 * ms {
				r.unit(t0.Add(at))
				if slices.Contains(keyframes, at) {
					r.keyframe(t0.Add(at), true)
				}
				if c := r.Cadence(); c.State != CadenceUnknown && c.State != CadenceRegular {
					t.Fatalf("after %v: %+v", at, c)
				}
			}
		})
	}
}
