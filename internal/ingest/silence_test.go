package ingest_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/ingest"
	"github.com/camhive/hive/internal/pulse"
	"github.com/camhive/hive/internal/video"
)

// askedEngine answers the loop's question as the test says.
type askedEngine struct {
	*fakeEngine
	mu     sync.Mutex
	answer func(ctx context.Context) error
	asked  int
	added  int
}

func (e *askedEngine) Answers(ctx context.Context) error {
	e.mu.Lock()
	e.asked++
	answer := e.answer
	e.mu.Unlock()
	return answer(ctx)
}

func (e *askedEngine) set(answer func(context.Context) error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.answer = answer
}

// AddSource waits for the engine as every call to it does.
func (e *askedEngine) AddSource(ctx context.Context, s video.Source) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	e.mu.Lock()
	answer := e.answer
	e.added++
	e.mu.Unlock()
	if err := answer(ctx); err != nil {
		return err
	}
	return e.fakeEngine.AddSource(ctx, s)
}

func atOnce(context.Context) error { return nil }

// silent takes the question and never answers.
func silent(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }

func after(d time.Duration, err error) func(context.Context) error {
	return func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
			return err
		}
	}
}

// refused is how a port answers that nobody listens on.
var refused = &errno{syscall.ECONNREFUSED}

type errno struct{ syscall.Errno }

func (e *errno) Unwrap() error { return e.Errno }

// watched is a loop on the fake clock, with everything that hears of it.
type watched struct {
	*ingest.Ingest
	eng   *askedEngine
	pulse *pulse.Pulse
	store *memStore
	log   *lines
	mu    sync.Mutex
	hung  []ingest.Hung
}

// lines is a log that counts.
type lines struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lines) count(text string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.b.String(), text)
}

// some are cameras with two streams each.
func some(t *testing.T, n int) []camera.Camera {
	t.Helper()
	out := make([]camera.Camera, 0, n)
	for i := range n {
		out = append(out, cam(t, fmt.Sprint("c", i), true, true))
	}
	return out
}

func watch(t *testing.T, cams int) *watched {
	t.Helper()
	e := &askedEngine{fakeEngine: newFakeEngine(), answer: atOnce}
	return watchEngine(t, cams, e, e)
}

// watchEngine runs a loop over eng, which asked is a part of.
func watchEngine(t *testing.T, cams int, eng video.Engine, asked *askedEngine) *watched {
	t.Helper()
	w := &watched{eng: asked, pulse: pulse.New(), store: &memStore{}, log: &lines{}}
	w.store.set(some(t, cams)...)
	w.Ingest = ingest.New(w.store, eng, ingest.Options{Logger: slog.New(slog.NewTextHandler(w.log, nil)), Step: w.pulse.Part("ingest").Step, OnHung: func(h ingest.Hung) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.hung = append(w.hung, h)
	}})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return w
}

func (w *watched) told() []ingest.Hung {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]ingest.Hung(nil), w.hung...)
}

// #290: an engine that takes the question and never answers is ended and started
// again like one that died, after six questions ten seconds apart, however long its
// other calls keep the loop waiting; one restart does it.
func TestAnEngineThatDoesNotAnswerIsStartedAgain(t *testing.T) {
	for name, answer := range map[string]func(context.Context) error{
		"silent": silent, "refused": after(0, refused), "the connection breaks": after(time.Second, errors.New("EOF")),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := watch(t, 20)
				time.Sleep(time.Hour)
				if w.eng.startCount() != 1 || len(w.told()) != 0 {
					t.Fatalf("one that answers: %d starts, %+v", w.eng.startCount(), w.told())
				}
				w.eng.set(answer)
				time.Sleep(49 * time.Second)
				if w.eng.startCount() != 1 || w.Down() != nil {
					t.Fatalf("too early: %d starts, down %v", w.eng.startCount(), w.Down())
				}
				for n := 0; w.Down() == nil && n < 220; n++ {
					time.Sleep(100 * time.Millisecond)
				}
				if w.eng.startCount() != 1 || w.Down() == nil || !strings.Contains(w.Down().Error(), "does not answer") {
					t.Fatalf("before the restart: %d starts, down %v", w.eng.startCount(), w.Down())
				}
				if s := w.Hangs(); s.Silent.IsZero() || len(s.Restarts) != 1 {
					t.Fatalf("Hangs: %+v", s)
				}
				w.eng.set(atOnce)
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if w.eng.startCount() != 2 || w.Down() != nil || len(w.eng.keys()) != 40 {
					t.Fatalf("after it: %d starts, down %v, %d sources", w.eng.startCount(), w.Down(), len(w.eng.keys()))
				}
				told := w.told()
				if len(told) != 1 || told[0].Silent < 50*time.Second || told[0].Silent > 71*time.Second {
					t.Fatalf("told: %+v", told)
				}
				if s := w.Hangs(); !s.Silent.IsZero() || len(s.Restarts) != 1 || s.Restarts[0] != told[0] {
					t.Fatalf("Hangs: %+v", s)
				}
				time.Sleep(time.Hour)
				if s := w.Hangs(); s.Within(time.Now()) != 0 || len(s.Restarts) != 1 || w.eng.startCount() != 2 {
					t.Fatalf("an hour later: %+v, %d starts", s, w.eng.startCount())
				}
			})
		})
	}
}

// An engine that is slow, or misses some questions but not six in a row, is left alone:
// a restart costs every camera a gap. So is one that the hive could not ask.
func TestAnEngineThatAnswersIsLeftAlone(t *testing.T) {
	n := 0
	for name, answer := range map[string]func(context.Context) error{
		"slow within the limit": after(9*time.Second, nil),
		"five of six missed": func(ctx context.Context) error {
			if n++; n%6 == 0 {
				return nil
			}
			return silent(ctx)
		},
		"never asked": after(0, fmt.Errorf("%w: too many open files", video.ErrNotAsked)),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := watch(t, 0)
				w.eng.set(answer)
				time.Sleep(3 * time.Hour)
				if w.eng.startCount() != 1 || w.Down() != nil || len(w.told()) != 0 || !w.Hangs().Silent.IsZero() {
					t.Fatalf("%d starts, down %v, told %v", w.eng.startCount(), w.Down(), w.told())
				}
			})
		})
	}
}

// While the engine starts nobody asks it: Start has its own limit.
func TestAnEngineThatStartsIsNotAsked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng := &askedEngine{fakeEngine: newFakeEngine(), answer: after(0, refused)}
		eng.hangs = true
		i := ingest.New(&memStore{}, eng, ingest.Options{})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); i.Run(ctx) }()
		time.Sleep(time.Hour)
		cancel()
		<-done
		if eng.asked != 0 || len(i.Hangs().Restarts) != 0 {
			t.Fatalf("asked %d times, %+v", eng.asked, i.Hangs())
		}
	})
}

// Three restarts an hour. The fourth time the engine is left alone and Down says why,
// so the recording state is engine_down; the loop itself moves all the while. It goes on
// when the engine answers again, or when the first restart is an hour old.
func TestTheRestartsOfAnHourAreLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := watch(t, 20)
		w.eng.set(silent)
		began := time.Now()
		for range 55 {
			time.Sleep(time.Minute)
			if s := w.pulse.State(); s.Stalled != "" {
				t.Fatalf("after %v: %+v", time.Since(began), s)
			}
		}
		if w.eng.startCount() != 4 || len(w.told()) != 3 || w.eng.isStopped() {
			t.Fatalf("%d starts, told %+v", w.eng.startCount(), w.told())
		}
		down := w.Down()
		if down == nil || !strings.Contains(down.Error(), " since "+w.Hangs().Silent.Format("15:04:05")+"; it was started again 3 times within an hour") {
			t.Fatalf("down: %v", down)
		}
		s := w.Hangs()
		if s.Silent.IsZero() || len(s.Restarts) != 3 {
			t.Fatalf("Hangs: %+v", s)
		}
		if next := s.Restarts[0].At.Add(time.Hour).Format("15:04:05"); !strings.HasSuffix(down.Error(), "the next time is at "+next) {
			t.Errorf("the next restart is due at %s: %v", next, down)
		}
		if n := w.log.count("it is left alone for now"); n != 1 {
			t.Errorf("logged %d times", n)
		}
		if n := w.log.count("starting it again"); n != 3 {
			t.Errorf("%d of 3 restarts are in the log", n)
		}
		time.Sleep(10 * time.Minute)
		if n := w.eng.startCount(); n != 7 {
			t.Fatalf("%d starts when the first restarts are an hour old", n)
		}
		if s := w.Hangs(); len(s.Restarts) != 3 || time.Since(s.Restarts[0].At) > 11*time.Minute {
			t.Fatalf("Hangs keeps the last three: %+v", s)
		}
		w.eng.set(atOnce)
		time.Sleep(20 * time.Second)
		if w.Down() != nil || !w.Hangs().Silent.IsZero() || w.eng.startCount() != 7 {
			t.Fatalf("it answers again: down %v, %+v, %d starts", w.Down(), w.Hangs(), w.eng.startCount())
		}
		time.Sleep(time.Hour)
		if n := w.eng.startCount(); n != 7 {
			t.Fatalf("%d starts", n)
		}
	})
}

// An engine that ends while it is asked has died; it did not hang.
func TestAnEngineThatEndsDuringTheQuestionsDidNotHang(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := watch(t, 0)
		w.eng.set(silent)
		time.Sleep(65 * time.Second) // the sixth question
		w.eng.crash()
		time.Sleep(3 * time.Second)
		w.eng.set(atOnce)
		time.Sleep(time.Minute)
		if w.eng.startCount() != 2 || len(w.told()) != 0 {
			t.Fatalf("%d starts, told %+v", w.eng.startCount(), w.told())
		}
	})
}

// So has one that ends while the loop is busy with its other calls and does not see it.
func TestAnEngineThatEndsUnseenDidNotHang(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := watch(t, 0)
		w.eng.set(silent)
		time.Sleep(30 * time.Second)
		w.store.set(some(t, 10)...)
		w.Notify() // 20 sources, 5 s each
		time.Sleep(30 * time.Second)
		w.eng.crash()
		time.Sleep(90 * time.Second)
		w.eng.set(atOnce)
		time.Sleep(time.Minute)
		if w.eng.startCount() != 2 || len(w.told()) != 0 || len(w.eng.keys()) != 20 {
			t.Fatalf("%d starts, told %+v, %d sources", w.eng.startCount(), w.told(), len(w.eng.keys()))
		}
	})
}

// The last question to an engine that has ended is over before the next one starts: its
// answer, or that there was none, is not about that one.
func TestTheNextEngineStartsAfterTheLastQuestion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := watch(t, 0)
		w.eng.set(func(context.Context) error { time.Sleep(8 * time.Second); return nil }) // whatever happens
		time.Sleep(11 * time.Second)
		w.eng.crash()
		time.Sleep(6 * time.Second)
		if n := w.eng.startCount(); n != 1 {
			t.Fatalf("%d starts while the question is out", n)
		}
		time.Sleep(4 * time.Second)
		if n := w.eng.startCount(); n != 2 {
			t.Fatalf("%d starts after it", n)
		}
	})
}

// A hive that stops while the engine hangs stops.
func TestRunEndsWhileTheEngineHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng := &askedEngine{fakeEngine: newFakeEngine(), answer: silent}
		ctx, cancel := context.WithCancel(t.Context())
		i := ingest.New(&memStore{cams: []camera.Camera{cam(t, "a", true, true)}}, eng, ingest.Options{})
		done := make(chan struct{})
		go func() { defer close(done); i.Run(ctx) }()
		time.Sleep(65 * time.Second)
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("Run waits for the engine's answer")
		}
		if !eng.isStopped() || len(i.Hangs().Restarts) != 0 {
			t.Fatalf("stopped %v, %+v", eng.isStopped(), i.Hangs())
		}
	})
}
