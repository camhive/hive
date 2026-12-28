package retention_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/retention"
	"github.com/camhive/hive/internal/store"
)

// The file the engine writes is not deleted, whatever its name says beside
// the others (#278): these tests run on real files, as the file is what shows
// that it is written.

type disk struct {
	st   *store.Store
	db   string // its file
	idx  *archive.Index
	root string
	now  time.Time
	free int64 // what the archive's disk has left; a deletion does not change it
}

func newDisk(t *testing.T) *disk {
	t.Helper()
	db := filepath.Join(t.TempDir(), "hive.db")
	st, err := store.Open(context.Background(), db, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	d := &disk{st: st, db: db, root: t.TempDir(), now: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC), free: 1 << 40}
	d.idx = archive.NewIndex(st, archive.WithClock(func() time.Time { return d.now }))
	return d
}

// write appends to the main stream's segment named start, now.
func (d *disk) write(t *testing.T, cam string, start time.Time) string {
	t.Helper()
	return d.writeTo(t, cam, "main", start)
}

// writeTo is write for any stream.
func (d *disk) writeTo(t *testing.T, cam, stream string, start time.Time) string {
	t.Helper()
	path := filepath.Join(d.root, cam, stream, start.Format("2006-01-02_15-04-05")+"-000000_Z.mp4")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("footage"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, d.now, d.now); err != nil {
		t.Fatal(err)
	}
	return path
}

func (d *disk) reconcile(t *testing.T) {
	t.Helper()
	if _, err := d.idx.Reconcile(context.Background(), d.root); err != nil {
		t.Fatal(err)
	}
}

func (d *disk) sweeper(p retention.Policy) *retention.Sweeper {
	return retention.New(d.idx, d.st.Segments(), p, retention.Options{FS: diskFS{d}, ArchiveDir: d.root, Now: func() time.Time { return d.now }})
}

type diskFS struct{ d *disk }

func (diskFS) Remove(path string) error     { return os.Remove(path) }
func (f diskFS) Free(string) (int64, error) { return f.d.free, nil }

// watched is the index of a hive that has run for a while: it has looked at
// the files under root twice, a WritingWindow apart.
func watched(t *testing.T, st *store.Store, root string, opts ...archive.Option) *archive.Index {
	t.Helper()
	now := time.Now()
	idx := archive.NewIndex(st, append(opts, archive.WithClock(func() time.Time { return now }))...)
	for range 2 {
		if _, err := idx.Reconcile(context.Background(), root); err != nil {
			t.Fatal(err)
		}
		now = now.Add(archive.WritingWindow)
	}
	return idx
}

func there(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func (d *disk) pending(t *testing.T) int {
	t.Helper()
	p, err := d.st.Segments().Pending(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(p)
}

// ADR-0016: the owner deletes everything. The files still being written wait,
// also the one whose name is behind a file named ahead of the clock, and also
// over a restart; closed they go with the next sweep. A last file nobody
// writes any more (camera off) goes at once.
func TestOwnerDeletionWaitsForTheFileBeingWritten(t *testing.T) {
	ctx := context.Background()
	for name, step := range map[string]time.Duration{"a right clock": 0, "a minute back": time.Minute, "an hour back": time.Hour, "two days back": 48 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			d := newDisk(t)
			begin := d.now
			idle := d.write(t, "cam_off", begin.Add(-5*24*time.Hour))
			old := d.write(t, "cam_a", begin.Add(-10*time.Minute))
			if step > 0 {
				d.write(t, "cam_a", begin.Add(step))
			}
			d.now = d.now.Add(10 * time.Minute)
			for range 7 {
				d.write(t, "cam_a", begin)
				d.write(t, "cam_b", begin)
				d.reconcile(t)
				d.now = d.now.Add(20 * time.Second)
			}
			live, liveB := d.write(t, "cam_a", begin), d.write(t, "cam_b", begin)

			s := d.sweeper(retention.Policy{})
			scope := retention.Scope{To: begin.Add(100 * 24 * time.Hour)}
			for _, dryRun := range []bool{true, false} {
				plan, err := s.Delete(ctx, scope, dryRun)
				if err != nil {
					t.Fatal(err)
				}
				if len(plan.Cameras) != 3 || plan.Cameras[0].Pending != 1 || plan.Cameras[1].Pending != 1 || plan.Cameras[2].Pending != 0 {
					t.Fatalf("dry run %v: plan = %+v; want one pending of cam_a and of cam_b", dryRun, plan.Cameras)
				}
			}
			if !there(live) || !there(liveB) {
				t.Fatal("a file being written was deleted")
			}
			if there(old) || there(idle) {
				t.Fatal("a closed file was kept")
			}
			if d.pending(t) != 3 {
				t.Fatalf("%d deletions wait, want one for each camera", d.pending(t))
			}

			// The engine writes on: every sweep leaves it alone.
			d.now = d.now.Add(5 * time.Minute)
			d.write(t, "cam_a", begin)
			d.write(t, "cam_b", begin)
			if _, err := s.Sweep(ctx); err != nil || !there(live) || !there(liveB) {
				t.Fatalf("sweep: %v; a file being written was deleted", err)
			}
			if d.pending(t) != 2 {
				t.Fatalf("%d deletions wait, want those of the two files being written", d.pending(t))
			}

			// It closes the files; the hive starts again, looks twice, sweeps.
			d.idx = archive.NewIndex(d.st, archive.WithClock(func() time.Time { return d.now }))
			d.reconcile(t)
			d.now = d.now.Add(archive.WritingWindow)
			d.reconcile(t)
			rep, err := d.sweeper(retention.Policy{}).Sweep(ctx)
			if err != nil || rep.ByOwner != 2 || there(live) || there(liveB) {
				t.Fatalf("sweep = %+v, %v; want both gone once closed", rep, err)
			}
			if d.pending(t) != 0 {
				t.Fatal("a finished deletion still waits")
			}
		})
	}
}

// Right after a start the hive has not seen that a camera's last file is idle:
// it is listed as pending, and a later sweep finishes the deletion.
func TestOwnerDeletionRightAfterAStartKeepsAnIdleFilePending(t *testing.T) {
	ctx, d := context.Background(), newDisk(t)
	idle := d.write(t, "cam_off", d.now.Add(-5*24*time.Hour))
	d.reconcile(t)
	s := d.sweeper(retention.Policy{})
	plan, err := s.Delete(ctx, retention.Scope{To: d.now}, false)
	if err != nil || len(plan.Cameras) != 1 || plan.Cameras[0].Pending != 1 || !there(idle) {
		t.Fatalf("Delete = %+v, %v; want the file pending", plan, err)
	}
	d.now = d.now.Add(archive.WritingWindow)
	if rep, err := s.Sweep(ctx); err != nil || rep.ByOwner != 1 || there(idle) || d.pending(t) != 0 {
		t.Fatalf("Sweep = %+v, %v; want the deletion finished", rep, err)
	}
}

// A clock that was years behind when the engine began the file: by its name
// it is the oldest and long expired, and neither rule deletes it while it is
// written. Closed, it goes by its name like any other.
func TestNoRuleDeletesTheFileBeingWritten(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		policy retention.Policy
		free   int64
	}{
		"age":   {policy: retention.Policy{DefaultDays: 30}, free: 1 << 40},
		"space": {policy: retention.Policy{MinFreeBytes: 1 << 30}},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDisk(t)
			d.free = tc.free
			newest := d.write(t, "cam_a", d.now.Add(-time.Minute))
			behind := d.now.AddDate(-3, 0, 0)
			live := ""
			s := d.sweeper(tc.policy)
			for range 20 { // ten minutes, a look and a sweep every 30 s
				live = d.write(t, "cam_a", behind)
				d.reconcile(t)
				d.write(t, "cam_a", behind)
				if _, err := s.Sweep(ctx); err != nil || !there(live) {
					t.Fatalf("Sweep: %v; the file being written is there: %v", err, there(live))
				}
				d.now = d.now.Add(30 * time.Second)
			}
			d.reconcile(t)
			d.now = d.now.Add(archive.WritingWindow)
			d.reconcile(t)
			if _, err := s.Sweep(ctx); err != nil || there(live) || !there(newest) {
				t.Fatalf("Sweep: %v; want only the closed one gone", err)
			}
		})
	}
}

// The index read the file while the engine paused, and took it for closed; it
// was written on since, so its row does not count.
func TestARowOlderThanTheLastWriteDoesNotDeleteTheFile(t *testing.T) {
	ctx := context.Background()
	d := newDisk(t)
	behind := d.now.AddDate(-3, 0, 0)
	d.write(t, "cam_a", d.now)
	live := d.write(t, "cam_a", behind)
	d.reconcile(t)
	d.now = d.now.Add(archive.WritingWindow)
	d.reconcile(t)
	if segs, _ := d.idx.All(ctx); len(segs) != 2 || !segs[0].Complete {
		t.Fatalf("segments = %+v; want the first complete", segs)
	}
	d.write(t, "cam_a", behind)
	d.free = 0
	if _, err := d.sweeper(retention.Policy{DefaultDays: 30, MinFreeBytes: 1}).Sweep(ctx); err != nil || !there(live) {
		t.Fatalf("Sweep: %v; the file written on is there: %v", err, there(live))
	}
}
