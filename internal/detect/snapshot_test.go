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

	"github.com/camhive/hive/internal/pull"
)

// cam answers for a Camera's snapshot: the pictures one after the other, the
// last one again and again; an empty one is a failure.
type cam struct {
	pictures []string
	takes    time.Duration
	began    time.Time

	mu    sync.Mutex
	asked []float64 // the seconds since began
}

func (c *cam) snapshot(ctx context.Context) ([]byte, error) {
	c.mu.Lock()
	n := len(c.asked)
	c.asked = append(c.asked, time.Since(c.began).Round(100*time.Millisecond).Seconds())
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(c.takes):
	}
	p := c.pictures[min(n, len(c.pictures)-1)]
	if p == "" {
		return nil, errors.New("no picture")
	}
	return []byte(p), nil
}

func (c *cam) want(t *testing.T, want ...float64) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !slices.Equal(c.asked, want) {
		t.Fatalf("snapshots asked for at %v, want %v", c.asked, want)
	}
}

func snapshots(id int64, c *cam) Episode {
	c.began = time.Now()
	return Episode{ID: id, Camera: "gate", Start: time.Now(), Snapshot: c.snapshot}
}

// ADR-0025, decision 2: the first at once, then every 2.5 s from question to
// question; a person is a Decision with the time the picture arrived.
func TestAnEpisodeIsJudgedFromSnapshots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{takes: 100 * time.Millisecond}
		d, sink, u := watchedLab(l)
		defer d.Close()
		pass(time.Second)
		c := &cam{pictures: []string{"nobody", "person 0.9", "nobody"}, takes: 500 * time.Millisecond}
		began := time.Now()
		d.Begin(snapshots(1, c))
		pass(9 * time.Second)
		d.End("gate")
		pass(time.Minute)
		c.want(t, 0, 2.5, 5, 7.5)
		l.wantAsked(t, "nobody@1.5", "person 0.9@4", "nobody@6.5", "nobody@9")
		if l.full != 4 {
			t.Errorf("%d of 4 snapshots may be larger than a sub stream's picture", l.full)
		}
		got := sink.decisions()
		if len(got) != 1 || got[0].Episode != 1 || got[0].At.Sub(began) != 3*time.Second {
			t.Fatalf("decisions %+v", got)
		}
		u.want(t)
	})
}

// One at a time: a camera, or a sidecar, slower than the pace sets it.
func TestTheNextSnapshotWaitsForTheLast(t *testing.T) {
	for name, c := range map[string]struct {
		camera, stalls time.Duration
	}{
		"a slow camera":  {camera: 4 * time.Second},
		"a busy machine": {camera: 2 * time.Second, stalls: 2 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, _, _ := watchedLab(&lab{stalls: c.stalls})
				defer d.Close()
				pass(time.Second)
				gate := &cam{pictures: []string{"nobody"}, takes: c.camera}
				d.Begin(snapshots(1, gate))
				pass(10 * time.Second)
				gate.want(t, 0, 4, 8)
			})
		})
	}
}

// A snapshot that failed is a keyframe without an answer (#226).
func TestSnapshotsThatFailLeaveAnEpisodeUnwatched(t *testing.T) {
	for name, c := range map[string]struct {
		pictures []string
		lacks    codec
		ends     time.Duration
		want     []string
	}{
		"none ever":                        {[]string{""}, 0, time.Minute, []string{"1@16"}},
		"none until an early end":          {[]string{""}, 0, 4 * time.Second, []string{"1@5"}},
		"one failure among answers":        {[]string{"nobody", "", "nobody"}, 0, time.Minute, nil},
		"the last one failed":              {[]string{"nobody", ""}, 0, 4 * time.Second, []string{"1@5"}},
		"none after the first":             {[]string{"nobody", ""}, 0, time.Minute, []string{"1@16"}},
		"the sidecar refuses them":         {[]string{"refuse"}, 0, time.Minute, []string{"1@16"}},
		"the sidecar does not decode them": {[]string{"nobody"}, codecJPEG, time.Minute, []string{"1@16"}},
		"larger than the protocol allows":  {[]string{string(make([]byte, maxPayload+1))}, 0, time.Minute, []string{"1@16"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, _, u := watchedLab(&lab{lacks: c.lacks})
				defer d.Close()
				pass(time.Second)
				d.Begin(snapshots(1, &cam{pictures: c.pictures}))
				pass(c.ends)
				d.End("gate")
				pass(time.Minute)
				u.want(t, c.want...)
			})
		})
	}
}

// The end of an episode ends the question that is under way, and in a pause
// no camera is asked.
func TestNobodyAsksForSnapshotsInVain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{start: func(n int) error {
			if n == 1 || n == 2 {
				return errors.New("broken")
			}
			return nil
		}}
		d, _, _ := watchedLab(l)
		defer d.Close()
		pass(time.Second)
		slow := &cam{pictures: []string{"nobody"}, takes: time.Hour}
		d.Begin(snapshots(1, slow))
		pass(time.Second)
		d.End("gate")
		synctest.Wait() // and the bubble would not end with the question still open
		d.Begin(Episode{ID: 2, Camera: "yard", Start: time.Now(), Keyframes: serves(func(_ context.Context, take func(string, bool) bool) { take("die later", false) })})
		pass(10 * time.Second)
		if d.Works() {
			t.Fatal("no pause")
		}
		c := &cam{pictures: []string{"nobody"}}
		d.Begin(snapshots(3, c))
		pass(30 * time.Minute)
		c.want(t)
		pass(time.Hour)
		c.mu.Lock()
		defer c.mu.Unlock()
		if len(c.asked) == 0 {
			t.Error("not asked after the pause")
		}
	})
}

// A snapshot that still waits for a sidecar goes with its episode; Close
// would wait for ever otherwise.
func TestASnapshotThatWaitsEndsWithItsEpisode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{start: func(int) error { return errSelfTest }}
		d, _, u := watchedLab(l)
		pass(100 * time.Millisecond) // the first start has failed, the next is in a second
		d.Begin(snapshots(1, &cam{pictures: []string{"nobody"}}))
		pass(400 * time.Millisecond)
		d.End("gate")
		d.Close()
		u.want(t, "1@0.5")
		l.wantAsked(t)
	})
}

func TestDecodesIsWhatTheRunningSidecarSaid(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, _ := (&lab{lacks: codecH265}).run(nil)
		defer d.Close()
		if !d.Decodes(pull.H265) {
			t.Error("a codec counts as missing before a sidecar has said so")
		}
		pass(time.Second)
		got := fmt.Sprint(d.Decodes(pull.H264), d.Decodes(pull.H265), d.Decodes(JPEG), d.Decodes("av1"))
		if got != "true false true false" {
			t.Errorf("h264, h265, jpeg, av1: %s", got)
		}
	})
}
