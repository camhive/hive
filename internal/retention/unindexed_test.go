package retention_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/export"
	"github.com/camhive/hive/internal/retention"
	"github.com/camhive/hive/internal/store"
)

// A deletion goes by the files, not by what the last index pass read (#281):
// a recording that began since then has no row, and the row of the one being
// written ends where the pass read it.

// live is a hive that records cam_a in both streams: a closed segment of ten
// minutes that the index knows, and one that began since its last pass.
func live(t *testing.T) (d *disk, begun time.Time, closed, fresh []string) {
	t.Helper()
	d = newDisk(t)
	begun = d.now
	for _, stream := range []string{"main", "sub"} {
		closed = append(closed, d.writeTo(t, "cam_a", stream, begun.Add(-10*time.Minute)))
	}
	d.reconcile(t)
	d.now = d.now.Add(archive.WritingWindow)
	d.reconcile(t)
	begun = d.now
	d.now = d.now.Add(30 * time.Second)
	for _, stream := range []string{"main", "sub"} {
		fresh = append(fresh, d.writeTo(t, "cam_a", stream, begun))
	}
	return d, begun, closed, fresh
}

func anyThere(paths []string) bool {
	for _, p := range paths {
		if there(p) {
			return true
		}
	}
	return false
}

func (d *disk) sweep(t *testing.T, s *retention.Sweeper) retention.Report {
	t.Helper()
	rep, err := s.Sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func (d *disk) logged(t *testing.T) int {
	t.Helper()
	log, err := d.st.Segments().Deletions(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	return len(log)
}

func TestOwnerDeletionSeesARecordingTheIndexHasNotRead(t *testing.T) {
	ctx := context.Background()
	midnight := func(at time.Time) time.Time { return at.Truncate(24 * time.Hour) }
	for name, scope := range map[string]func(now time.Time) retention.Scope{
		"the last minutes": func(now time.Time) retention.Scope {
			return retention.Scope{Cameras: []string{"cam_a"}, From: now.Add(-15 * time.Minute), To: now}
		},
		"the day": func(now time.Time) retention.Scope {
			return retention.Scope{Cameras: []string{"cam_a"}, From: midnight(now), To: now}
		},
		"the camera":  func(now time.Time) retention.Scope { return retention.Scope{Cameras: []string{"cam_a"}, To: now} },
		"all cameras": func(now time.Time) retention.Scope { return retention.Scope{To: now} },
	} {
		t.Run(name, func(t *testing.T) {
			d, begun, closed, fresh := live(t)
			s := d.sweeper(retention.Policy{})
			for _, dryRun := range []bool{true, false} {
				plan, err := s.Delete(ctx, scope(d.now), dryRun)
				if err != nil {
					t.Fatal(err)
				}
				want := retention.CameraPlan{Camera: "cam_a", From: begun.Add(-archive.WritingWindow - 10*time.Minute), To: d.now, Segments: 4, Bytes: 28, Pending: 2}
				if len(plan.Cameras) != 1 || plan.Cameras[0] != want {
					t.Fatalf("dry run %v: receipt = %+v; want %+v", dryRun, plan.Cameras, want)
				}
				if anyThere(closed) != dryRun || !anyThere(fresh) {
					t.Fatalf("dry run %v: closed ones there %v, those being written %v", dryRun, anyThere(closed), anyThere(fresh))
				}
			}
			d.now = d.now.Add(5 * time.Minute)
			if d.sweep(t, s); anyThere(fresh) || d.pending(t) != 0 || d.logged(t) != 4 {
				t.Fatalf("those being written there %v, %d deletions wait, %d logged; want them gone, none, 4", anyThere(fresh), d.pending(t), d.logged(t))
			}
		})
	}
}

// The row of the file being written ends at the last pass; the range begins
// after that.
func TestOwnerDeletionReachesIntoTheFileBeingWritten(t *testing.T) {
	ctx, d := context.Background(), newDisk(t)
	begun := d.now
	path := d.write(t, "cam_a", begun)
	d.reconcile(t)
	d.now = begun.Add(50 * time.Second)
	d.write(t, "cam_a", begun)
	s := d.sweeper(retention.Policy{})
	plan, err := s.Delete(ctx, retention.Scope{From: begun.Add(30 * time.Second), To: begun.Add(40 * time.Second)}, false)
	if err != nil || len(plan.Cameras) != 1 || plan.Cameras[0].Pending != 1 {
		t.Fatalf("receipt = %+v, %v; want the file being written pending", plan, err)
	}
	d.now = d.now.Add(5 * time.Minute)
	if d.sweep(t, s); there(path) || d.pending(t) != 0 {
		t.Fatalf("the file is there %v, %d deletions wait", there(path), d.pending(t))
	}
}

// Right after a start every last file may still be written, but one that
// went quiet days ago does not reach into the last ten minutes.
func TestAnIdleFileOfAnotherDayIsNotListed(t *testing.T) {
	ctx, d := context.Background(), newDisk(t)
	now := d.now
	d.now = now.Add(-5 * 24 * time.Hour)
	idle := d.write(t, "cam_off", d.now)
	d.now = now
	d.reconcile(t)
	plan, err := d.sweeper(retention.Policy{}).Delete(ctx, retention.Scope{From: now.Add(-10 * time.Minute), To: now}, false)
	if err != nil || len(plan.Cameras) != 0 || !there(idle) {
		t.Fatalf("receipt = %+v, %v; want nothing", plan, err)
	}
}

// The engine names a file by its first picture and creates it a second
// later: it comes up while, or just after, the deletion ran. Once the hive
// has seen it, it is stored with the deletion, and a restart changes nothing.
// One that comes up later is no such file, whatever its name says; nor is
// that known of one that nobody saw before a restart.
func TestAFileThatComesUpAfterTheDeletionGoesToo(t *testing.T) {
	for name, tc := range map[string]struct {
		after time.Duration                                          // the request, the file comes up
		seen  func(d *disk, s *retention.Sweeper) *retention.Sweeper // what the hive does then
		gone  bool
	}{
		"seen by a sweep": {time.Second, func(d *disk, s *retention.Sweeper) *retention.Sweeper { d.sweep(t, s); return s }, true},
		"seen by a sweep, then a restart": {time.Second, func(d *disk, s *retention.Sweeper) *retention.Sweeper {
			d.sweep(t, s)
			d.idx = archive.NewIndex(d.st, archive.WithClock(func() time.Time { return d.now }))
			return d.sweeper(retention.Policy{})
		}, true},
		"seen by an index pass": {archive.WritingWindow, func(d *disk, s *retention.Sweeper) *retention.Sweeper { d.reconcile(t); return s }, true},
		"after a sweep that saw nothing": {time.Second, func(d *disk, s *retention.Sweeper) *retention.Sweeper {
			late := filepath.Join(d.root, "cam_a", "main", d.now.Add(-2*time.Second).Format("2006-01-02_15-04-05")+"-000000_Z.mp4")
			if err := os.Rename(late, late+".not yet"); err != nil {
				t.Fatal(err)
			}
			d.sweep(t, s)
			d.now = d.now.Add(20 * time.Second)
			if err := os.Rename(late+".not yet", late); err != nil {
				t.Fatal(err)
			}
			d.reconcile(t)
			return s
		}, true},
		"seen by an index pass, then written on": {time.Second, func(d *disk, s *retention.Sweeper) *retention.Sweeper {
			d.reconcile(t)
			d.now = d.now.Add(4 * time.Minute)
			d.write(t, "cam_a", d.now.Add(-4*time.Minute-2*time.Second))
			d.reconcile(t)
			return s
		}, true},
		"too late to be of the range":     {archive.WritingWindow + time.Second, func(d *disk, s *retention.Sweeper) *retention.Sweeper { d.reconcile(t); return s }, false},
		"a restart before anybody saw it": {time.Second, func(d *disk, _ *retention.Sweeper) *retention.Sweeper { return d.sweeper(retention.Policy{}) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, d := context.Background(), newDisk(t)
			d.write(t, "cam_a", d.now.Add(-time.Hour))
			d.reconcile(t)
			asked, s := d.now, d.sweeper(retention.Policy{})
			if _, err := s.Delete(ctx, retention.Scope{From: asked.Add(-10 * time.Minute), To: asked}, false); err != nil {
				t.Fatal(err)
			}
			d.now = d.now.Add(tc.after)
			late := d.write(t, "cam_a", asked.Add(-time.Second))
			s = tc.seen(d, s)
			next := d.write(t, "cam_a", d.now) // recorded after the range: stays
			for range 2 {
				d.now = d.now.Add(5 * time.Minute)
				d.sweep(t, s)
			}
			if there(late) == tc.gone || !there(next) || d.pending(t) != 0 {
				t.Fatalf("the late file is there %v, the next one %v, %d deletions wait", there(late), there(next), d.pending(t))
			}
		})
	}
}

// What is recorded since the request stays, though the range reaches further or
// the file was there already: the engine writes on into one that ended before
// the range.
func TestWhatIsRecordedSinceTheRequestStays(t *testing.T) {
	ctx, d := context.Background(), newDisk(t)
	resumed := d.now
	d.write(t, "cam_a", resumed)
	d.reconcile(t)
	d.now = d.now.Add(10 * time.Minute)
	s := d.sweeper(retention.Policy{})
	if plan, err := s.Delete(ctx, retention.Scope{From: d.now.Add(-5 * time.Minute), To: d.now.Add(time.Hour)}, false); err != nil || len(plan.Cameras) != 0 {
		t.Fatalf("Delete = %+v, %v; want nothing", plan, err)
	}
	d.now = d.now.Add(time.Second)
	stay := []string{d.write(t, "cam_a", resumed), d.write(t, "cam_a", d.now)}
	for range 3 {
		d.sweep(t, s)
		d.now = d.now.Add(5 * time.Minute)
	}
	if count(stay) != 2 || d.pending(t) != 0 {
		t.Fatalf("%d of 2 there, %d wait", count(stay), d.pending(t))
	}
}

// What is asked for a time long past is done at once.
func TestADeletionOfAnEarlierDayDoesNotWait(t *testing.T) {
	d, begun, closed, fresh := live(t)
	sc := retention.Scope{To: begun.Add(-archive.WritingWindow - time.Second)}
	if _, err := d.sweeper(retention.Policy{}).Delete(context.Background(), sc, false); err != nil {
		t.Fatal(err)
	}
	if anyThere(closed) || !anyThere(fresh) || d.pending(t) != 0 {
		t.Fatalf("closed ones there %v, new ones %v, %d wait", anyThere(closed), anyThere(fresh), d.pending(t))
	}
}

// moving is an exports store that changes the archive between the deletion's
// look at it and its removals.
type moving struct{ move func() }

func (moving) Prune(context.Context, time.Time) (export.Pruned, error) { return export.Pruned{}, nil }
func (m moving) Remove(_ context.Context, _ export.Footage, dryRun bool) (export.Pruned, error) {
	if !dryRun {
		m.move()
	}
	return export.Pruned{}, nil
}

func TestADeletionFollowsAFileWithoutARowFiledOrSealedMeanwhile(t *testing.T) {
	for name, place := range map[string]func(path, day string) string{
		"filed":            func(path, day string) string { return filepath.Join(day, filepath.Base(path)) },
		"sealed":           func(path, _ string) string { return path + archive.SealedExt },
		"filed and sealed": func(path, day string) string { return filepath.Join(day, filepath.Base(path)) + archive.SealedExt },
	} {
		t.Run(name, func(t *testing.T) {
			d := newDisk(t)
			path := d.write(t, "cam_a", d.now.Add(-10*time.Minute))
			now := d.now
			d.idx = archive.NewIndex(d.st, archive.WithClock(func() time.Time { return now }))
			for range 2 { // it was seen closed, and has no row
				if held, err := d.idx.Holding(context.Background(), d.root, "cam_a", time.Time{}, d.now); err != nil || len(held) != 1 {
					t.Fatalf("Holding = %+v, %v", held, err)
				}
				now = now.Add(archive.WritingWindow)
			}
			to := place(path, filepath.Join(filepath.Dir(path), "2026-12-26"))
			s := retention.New(d.idx, d.st.Segments(), retention.Policy{}, retention.Options{ArchiveDir: d.root, Now: func() time.Time { return now },
				Exports: moving{func() {
					if err := errors.Join(os.MkdirAll(filepath.Dir(to), 0o750), os.Rename(path, to)); err != nil {
						t.Fatal(err)
					}
				}}})
			plan, err := s.Delete(context.Background(), retention.Scope{To: now, Exports: true}, false)
			if err != nil || len(plan.Cameras) != 1 || plan.Cameras[0].Pending != 0 || there(path) || there(to) {
				t.Fatalf("receipt = %+v, %v; there %v, moved %v", plan, err, there(path), there(to))
			}
		})
	}
}

// A pass that is reading the archive holds the deletion back neither from
// answering nor from seeing what the pass has not reached; the rows the pass
// then writes of files that are gone are not deleted, and logged, again.
func TestADeletionDuringAnIndexPass(t *testing.T) {
	ctx, d := context.Background(), newDisk(t)
	first, second := d.write(t, "cam_a", d.now.Add(-20*time.Minute)), d.write(t, "cam_a", d.now.Add(-10*time.Minute))
	reading, goOn := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	now := d.now
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	d.idx = archive.NewIndex(d.st, archive.WithClock(clock), archive.WithOpener(func(seg archive.Segment) (archive.SegmentFile, error) {
		once.Do(func() { close(reading); <-goOn })
		return archive.OpenPlain(seg)
	}))
	s := retention.New(d.idx, d.st.Segments(), retention.Policy{}, retention.Options{ArchiveDir: d.root, Now: clock})
	passed := make(chan error)
	go func() { _, err := d.idx.Reconcile(ctx, d.root); passed <- err }()
	<-reading
	mu.Lock()
	now = now.Add(archive.WritingWindow) // the pass saw them; now they are closed
	mu.Unlock()
	plan, err := s.Delete(ctx, retention.Scope{To: clock()}, false)
	if err != nil || len(plan.Cameras) != 1 || plan.Cameras[0].Segments != 2 || plan.Cameras[0].Pending != 0 || there(first) || there(second) {
		t.Fatalf("receipt = %+v, %v; there %v %v", plan, err, there(first), there(second))
	}
	close(goOn)
	if err := <-passed; err != nil {
		t.Fatal(err)
	}
	d.sweep(t, s)
	if d.logged(t) != 2 {
		t.Fatalf("%d deletions logged for two files", d.logged(t))
	}
}

// stored is a deletion of cam_a as Delete stores it before the first file goes.
func (d *disk) stored(t *testing.T, files []string) {
	t.Helper()
	p := store.PendingDeletion{Camera: "cam_a", To: d.now, CreatedAt: d.now}
	for _, f := range files {
		rel, err := filepath.Rel(filepath.Join(d.root, "cam_a"), f)
		if err != nil {
			t.Fatal(err)
		}
		p.Files = append(p.Files, filepath.ToSlash(rel))
	}
	if _, err := d.st.Segments().AddPending(context.Background(), []store.PendingDeletion{p}); err != nil {
		t.Fatal(err)
	}
}

// telling is a sweeper that keeps what it tells of deletions that waited.
func (d *disk) telling(fs retention.FS) (*retention.Sweeper, *[]retention.OwnerDeletion) {
	var told []retention.OwnerDeletion
	return retention.New(d.idx, d.st.Segments(), retention.Policy{}, retention.Options{ArchiveDir: d.root, FS: fs, Now: func() time.Time { return d.now },
		OnOwnerDeletion: func(o retention.OwnerDeletion) { told = append(told, o) }}), &told
}

func toldAre(t *testing.T, got *[]retention.OwnerDeletion, want ...retention.OwnerDeletion) {
	t.Helper()
	if !slices.Equal(*got, want) {
		t.Fatalf("told %+v; want %+v", *got, want)
	}
}

// A deletion cut off by a crash was stored before the first file went: the
// next start finishes it, and says what it removed and when it is over, also
// when what was left went another way.
func TestADeletionCutOffIsFinishedAfterTheNextStart(t *testing.T) {
	d, _, closed, fresh := live(t)
	d.stored(t, append(closed, fresh...))
	s, told := d.telling(nil)
	asked := d.now
	if rep := d.sweep(t, s); rep.ByOwner != 2 || anyThere(closed) || !anyThere(fresh) {
		t.Fatalf("sweep = %+v; want the two closed ones gone", rep)
	}
	d.now = d.now.Add(5 * time.Minute)
	if rep := d.sweep(t, s); rep.ByOwner != 2 || anyThere(fresh) || d.pending(t) != 0 {
		t.Fatalf("sweep = %+v; want the rest gone", rep)
	}
	first, last := retention.OwnerDeletion{Camera: "cam_a", To: asked, Segments: 2, Bytes: 14, Pending: 2}, retention.OwnerDeletion{Camera: "cam_a", To: asked, Segments: 2, Bytes: 14}
	toldAre(t, told, first, last)
	d.stored(t, nil)
	d.sweep(t, s) // nothing was left, and there is nothing to tell
	toldAre(t, told, first, last)
	d.stored(t, fresh)
	d.sweep(t, s)
	toldAre(t, told, first, last, retention.OwnerDeletion{Camera: "cam_a", To: d.now})
	if d.pending(t) != 0 {
		t.Fatal("a deletion with nothing left waits")
	}
}

// A hive up to v0.1.13 stored its deletion without the files. The hive that
// replaces it finds them, once; when the clock is behind the request then,
// what has a name in the range may be new, and stays.
func TestADeletionAnEarlierVersionStoredIsFinished(t *testing.T) {
	for name, back := range map[string]time.Duration{"a right clock": 0, "a clock set back": time.Hour} {
		t.Run(name, func(t *testing.T) {
			d := newDisk(t)
			db, err := sql.Open("sqlite", d.db)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			if _, err := db.ExecContext(context.Background(), `INSERT INTO pending_deletion (camera, from_utc, to_utc, created_at) VALUES ('cam_a', '', ?1, ?1)`, d.now.Format("2006-01-02T15:04:05.000000Z")); err != nil {
				t.Fatal(err)
			}
			waited := d.write(t, "cam_a", d.now.Add(-2*time.Hour))
			d.now = d.now.Add(-back + time.Second)
			s := d.sweeper(retention.Policy{})
			d.sweep(t, s)
			since := d.write(t, "cam_a", d.now.Add(-2*time.Second))
			d.now = d.now.Add(5 * time.Minute)
			d.sweep(t, s)
			if there(waited) != (back > 0) || !there(since) || d.pending(t) != 0 {
				t.Fatalf("the file it waited for is there %v, the new one %v, %d wait", there(waited), there(since), d.pending(t))
			}
		})
	}
}

// No deletion waits for ever, whatever the clock says and over restarts: for
// a file that is always written, or that cannot be removed, it gives up and
// says so. The time the archive is away does not count.
func TestADeletionGivesUpOnWhatIsLeft(t *testing.T) {
	ctx, c := context.Background(), newTwoClocks(t)
	stuck, free := c.write(t, "cam_a", c.now.Add(-time.Hour)), c.write(t, "cam_a", c.now.Add(-30*time.Minute))
	begun := c.now.Add(-time.Minute)
	written := c.write(t, "cam_a", begun)
	asked := c.now
	s, told := c.telling(failingCopy{stuck})
	if _, err := s.Delete(ctx, retention.Scope{To: asked}, false); err != nil {
		t.Fatal(err)
	}
	sweeps := func(n int) {
		t.Helper()
		for range n {
			c.pass(5 * time.Minute)
			c.write(t, "cam_a", begun)
			_, _ = s.Sweep(ctx) // the stuck file is an error each time
		}
	}
	c.now = c.now.Add(-24 * time.Hour)
	sweeps(6)
	if there(free) || c.pending(t) != 1 {
		t.Fatalf("a closed file is kept by the stuck one: %v; %d wait", there(free), c.pending(t))
	}
	if err := os.Rename(c.root, c.root+".away"); err != nil {
		t.Fatal(err)
	}
	c.pass(10 * time.Hour)
	c.sweep(t, s)
	if err := os.Rename(c.root+".away", c.root); err != nil {
		t.Fatal(err)
	}
	sweeps(3) // taken up again: five minutes, and ten more
	toldAre(t, told, retention.OwnerDeletion{Camera: "cam_a", To: asked, Segments: 1, Bytes: 7, Pending: 2})
	c.restart()
	s, told = c.telling(failingCopy{stuck})
	sweeps(4)
	if c.pending(t) != 1 || len(*told) != 0 {
		t.Fatalf("%d wait, told %+v; it has not waited for longer than the longest recording", c.pending(t), *told)
	}
	sweeps(1)
	if c.pending(t) != 0 || !there(stuck) || !there(written) {
		t.Fatalf("%d wait; stuck there %v, written there %v", c.pending(t), there(stuck), there(written))
	}
	toldAre(t, told, retention.OwnerDeletion{Camera: "cam_a", To: asked, Pending: 2, GaveUp: true})
}

// A hive that is restarted more often than it sweeps gives up too: what it ran
// since its last sweep is lost, so each start counts for a sweep, and does
// before the first file is tried, as that can be what hangs it (#281).
func TestADeletionGivesUpInARestartLoop(t *testing.T) {
	ctx, c := context.Background(), newTwoClocks(t)
	stuck := c.write(t, "cam_a", c.now.Add(-time.Hour))
	asked := c.now
	s, _ := c.telling(failingCopy{stuck})
	if _, err := s.Delete(ctx, retention.Scope{To: asked}, false); err != nil {
		t.Fatal(err)
	}
	var counted time.Duration // when the last start tried the file
	start := func() *[]retention.OwnerDeletion {
		c.pass(2 * time.Minute)
		c.restart()
		c.reconcile(t)
		c.pass(archive.WritingWindow) // to see that the file is closed
		c.reconcile(t)
		s, told := c.telling(slow{failingCopy{stuck}, func() {
			p, err := c.st.Segments().Pending(ctx)
			if err != nil || len(p) != 1 {
				t.Fatalf("Pending = %v, %v", p, err)
			}
			counted = p[0].Waited
		}})
		_, _ = s.Sweep(ctx) // the stuck file is an error each time
		return told
	}
	for range 13 {
		before := counted
		if told := start(); c.pending(t) != 1 || len(*told) != 0 || counted != before+5*time.Minute {
			t.Fatalf("%d wait, told %+v; %v counted when the file was tried, %v the start before", c.pending(t), *told, counted, before)
		}
	}
	told := start()
	if c.pending(t) != 0 || !there(stuck) {
		t.Fatalf("%d wait, there %v; want it given up", c.pending(t), there(stuck))
	}
	toldAre(t, told, retention.OwnerDeletion{Camera: "cam_a", To: asked, Pending: 1, GaveUp: true})
}

// When the time is up just as nothing is left, nothing was given up.
func TestADeletionThatEndsAsItsTimeIsUpDoesNotGiveUp(t *testing.T) {
	ctx, c := context.Background(), newTwoClocks(t)
	stuck := c.write(t, "cam_a", c.now.Add(-time.Hour))
	asked := c.now
	s, told := c.telling(failingCopy{stuck})
	if _, err := s.Delete(ctx, retention.Scope{To: asked}, false); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(stuck); err != nil { // its owner did it by hand
		t.Fatal(err)
	}
	c.pass(2 * time.Hour)
	c.sweep(t, s)
	toldAre(t, told, retention.OwnerDeletion{Camera: "cam_a", To: asked})
}

// slow is a file system that takes its time over every file.
type slow struct {
	failingCopy
	pass func()
}

func (f slow) Remove(path string) error { f.pass(); return f.failingCopy.Remove(path) }

// A request that itself takes longer than a deletion may wait gives up on
// nothing: a sweep looks first, and tells.
func TestALongRequestDoesNotGiveUp(t *testing.T) {
	c := newTwoClocks(t)
	c.write(t, "cam_a", c.now.Add(-time.Hour))
	c.reconcile(t)
	c.pass(archive.WritingWindow)
	written := c.write(t, "cam_a", c.now)
	c.pass(time.Second)
	s, told := c.telling(slow{pass: func() { c.pass(2 * time.Hour) }})
	if plan, err := s.Delete(context.Background(), retention.Scope{To: c.now}, false); err != nil || plan.Cameras[0].Pending != 1 {
		t.Fatalf("Delete = %+v, %v", plan, err)
	}
	if c.pending(t) != 1 {
		t.Fatal("the file being written is forgotten")
	}
	c.sweep(t, s)
	if there(written) || c.pending(t) != 0 || len(*told) != 1 || (*told)[0].Segments != 1 {
		t.Fatalf("there %v, %d wait, told %+v", there(written), c.pending(t), *told)
	}
}

// A directory that cannot be listed any more keeps neither the files that are
// known from going nor the deletion open.
func TestADeletionWhoseLateFilesCannotBeListed(t *testing.T) {
	if os.Geteuid() <= 0 {
		t.Skip("root reads every directory; Windows has no such mode")
	}
	for name, listed := range map[string]bool{"never again": false, "again later": true} {
		t.Run(name, func(t *testing.T) { cannotList(t, listed) })
	}
}

func cannotList(t *testing.T, listed bool) {
	d, _, _, fresh := live(t)
	asked := d.now
	s, _ := d.telling(nil)
	if _, err := s.Delete(context.Background(), retention.Scope{To: d.now}, false); err != nil {
		t.Fatal(err)
	}
	late := d.write(t, "cam_a", asked.Add(-time.Second))
	d.reconcile(t)
	dir := filepath.Join(d.root, "cam_a")
	if err := os.Chmod(dir, 0o300); err != nil { // its streams are reached by name only
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o750) }) //nolint:gosec // a directory of the test's
	sweep := func() error {
		d.now = d.now.Add(5 * time.Minute)
		_, err := s.Sweep(context.Background())
		return err
	}
	if err := sweep(); err == nil || anyThere(fresh) || !there(late) {
		t.Fatalf("Sweep = %v, the files there %v, the late one %v; want the error, and the known ones gone", err, anyThere(fresh), there(late))
	}
	if listed {
		if err := os.Chmod(dir, 0o750); err != nil { //nolint:gosec // a directory of the test's
			t.Fatal(err)
		}
		if err := sweep(); err != nil || there(late) || d.pending(t) != 0 {
			t.Fatalf("Sweep = %v, the late one there %v, %d wait; want it gone", err, there(late), d.pending(t))
		}
		return
	}
	for range 15 {
		_ = sweep()
	}
	if d.pending(t) != 0 {
		t.Fatal("the deletion still waits")
	}
}

// Run looks again soon after a deletion, not only at its next sweep.
func TestRunLooksAgainSoonAfterADeletion(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := newDisk(t)
	d.write(t, "cam_a", d.now.Add(-time.Minute))
	var late string
	swept := make(chan struct{}, 100)
	s := retention.New(d.idx, d.st.Segments(), retention.Policy{}, retention.Options{ArchiveDir: d.root, Now: func() time.Time { return d.now }, LookAgain: time.Millisecond,
		OnSpaceOff: func() { swept <- struct{}{} },                                          // by every sweep
		Exports:    moving{func() { late = d.write(t, "cam_a", d.now.Add(-time.Second)) }}}) // after the deletion's own look
	go s.Run(ctx, time.Hour)
	<-swept
	if _, err := s.Delete(ctx, retention.Scope{To: d.now, Exports: true}, false); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		pending, err := d.st.Segments().Pending(ctx)
		if err != nil || len(pending) != 1 {
			t.Fatalf("pending = %+v, %v", pending, err)
		}
		files, err := d.st.Segments().PendingFiles(ctx, pending[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(files, "main/"+filepath.Base(late)) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("stored with the deletion: %v; want %s too", files, late)
		}
	}
}

// What cannot be read is not nothing: the owner gets an error.
func TestADeletionOfAnUnreadableArchiveIsAnError(t *testing.T) {
	if os.Geteuid() <= 0 {
		t.Skip("root reads every directory; Windows has no such mode")
	}
	for _, dir := range []string{"", "cam_a", filepath.Join("cam_a", "main")} {
		d := newDisk(t)
		path := d.write(t, "cam_a", d.now.Add(-time.Minute)) // no pass yet: the index has no row to miss
		dir = filepath.Join(d.root, dir)
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		plan, err := d.sweeper(retention.Policy{}).Delete(context.Background(), retention.Scope{To: d.now}, false)
		if cerr := os.Chmod(dir, 0o750); cerr != nil { //nolint:gosec // a directory of the test's
			t.Fatal(cerr)
		}
		if err == nil || d.pending(t) != 0 || !there(path) {
			t.Errorf("%s unreadable: %+v, %v, %d wait", dir, plan, err, d.pending(t))
		}
	}
}

// The archive's disk is not there: the owner is not told that its footage is
// gone, and what waits goes on waiting.
func TestADeletionWithoutTheArchiveIsRefusedAndAWaitingOneStays(t *testing.T) {
	ctx := context.Background()
	d, _, _, fresh := live(t)
	s := d.sweeper(retention.Policy{})
	if _, err := s.Delete(ctx, retention.Scope{To: d.now}, false); err != nil {
		t.Fatal(err)
	}
	d.write(t, "cam_b", d.now)
	d.reconcile(t)
	away := d.root + ".away"
	for _, put := range []func() error{func() error { return nil }, func() error { return os.Mkdir(d.root, 0o750) }} { // no mount point, then an empty one
		if there(d.root) {
			if err := os.Rename(d.root, away); err != nil {
				t.Fatal(err)
			}
		}
		if err := put(); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Delete(ctx, retention.Scope{To: d.now}, false); !errors.Is(err, archive.ErrRootMissing) {
			t.Fatalf("Delete = %v; want ErrRootMissing", err)
		}
		d.now = d.now.Add(5 * time.Minute)
		if d.sweep(t, s); d.pending(t) != 1 {
			t.Fatalf("%d deletions wait; want the first one", d.pending(t))
		}
	}
	if err := errors.Join(os.Remove(d.root), os.Rename(away, d.root)); err != nil {
		t.Fatal(err)
	}
	if d.sweep(t, s); anyThere(fresh) || d.pending(t) != 0 {
		t.Fatalf("back: those pending there %v, %d wait", anyThere(fresh), d.pending(t))
	}
}

// No footage at all yet, and no archive: nothing to delete, no error.
func TestADeletionBeforeTheFirstRecording(t *testing.T) {
	d := newDisk(t)
	d.root = filepath.Join(d.root, "none")
	plan, err := d.sweeper(retention.Policy{}).Delete(context.Background(), retention.Scope{To: d.now}, false)
	if err != nil || len(plan.Cameras) != 0 {
		t.Fatalf("Delete = %+v, %v", plan, err)
	}
}

// A deletion that waits only for what may come up late is over once the clock
// is set back: what comes up then can be new. What it spares while it waits
// for a file is TestAClockSetBackSparesWhatIsRecordedSince.
func TestAClockSetBackEndsAWaitForNothing(t *testing.T) {
	ctx, d := context.Background(), newDisk(t)
	d.write(t, "cam_a", d.now.Add(-time.Hour))
	d.reconcile(t)
	d.now = d.now.Add(archive.WritingWindow)
	s := d.sweeper(retention.Policy{})
	if _, err := s.Delete(ctx, retention.Scope{To: d.now}, false); err != nil || d.pending(t) != 1 {
		t.Fatalf("Delete: %v; %d wait, want one", err, d.pending(t))
	}
	d.now = d.now.Add(-30 * time.Minute)
	if d.sweep(t, s); d.pending(t) != 0 {
		t.Fatal("the deletion still waits")
	}
}

// A file that cannot be removed keeps neither the others nor the receipt from
// the owner: it counts as pending, and the sweeps go on with it (#281).
func TestARequestGoesOnWithWhatItCannotRemove(t *testing.T) {
	d, begun, closed, _ := live(t)
	other := d.write(t, "cam_b", begun.Add(-10*time.Minute)) // a second camera, after the one that fails
	d.reconcile(t)
	d.now = d.now.Add(archive.WritingWindow)
	d.reconcile(t)
	s, _ := d.telling(failingCopy{closed[0]})
	plan, err := s.Delete(context.Background(), retention.Scope{To: begun}, false)
	if err != nil || len(plan.Cameras) != 2 || plan.Cameras[0].Segments != 2 || plan.Cameras[0].Pending != 1 || plan.Cameras[1].Segments != 1 || plan.Cameras[1].Pending != 0 {
		t.Fatalf("Delete = %+v, %v; want the receipt, with one file pending", plan, err)
	}
	if !there(closed[0]) || there(closed[1]) || there(other) || d.pending(t) != 1 {
		t.Fatalf("there: %v, %v and %v, %d wait; want the first alone", there(closed[0]), there(closed[1]), there(other), d.pending(t))
	}
	s, told := d.telling(nil) // it can be removed now
	if d.sweep(t, s); there(closed[0]) || d.pending(t) != 0 {
		t.Fatalf("there %v, %d wait; want it gone", there(closed[0]), d.pending(t))
	}
	toldAre(t, told, retention.OwnerDeletion{Camera: "cam_a", To: begun, Segments: 1, Bytes: 7})
}

// The owner's connection breaks in the middle: the deletion is carried out,
// and its receipt, which the action log keeps, is of all of it.
func TestARequestCutOffIsCarriedOut(t *testing.T) {
	d, begun, closed, _ := live(t)
	ctx, cancel := context.WithCancel(context.Background())
	s := retention.New(d.idx, d.st.Segments(), retention.Policy{}, retention.Options{ArchiveDir: d.root, FS: slow{pass: cancel}, Now: func() time.Time { return d.now }})
	plan, err := s.Delete(ctx, retention.Scope{To: begun}, false)
	if err != nil || len(plan.Cameras) != 1 || plan.Cameras[0].Segments != 2 || plan.Cameras[0].Pending != 0 || anyThere(closed) || ctx.Err() == nil {
		t.Fatalf("Delete = %+v, %v; there %v", plan, err, anyThere(closed))
	}
}

// goneExports removes one export and then fails, or has the rest fail.
type goneExports struct {
	probe
	then func() error
}

func (g goneExports) Remove(context.Context, export.Footage, bool) (export.Pruned, error) {
	return export.Pruned{Jobs: 1, Bytes: 5}, g.then()
}

// An error means that no footage went, and says which exports did.
func TestARequestThatFailsSaysWhichExportsAreGone(t *testing.T) {
	for name, then := range map[string]func(*disk) error{
		"the next export": func(*disk) error { return errors.New("disk") },
		"the store":       func(d *disk) error { return d.st.Close() },
	} {
		d, begun, closed, _ := live(t)
		s := retention.New(d.idx, d.st.Segments(), retention.Policy{}, retention.Options{ArchiveDir: d.root, Now: func() time.Time { return d.now },
			Exports: goneExports{then: func() error { return then(d) }}})
		plan, err := s.Delete(context.Background(), retention.Scope{To: begun, Exports: true}, false)
		if err == nil || plan.Exports.Jobs != 1 || len(plan.Cameras) != 0 || !there(closed[0]) || !there(closed[1]) {
			t.Errorf("%s fails: %+v, %v; the footage there %v %v", name, plan, err, there(closed[0]), there(closed[1]))
		}
	}
}

// Pictures (ADR-0025 decision 4): one beside a recording without a row goes
// with it, and none is stored for a time the owner deleted, also when the
// recording before it, which stays, is not known to end before that time.
func TestNoPictureOfADeletedTimeStays(t *testing.T) {
	ctx, d := context.Background(), newDisk(t)
	jpeg := []byte("\xff\xd8\xff a picture")
	kept := d.now
	before := d.write(t, "cam_a", kept)
	d.reconcile(t)
	d.now = d.now.Add(50 * time.Second)
	d.write(t, "cam_a", kept) // written on since the pass: its end is not known
	begun := d.now.Add(time.Second)
	d.now = begun.Add(3 * time.Second)
	deleted := d.write(t, "cam_a", begun)
	put := func(event int64) error {
		return d.idx.PutThumbnail(ctx, d.root, "cam_a", "main", begun.Add(2*time.Second), event, jpeg)
	}
	if err := put(1); err != nil {
		t.Fatal(err)
	}
	pictures := func() []string {
		p, err := filepath.Glob(filepath.Join(d.root, "cam_a", "main", "2026-12-26", "*.jpg"))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	s := d.sweeper(retention.Policy{})
	scope := retention.Scope{From: begun, To: d.now}
	if _, err := s.Delete(ctx, scope, false); err != nil {
		t.Fatal(err)
	}
	if err := put(2); !errors.Is(err, archive.ErrNoFootage) {
		t.Fatalf("a picture while its recording waits = %v; want ErrNoFootage", err)
	}
	if err := os.Remove(deleted); err != nil { // as the deletion will
		t.Fatal(err)
	}
	if err := put(3); !errors.Is(err, archive.ErrNoFootage) {
		t.Fatalf("a picture whose recording went = %v; want ErrNoFootage", err)
	}
	if err := d.idx.PutThumbnail(ctx, d.root, "cam_a", "main", kept.Add(time.Second), 4, jpeg); err != nil {
		t.Fatalf("a picture of before the range: %v", err)
	}
	d.write(t, "cam_b", begun)
	if err := d.idx.PutThumbnail(ctx, d.root, "cam_b", "main", begun.Add(time.Second), 5, jpeg); err != nil {
		t.Fatalf("a picture of a camera that came up since: %v", err)
	}
	d.write(t, "cam_a", begun)
	d.now = d.now.Add(5 * time.Minute)
	read := store.SegmentRow{Camera: "cam_a", Stream: "main", Start: kept, Duration: 50 * time.Second, Bytes: 14, Path: before, Analysis: archive.AnalysisVersion}
	if err := d.st.Segments().Upsert(ctx, read); err != nil { // the next pass, of a real recording
		t.Fatal(err)
	}
	d.sweep(t, s)
	if got := pictures(); there(deleted) || len(got) != 1 || !strings.HasSuffix(got[0], ".4.jpg") {
		t.Fatalf("the recording is there %v, pictures %v; want only that of the kept one", there(deleted), got)
	}
}

// A file that cannot be removed keeps its own deletion waiting, not the
// deletions after it.
func TestADeletionThatFailsStopsNoOther(t *testing.T) {
	ctx, d := context.Background(), newDisk(t)
	stuck, other := d.write(t, "cam_a", d.now.Add(-time.Minute)), d.write(t, "cam_b", d.now.Add(-time.Minute))
	if _, err := d.sweeper(retention.Policy{}).Delete(ctx, retention.Scope{To: d.now}, false); err != nil || d.pending(t) != 2 {
		t.Fatalf("Delete: %v; %d wait, want both", err, d.pending(t))
	}
	d.now = d.now.Add(5 * time.Minute)
	s := retention.New(d.idx, d.st.Segments(), retention.Policy{}, retention.Options{ArchiveDir: d.root, FS: failingCopy{stuck}, Now: func() time.Time { return d.now }})
	if _, err := s.Sweep(ctx); err == nil {
		t.Fatal("the sweep says nothing of the file it could not remove")
	}
	if !there(stuck) || there(other) || d.pending(t) != 1 {
		t.Fatalf("there: %v and %v, %d wait; want the first alone", there(stuck), there(other), d.pending(t))
	}
	if d.sweep(t, d.sweeper(retention.Policy{})); there(stuck) || d.pending(t) != 0 {
		t.Fatalf("there %v, %d wait; want it gone by the next sweep", there(stuck), d.pending(t))
	}
}

// Exports go by the camera and their span in the store, so one of a
// recording without a row is found too; it stays unless asked for. The
// Events of the time stay in any case (ADR-0025: the row is index data).
func TestExportsAndEventsOfARecordingWithoutARow(t *testing.T) {
	ctx := context.Background()
	d, begun, _, fresh := live(t)
	id, err := d.st.Events().Append(ctx, store.Event{Camera: "cam_a", Kind: "motion", At: begun.Add(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	var asked []bool
	s := retention.New(d.idx, d.st.Segments(), retention.Policy{}, retention.Options{ArchiveDir: d.root, Now: func() time.Time { return d.now },
		Exports: probe{func(match export.Footage) {
			asked = append(asked, match("cam_a", begun.Add(time.Second), begun.Add(2*time.Second)), match("cam_b", begun, d.now))
		}}})
	scope := retention.Scope{Cameras: []string{"cam_a"}, From: begun, To: d.now}
	if _, err := s.Delete(ctx, scope, false); err != nil || len(asked) != 0 {
		t.Fatalf("Delete: %v; exports touched without being asked for: %v", err, asked)
	}
	scope.Exports = true
	if _, err := s.Delete(ctx, scope, false); err != nil || len(asked) != 2 || !asked[0] || asked[1] {
		t.Fatalf("Delete: %v; matches the export of cam_a and of cam_b: %v", err, asked)
	}
	d.now = d.now.Add(5 * time.Minute)
	d.sweep(t, s)
	if _, found, err := d.st.Events().Get(ctx, id); err != nil || !found || anyThere(fresh) {
		t.Fatalf("the Event is there %v, %v; the footage %v", found, err, anyThere(fresh))
	}
}

// probe is an exports store that shows what footage it is asked about.
type probe struct{ ask func(export.Footage) }

func (probe) Prune(context.Context, time.Time) (export.Pruned, error) { return export.Pruned{}, nil }
func (p probe) Remove(_ context.Context, match export.Footage, _ bool) (export.Pruned, error) {
	p.ask(match)
	return export.Pruned{}, nil
}
