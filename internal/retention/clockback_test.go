package retention_test

import (
	"context"
	"testing"
	"time"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/retention"
)

// A stored deletion takes what the owner asked for and nothing recorded
// since, also when the clock steps back and new recordings get names in its
// range (#281). Two clocks: the index's own, which such a step does not move,
// and the wall clock of the names, the files' times and the sweeper.

type twoClocks struct {
	*disk
	own time.Time // disk.now is the wall clock
}

func newTwoClocks(t *testing.T) *twoClocks {
	c := &twoClocks{disk: newDisk(t)}
	c.own = c.now
	c.restart()
	return c
}

// restart is a new hive on the same archive and store.
func (c *twoClocks) restart() {
	c.idx = archive.NewIndex(c.st, archive.WithClock(func() time.Time { return c.own }))
}

func (c *twoClocks) pass(by time.Duration) { c.own, c.now = c.own.Add(by), c.now.Add(by) }

// record runs the engine for minutes, a new file every fifth, with an index
// pass each minute and a sweep every five; it returns the files it began.
func (c *twoClocks) record(t *testing.T, s *retention.Sweeper, minutes int) []string {
	t.Helper()
	var files []string
	var begun time.Time
	for m := range minutes {
		if m%5 == 0 {
			begun = c.now
		}
		path := c.write(t, "cam_a", begun)
		if m%5 == 0 {
			files = append(files, path)
		}
		c.reconcile(t)
		if m%5 == 4 {
			c.sweep(t, s)
		}
		c.pass(time.Minute)
	}
	return files
}

func count(paths []string) int {
	n := 0
	for _, p := range paths {
		if there(p) {
			n++
		}
	}
	return n
}

func TestAClockSetBackSparesWhatIsRecordedSince(t *testing.T) {
	for name, tc := range map[string]struct {
		back    time.Duration
		restart bool
		all     bool // everything, not the last half hour
	}{
		"29 minutes":                     {back: 29 * time.Minute},
		"a minute, less than to a sweep": {back: time.Minute},
		"three years":                    {back: 3 * 365 * 24 * time.Hour, all: true},
		"20 minutes, after a power cut":  {back: 20 * time.Minute, restart: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, c := context.Background(), newTwoClocks(t)
			s := c.sweeper(retention.Policy{})
			before := c.record(t, s, 33) // the last file is being written
			c.pass(time.Second)          // no two files have one name
			scope := retention.Scope{Cameras: []string{"cam_a"}, From: c.now.Add(-30 * time.Minute), To: c.now}
			if tc.all {
				scope = retention.Scope{To: c.now}
			}
			if plan, err := s.Delete(ctx, scope, false); err != nil || plan.Cameras[0].Pending != 1 {
				t.Fatalf("Delete = %+v, %v", plan, err)
			}
			c.now = c.now.Add(-tc.back)
			if tc.restart {
				c.own = c.own.Add(time.Hour)
				c.restart()
				s = c.sweeper(retention.Policy{})
				c.sweep(t, s)
			}
			since := c.record(t, s, 120)
			if n := count(since); n != len(since) {
				t.Errorf("%d of the %d files recorded since are left", n, len(since))
			}
			if c.pending(t) != 0 || there(before[len(before)-1]) {
				t.Errorf("%d deletions wait; the file it waited for is there: %v", c.pending(t), there(before[len(before)-1]))
			}
			if err := c.idx.PutThumbnail(ctx, c.root, "cam_a", "main", c.now.Add(-2*time.Minute), 7, []byte("\xff\xd8\xff a picture")); err != nil {
				t.Errorf("a picture of now: %v", err)
			}
		})
	}
}
