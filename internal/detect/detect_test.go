package detect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/camhive/hive/internal/events"
	"github.com/camhive/hive/internal/pull"
	"github.com/camhive/hive/internal/store"
)

// sinkOf collects decisions.
type sinkOf struct {
	mu  sync.Mutex
	got []Decision
}

func (s *sinkOf) Found(_ context.Context, d Decision) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, d)
}

func (s *sinkOf) decisions() []Decision {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.got)
}

// timeline is an events.Sink that notes the Hive events.
type timeline struct {
	began, ended []time.Time
	data         []string
}

func (l *timeline) Begin(_ context.Context, e store.Event) (int64, error) {
	if e.Kind != KindDegraded || e.Camera != "" {
		return 0, fmt.Errorf("event %+v", e)
	}
	l.began = append(l.began, e.At)
	l.data = append(l.data, string(e.Data))
	return int64(len(l.began)), nil
}

func (l *timeline) End(_ context.Context, _ int64, end time.Time) error {
	l.ended = append(l.ended, end)
	return nil
}

// stub is a sidecar on the test's clock. What it is asked decides what it
// does, as the fake binary's.
type stub struct {
	lab  *lab
	used time.Duration
	dead chan struct{}
}

// pass lets time pass and everything that is due then happen.
func pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// lab makes stubs and notes what they see.
type lab struct {
	start  func(n int) error // how start number n (from 0) goes; nil: well
	takes  time.Duration     // for each request, in time and in CPU
	stalls time.Duration     // for each request, in time alone: the machine is busy
	boot   time.Duration     // the CPU time of a start
	lacks  codec             // what it does not offer
	starts []time.Time
	asked  []string // pictures, with the second they were sent
	began  time.Time
	alive  atomic.Int32

	mu       sync.Mutex
	pictures []string // what asked holds, without the times
	full     int      // how many of them came with the limit of a full stream
}

func (l *lab) seen() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.pictures)
}

func (l *lab) spawn(context.Context) (sidecar, error) {
	l.starts = append(l.starts, time.Now())
	l.alive.Add(1)
	return &stub{lab: l, dead: make(chan struct{})}, nil
}

func (s *stub) handshake() error {
	s.used = s.lab.boot
	if s.lab.start != nil {
		return s.lab.start(len(s.lab.starts) - 1)
	}
	return nil
}

func (s *stub) judge(r request) (answer, error) {
	p := scene(r.payload)
	s.lab.mu.Lock()
	s.lab.asked = append(s.lab.asked, fmt.Sprintf("%s@%v", p, time.Since(s.lab.began).Round(100*time.Millisecond).Seconds()))
	s.lab.pictures = append(s.lab.pictures, p)
	if r.full {
		s.lab.full++
	}
	s.lab.mu.Unlock()
	time.Sleep(s.lab.takes + s.lab.stalls)
	s.used += s.lab.takes
	var score float64
	switch n, _ := fmt.Sscanf(p, "person %f", &score); {
	case n == 1:
		return answer{best: &sighting{score: score, box: Box{0.1, 0.2, 0.3, 0.9}, width: 2, height: 2, rgb: make([]byte, 12)}}, nil
	case p == "hang":
		pass(2 * time.Second)
		return answer{}, errDeadline
	case p == "refuse":
		return answer{refused: "decode_failed"}, nil
	case p == "bad":
		return answer{refused: "bad_request"}, nil
	case p == "die later":
		time.AfterFunc(time.Second, func() { close(s.dead) })
	}
	return answer{}, nil
}

func (s *stub) offers(c codec) bool {
	s.lab.mu.Lock()
	defer s.lab.mu.Unlock()
	return c != s.lab.lacks
}
func (s *stub) model() Model            { return Model{} }
func (s *stub) exited() <-chan struct{} { return s.dead }
func (s *stub) cpu() time.Duration      { return s.used }
func (s *stub) end(err error) error     { s.lab.alive.Add(-1); return err }

// serves is an episode's Keyframes from a function.
type serves func(ctx context.Context, take func(picture string, kept bool) bool)

func (f serves) Serve(ctx context.Context, start time.Time, c pull.Consumer) {
	at := start.Add(-time.Microsecond)
	f(ctx, func(picture string, kept bool) bool {
		at = at.Add(time.Nanosecond) // each kept one is newer than the last
		if !kept {
			time.Sleep(time.Millisecond) // after the episode was opened
			at = time.Now()
		}
		return c.Take(ctx, pull.Keyframe{At: at, Codec: pull.H264, Data: []byte(picture)})
	})
}

// always sends the same picture at the ring's pace while the episode lasts.
func always(picture string) serves {
	return func(ctx context.Context, take func(string, bool) bool) {
		for ctx.Err() == nil {
			take(picture, false)
			select {
			case <-ctx.Done():
			case <-time.After(pace):
			}
		}
	}
}

func (l *lab) run(change func(*Config)) (*Detector, *sinkOf) {
	l.began = time.Now()
	sink := &sinkOf{}
	cfg := Config{Sink: sink}
	if change != nil {
		change(&cfg)
	}
	cfg.applyDefaults()
	return run(cfg, l.spawn), sink
}

// log is what was asked so far, with the times.
func (l *lab) log() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.asked)
}

func (l *lab) wantAsked(t *testing.T, want ...string) {
	t.Helper()
	if got := l.log(); !slices.Equal(got, want) {
		t.Fatalf("asked %q, want %q", got, want)
	}
}

func TestAPersonReachesTheSink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{takes: 100 * time.Millisecond}
		var log bytes.Buffer
		d, sink := l.run(func(c *Config) { c.Logger = slog.New(slog.NewTextHandler(&log, nil)) })
		defer d.Close()
		start := time.Now().Add(-3 * time.Second)
		found := map[string]bool{}
		d.Begin(Episode{ID: 7, Camera: "gate", Start: start, Keyframes: serves(func(_ context.Context, take func(string, bool) bool) {
			for _, p := range []string{"nobody", "refuse", "bad", "person 0.4499", "person 0.45"} {
				found[p] = take(p, true)
			}
		})})
		pass(time.Second)
		if !found["person 0.45"] || len(found) != 5 {
			t.Fatalf("found %v", found)
		}
		delete(found, "person 0.45")
		for p, f := range found {
			if f {
				t.Errorf("%q counts as a person", p)
			}
		}
		if s := log.String(); strings.Count(s, "level=") != 1 || !strings.Contains(s, "level=ERROR") || !strings.Contains(s, "bad_request") {
			t.Errorf("want the hive's own mistake in the log and nothing else:\n%s", s)
		}
		got := sink.decisions()
		if len(got) != 1 {
			t.Fatalf("%d decisions, want 1: %+v", len(got), got)
		}
		x := got[0]
		if x.Camera != "gate" || x.Episode != 7 || start.Sub(x.At).Round(time.Millisecond) != 0 || x.Class != "person" || x.Score != 0.45 || x.Box != (Box{0.1, 0.2, 0.3, 0.9}) {
			t.Errorf("decision %+v", x)
		}
		if img, err := jpeg.Decode(bytes.NewReader(x.Picture)); err != nil || img.Bounds().Dx() != 2 {
			t.Errorf("picture: %v", err)
		}
	})
}

// Ready is what a Hive declares analytics.objects by (ADR-0025, decision 4):
// not before a sidecar has passed its start, and then also while detection
// pauses because later ones fail.
func TestReadyOnceASidecarPassedItsStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{start: func(n int) error {
			if n == 0 || n > 1 {
				return errSelfTest
			}
			return nil
		}}
		d, _ := l.run(nil)
		defer d.Close()
		pass(500 * time.Millisecond)
		if d.Ready() {
			t.Fatal("ready after a start that failed")
		}
		pass(time.Second)
		if !d.Ready() {
			t.Fatal("not ready with a sidecar that passed its start")
		}
		d.Begin(Episode{Camera: "gate", Start: time.Now(), Keyframes: always("hang")})
		pass(time.Minute)
		if len(l.starts) != 3 || !d.Ready() {
			t.Fatalf("after %d starts, in the pause: ready = %v", len(l.starts), d.Ready())
		}
	})
}

func TestKeyframesOfAnEpisodeComeEvery2500ms(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{takes: 100 * time.Millisecond}
		d, sink := l.run(nil)
		defer d.Close()
		d.Begin(Episode{Camera: "gate", Start: time.Now(), Keyframes: always("person 0.9")})
		pass(6 * time.Second)
		d.End("gate")
		pass(time.Minute)
		l.wantAsked(t, "person 0.9@0", "person 0.9@2.5", "person 0.9@5") // nothing after the end
		if n := len(sink.decisions()); n != 3 {
			t.Errorf("%d decisions", n)
		}
	})
}

// Motion that flaps: Begin, End, Begin within 2 s, with the same keyframes
// still kept. None is judged twice, the new ones keep the Camera's pace, and
// each Decision names the episode it was made for.
func TestAFlappingCameraIsJudgedOnceAndPaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{takes: 100 * time.Millisecond}
		d, sink := l.run(nil)
		defer d.Close()
		t0 := time.Now()
		ring := func(ages ...time.Duration) consumer {
			return func(ctx context.Context, c pull.Consumer) {
				for _, age := range ages {
					c.Take(ctx, pull.Keyframe{At: t0.Add(age), Codec: pull.H264, Data: fmt.Appendf(nil, "person 0.9 at %v", age)})
				}
			}
		}
		d.Begin(Episode{ID: 1, Camera: "gate", Start: t0, Keyframes: ring(-3*time.Second, -time.Second)})
		pass(500 * time.Millisecond)
		d.End("gate")
		pass(time.Second)
		d.Begin(Episode{ID: 2, Camera: "gate", Start: t0, Keyframes: ring(-3*time.Second, -time.Second, time.Second)})
		pass(10 * time.Second)
		l.wantAsked(t, "person 0.9 at -3s@0", "person 0.9 at -1s@0.1", "person 0.9 at 1s@2.6")
		episodes := make([]int64, 0, 3)
		for _, x := range sink.decisions() {
			episodes = append(episodes, x.Episode)
		}
		if !slices.Equal(episodes, []int64{1, 1, 2}) {
			t.Fatalf("decisions for the episodes %v", episodes)
		}
	})
}

// The pace of an episode counts from its first kept keyframe, so what the kept
// ones cost, 300 ms each on a Raspberry Pi, does not push back the new ones.
// When a busy machine makes them take longer than the pace, the first new one
// goes at once and the next is paced by it.
func TestTheKeptKeyframesDoNotDelayTheFirstNewOne(t *testing.T) {
	for stalls, want := range map[time.Duration][]string{
		0:                      {"kept 1@0", "kept 2@0.3", "kept 3@0.6", "new 1@2.5", "new 2@5"},
		700 * time.Millisecond: {"kept 1@0", "kept 2@1", "kept 3@2", "new 1@3", "new 2@5.5"},
	} {
		t.Run(stalls.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := &lab{takes: 300 * time.Millisecond, stalls: stalls}
				d, _ := l.run(nil)
				defer d.Close()
				d.Begin(Episode{Camera: "gate", Start: time.Now(), Keyframes: serves(func(_ context.Context, take func(string, bool) bool) {
					for _, p := range []string{"kept 1", "kept 2", "kept 3"} {
						take(p, true)
					}
					take("new 1", false)
					time.Sleep(2 * time.Second) // new 1 went meanwhile
					take("new 2", false)
				})})
				pass(10 * time.Second)
				l.wantAsked(t, want...)
			})
		})
	}
}

// A picture that kills the sidecar is not sent again by the Camera's next
// episode, though the ring still has it.
func TestTheKeyframeThatFailedIsNotSentAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{}
		d, _ := l.run(nil)
		defer d.Close()
		k := pull.Keyframe{At: time.Now(), Codec: pull.H264, Data: []byte("hang")}
		again := consumer(func(ctx context.Context, c pull.Consumer) { c.Take(ctx, k) })
		for range 3 {
			d.Begin(Episode{Camera: "gate", Start: k.At, Keyframes: again})
			pass(5 * time.Second)
		}
		l.wantAsked(t, "hang@0")
	})
}

func TestOutsideEpisodesTheSidecarIdles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{}
		d, _ := l.run(nil)
		defer d.Close()
		pass(24 * time.Hour)
		l.wantAsked(t)
		if len(l.starts) != 1 {
			t.Fatalf("%d starts in a quiet day", len(l.starts))
		}
	})
}

func TestTheFirstKeyframeWaitsForTheSidecarToStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{start: func(int) error { time.Sleep(5 * time.Second); return nil }}
		d, sink := l.run(nil)
		defer d.Close()
		d.Begin(Episode{Camera: "gate", Start: time.Now(), Keyframes: serves(func(_ context.Context, take func(string, bool) bool) { take("person 0.9", true) })})
		pass(6 * time.Second)
		if len(sink.decisions()) != 1 {
			t.Fatal("no decision once it had started")
		}
	})
}

// A miss of the deadline: the sidecar is started again after a second, the
// episode in flight and the ones waiting get no more, a Camera with nothing
// waiting goes on, and so does the next episode.
func TestAHungSidecarIsReplaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{}
		d, sink := l.run(nil)
		defer d.Close()
		once := func(p string) serves {
			return func(ctx context.Context, take func(string, bool) bool) {
				take(p, true)
				always("again "+p)(ctx, take)
			}
		}
		later := serves(func(ctx context.Context, take func(string, bool) bool) {
			time.Sleep(4 * time.Second)
			take("person 0.9", false)
		})
		d.Begin(Episode{Camera: "later", Start: time.Now(), Keyframes: later})
		d.Begin(Episode{Camera: "hangs", Start: time.Now(), Keyframes: once("hang")})
		pass(time.Second)
		d.Begin(Episode{Camera: "waits", Start: time.Now(), Keyframes: once("nobody")})
		pass(9 * time.Second)
		l.wantAsked(t, "hang@0", "person 0.9@4")
		if len(l.starts) != 2 || l.starts[1].Sub(l.starts[0]) != 3*time.Second { // 2 s of deadline, 1 s of rest
			t.Fatalf("starts %v", l.starts)
		}
		d.Begin(Episode{Camera: "hangs", Start: time.Now(), Keyframes: once("person 0.8")})
		pass(time.Second)
		if n := len(sink.decisions()); n != 2 {
			t.Fatalf("%d decisions, want 2", n)
		}
		if n := l.alive.Load(); n != 1 {
			t.Fatalf("%d sidecars alive", n)
		}
	})
}

func TestADeathWhileIdleIsAFailureToo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{}
		d, _ := l.run(nil)
		defer d.Close()
		d.Begin(Episode{Camera: "gate", Start: time.Now(), Keyframes: serves(func(_ context.Context, take func(string, bool) bool) { take("die later", true) })})
		pass(10 * time.Second)
		if len(l.starts) != 2 {
			t.Fatalf("%d starts", len(l.starts))
		}
	})
}

// Three failures in ten minutes: an hour of rest and one Hive event, however
// often it fails again; the event ends once detection has run for ten
// minutes.
func TestThreeFailuresPauseDetectionAndRaiseOneEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broken := errors.New("broken")
		l := &lab{start: func(n int) error {
			if n < 6 {
				return broken
			}
			return nil
		}}
		line := &timeline{}
		d, _ := l.run(func(c *Config) { c.Degraded = events.NewCondition(line, "", KindDegraded) })
		defer d.Close()
		at0 := time.Now()

		pass(10 * time.Minute)
		d.Begin(Episode{Camera: "gate", Start: time.Now(), Keyframes: always("person 0.9")})
		pass(time.Minute)
		l.wantAsked(t)
		if len(line.began) != 1 || line.began[0].Sub(at0) != 3*time.Second {
			t.Fatalf("degraded at %v", line.began)
		}
		if line.data[0] != `{"reason":"start_failed"}` {
			t.Errorf("degraded with %s", line.data[0])
		}

		pass(3 * time.Hour)
		after := make([]time.Duration, 0, 7)
		for _, s := range l.starts {
			after = append(after, s.Sub(at0))
		}
		hour := time.Hour + 3*time.Second
		want := []time.Duration{0, time.Second, 3 * time.Second, hour, hour + time.Second, hour + 3*time.Second, 2 * hour}
		if !slices.Equal(after, want) {
			t.Fatalf("starts after %v, want %v", after, want)
		}
		if len(line.began) != 1 || len(line.ended) != 1 || line.ended[0].Sub(at0) != 2*hour+10*time.Minute {
			t.Fatalf("degraded %v, ended %v", line.began, line.ended)
		}
	})
}

func TestWhyDetectionIsDegraded(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("%w: %w", errNotStarted, fmt.Errorf("%w: 2, want 1", errProtocol)), "protocol_version"},
		{fmt.Errorf("%w: %w", errNotStarted, errUnconfined), "unconfined"},
		{fmt.Errorf("%w: %w", errNotStarted, errDeadline), "start_failed"},
		{fmt.Errorf("%w: %w", errNotStarted, errSelfTest), "start_failed"},
		{fmt.Errorf("%w: %w", errNotStarted, os.ErrPermission), "start_failed"},
		{fmt.Errorf("%w: %w", errNotStarted, fmt.Errorf("%w: x", ErrUserRefused)), "user_refused"},
		{fmt.Errorf("%w: %w", errNotStarted, fmt.Errorf("%w: x", ErrFilesChanged)), "files_changed"},
		{fmt.Errorf("%w: %w", errNotStarted, fmt.Errorf("%w: x", ErrDirectoryRefused)), "directory_refused"},
		{errDeadline, "timeout"},
		{errMemory, "memory"},
		{malformed("x"), "bad_answers"},
		{fmt.Errorf("%w: crashed (%w)", errEnded, errClosed), "crash"},
		{errGaveUp, "crash"},
	} {
		if got := Reason(c.err); got != c.want {
			t.Errorf("%v: %s, want %s", c.err, got, c.want)
		}
	}
}

// A codec that the sidecar does not offer is not sent and is no failure. The
// log says so once for each Camera.
func TestACodecTheSidecarLacks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{lacks: codecH264}
		var log bytes.Buffer
		d, _ := l.run(func(c *Config) { c.Logger = slog.New(slog.NewTextHandler(&log, nil)) })
		defer d.Close()
		h265 := consumer(func(ctx context.Context, c pull.Consumer) {
			c.Take(ctx, pull.Keyframe{At: time.Now(), Codec: pull.H265, Data: []byte("nobody")})
		})
		d.Begin(Episode{Camera: "new", Start: time.Now(), Keyframes: h265})
		for _, cam := range []string{"a", "b", "a"} {
			d.Begin(Episode{Camera: cam, Start: time.Now(), Keyframes: serves(func(ctx context.Context, take func(string, bool) bool) {
				if take("x", true) {
					t.Error("found in a picture that was not sent")
				}
				always("y")(ctx, take)
			})})
			pass(10 * time.Second)
		}
		l.wantAsked(t, "nobody@0")
		if s := log.String(); strings.Count(s, "level=") != 2 || strings.Count(s, "camera=a") != 1 || strings.Count(s, "camera=b") != 1 || !strings.Contains(s, "codec=h264") {
			t.Errorf("want one line for each Camera:\n%s", s)
		}
	})
}

// It is said again of a Camera that comes back after more than a day, and
// Cameras that are gone are not remembered.
func TestTheLackingCodecIsForgottenAfterADay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{lacks: codecH264}
		var log bytes.Buffer
		d, _ := l.run(func(c *Config) { c.Logger = slog.New(slog.NewTextHandler(&log, nil)) })
		seen := func(cam string) {
			d.Begin(Episode{Camera: cam, Start: time.Now(), Keyframes: serves(func(_ context.Context, take func(string, bool) bool) { take("x", true) })})
			pass(time.Second)
			d.End(cam)
		}
		seen("a")
		for range 3 { // in use: three times in three days
			pass(23 * time.Hour)
			seen("a")
		}
		if n := strings.Count(log.String(), "camera=a"); n != 1 {
			t.Errorf("said %d times of a Camera in use", n)
		}
		pass(25 * time.Hour)
		seen("b")
		seen("a")
		if n := strings.Count(log.String(), "camera=a"); n != 2 {
			t.Errorf("said %d times, want again after a day", n)
		}
		pass(25 * time.Hour)
		seen("b")
		d.Close()
		if len(d.told) != 1 {
			t.Errorf("%d Cameras remembered, want one", len(d.told))
		}
	})
}

func TestAnEpisodeGoesOnAfterThePause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{start: func(n int) error {
			if n < 3 {
				return errClosed
			}
			return nil
		}}
		d, sink := l.run(nil) // no Condition: nobody wants to know
		defer d.Close()
		pass(time.Minute)
		d.Begin(Episode{Camera: "gate", Start: time.Now(), Keyframes: always("person 0.9")})
		waited := make(chan time.Duration, 1)
		d.Begin(Episode{Camera: "yard", Start: time.Now(), Keyframes: serves(func(_ context.Context, take func(string, bool) bool) {
			began := time.Now()
			if take("person 0.9", true) {
				t.Error("found in the pause")
			}
			waited <- time.Since(began)
		})})
		pass(time.Second)
		if len(waited) != 1 || <-waited != 0 {
			t.Error("a kept keyframe waits for the end of the pause")
		}
		pass(58 * time.Minute)
		if len(sink.decisions()) != 0 {
			t.Fatal("a decision in the pause")
		}
		pass(2 * time.Minute)
		if len(sink.decisions()) == 0 {
			t.Fatal("no decision after the pause")
		}
	})
}

// Ten Cameras in episodes with a sidecar that takes 0.5 s of CPU each time.
func TestTheDetectorKeepsTheCPUBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{takes: 500 * time.Millisecond}
		d, _ := l.run(nil)
		defer d.Close()
		for i := range 10 {
			d.Begin(Episode{Camera: fmt.Sprint(i), Start: time.Now(), Keyframes: always(fmt.Sprint(i))})
		}
		pass(3 * time.Minute)
		before := len(l.log())
		if used := time.Duration(before) * l.takes; used > 3*perMinute || used < 2*perMinute {
			t.Errorf("%v of CPU in 3 minutes", used)
		}
		d.Begin(Episode{Camera: "new", Start: time.Now(), Keyframes: always("new")})
		pass(2 * time.Second)
		if !slices.ContainsFunc(l.log()[before:], func(s string) bool { return s[:3] == "new" }) {
			t.Errorf("a new episode waits behind the others: %v", l.log()[before:])
		}
	})
}

// A keyframe held back by the budget goes as soon as there is room, also
// when no other arrives meanwhile.
func TestAHeldBackKeyframeGoesOnceThereIsRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{takes: 100 * time.Millisecond, boot: 17 * time.Second}
		d, _ := l.run(nil)
		defer d.Close()
		pass(30 * time.Second)
		d.Begin(Episode{Camera: "gate", Start: time.Now(), Keyframes: serves(func(_ context.Context, take func(string, bool) bool) {
			take("first", true)
			take("second", true)
		})})
		pass(29 * time.Second)
		l.wantAsked(t, "first@30")
		pass(4 * time.Second)
		if len(l.log()) != 2 {
			t.Fatalf("asked %v; the start's CPU time was a minute old at 60 s", l.log())
		}
	})
}

// Every start uses CPU time of its own, the failed one's too.
func TestEachSidecarsCPUTimeCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{boot: 10 * time.Second, start: func(n int) error {
			if n == 0 {
				return errClosed
			}
			return nil
		}}
		d, _ := l.run(nil)
		defer d.Close()
		pass(2 * time.Second)
		d.Begin(Episode{Camera: "gate", Start: time.Now(), Keyframes: serves(func(_ context.Context, take func(string, bool) bool) { take("first", true) })})
		pass(57 * time.Second)
		l.wantAsked(t) // 20 s used in the last minute, 18 allowed
		pass(2 * time.Second)
		l.wantAsked(t, "first@60")
	})
}

func TestTakeFindsNothingWithoutAnAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{}
		d, _ := l.run(nil)
		defer d.Close()
		d.Begin(Episode{Camera: "gate", Start: time.Now(), Keyframes: consumer(func(ctx context.Context, c pull.Consumer) {
			if c.Take(ctx, pull.Keyframe{At: time.Now(), Codec: "av1", Data: []byte("person 0.9")}) {
				t.Error("found in a picture that cannot be sent")
			}
			if c.Take(ctx, pull.Keyframe{At: time.Now().Add(time.Second), Codec: pull.H264, Data: []byte("person 0.9")}) {
				t.Error("a new keyframe waited for its answer")
			}
		})})
		pass(100 * time.Millisecond)
		d.Begin(Episode{Camera: "yard", Start: time.Now(), Keyframes: serves(func(_ context.Context, take func(string, bool) bool) {
			if take("hang", true) {
				t.Error("found after the episode's end")
			}
		})})
		pass(time.Second)
		d.End("yard")
		pass(10 * time.Second)
		l.wantAsked(t, "person 0.9@0", "hang@0.1")
	})
}

type consumer func(ctx context.Context, c pull.Consumer)

func (f consumer) Serve(ctx context.Context, _ time.Time, c pull.Consumer) { f(ctx, c) }

func TestDefaults(t *testing.T) {
	var c Config
	c.applyDefaults()
	if c.Threshold != 0.45 || c.Deadline != 2*time.Second || c.StartIn != 30*time.Second || c.euid() != os.Geteuid() {
		t.Errorf("%+v", c)
	}
	c = Config{Threshold: 0.6, Deadline: 3 * time.Second, StartIn: time.Minute}
	c.applyDefaults()
	if c.Threshold != 0.6 || c.Deadline != 3*time.Second || c.StartIn != time.Minute {
		t.Errorf("%+v", c)
	}
}

// Whatever the detector is doing, Begin and End return at once, and Close
// leaves nothing behind (the bubble fails when a goroutine is left).
func TestCloseAtAnyMoment(t *testing.T) {
	for name, c := range map[string]struct {
		start func(int) error
		after time.Duration
	}{
		"in a request": {nil, time.Second},
		"in a start":   {func(int) error { time.Sleep(5 * time.Second); return nil }, time.Second},
		"in a rest":    {func(int) error { return errClosed }, 500 * time.Millisecond},
		"in a pause":   {func(int) error { return errClosed }, time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := &lab{start: c.start}
				d, _ := l.run(nil)
				began := time.Now()
				for _, cam := range []string{"a", "b", "a"} { // a's second episode takes the place of its first
					d.Begin(Episode{Camera: cam, Start: time.Now(), Keyframes: always("hang")})
				}
				pass(c.after)
				d.Begin(Episode{Camera: "c", Start: time.Now(), Keyframes: always("hang")})
				d.End("a")
				d.End("nobody")
				if time.Since(began) != c.after {
					t.Error("Begin or End waited")
				}
				d.Close()
				d.Close()
				d.Begin(Episode{Camera: "d", Start: time.Now(), Keyframes: always("hang")})
				if n := l.alive.Load(); n != 0 {
					t.Errorf("%d sidecars left", n)
				}
			})
		})
	}
}

func TestNewNeedsASinkAndASidecar(t *testing.T) {
	exe, err := os.Executable() // it is there, and never started
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{Binary: exe, Model: "y"}); err == nil {
		t.Error("no sink")
	}
	if _, err := New(Config{Binary: t.TempDir() + "/camhive-detect", Model: "y", Sink: &sinkOf{}}); err == nil {
		t.Error("no sidecar")
	}
}
