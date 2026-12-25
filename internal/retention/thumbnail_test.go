package retention_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/retention"
	"github.com/camhive/hive/internal/store"
)

// thumbs is an archive on disk with footage at three hours, two of them
// days ago, and a sealed and a plain thumbnail beside each.
type thumbs struct {
	st   *store.Store
	idx  *archive.Index
	root string
	at   []time.Time // of the footage, oldest first
	now  time.Time
}

func newThumbs(t *testing.T) *thumbs {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	key, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	var to age.Recipient
	f := &thumbs{st: st, root: t.TempDir(), now: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)}
	f.idx = archive.NewIndex(st, archive.WithRecipient(func() (age.Recipient, error) { return to, nil }))
	f.at = []time.Time{f.now.AddDate(0, 0, -10), f.now.AddDate(0, 0, -9), f.now.Add(-time.Hour)}
	for k, at := range f.at {
		p := f.segment(at)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("footage"), 0o600); err != nil {
			t.Fatal(err)
		}
		end := at.Add(time.Minute)
		if err := os.Chtimes(p, end, end); err != nil {
			t.Fatal(err)
		}
		for n, r := range []age.Recipient{nil, key.Recipient()} {
			to = r
			if err := f.idx.PutThumbnail(ctx, f.root, "cam_a", "main", at, int64(10*k+n+1), []byte("\xff\xd8\xff a picture")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := f.idx.Reconcile(ctx, f.root); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *thumbs) segment(at time.Time) string {
	return filepath.Join(f.root, "cam_a", "main", at.Format("2006-01-02"), at.Format("2006-01-02_15-04-05")+"-000000_Z.mp4")
}

func (f *thumbs) sweeper(p retention.Policy, fs retention.FS) *retention.Sweeper {
	return retention.New(f.idx, f.st.Segments(), p, retention.Options{ArchiveDir: f.root, FS: fs, Now: func() time.Time { return f.now }})
}

// left checks which hours of footage are left: each with its two
// thumbnails, the others without even their day directory.
func (f *thumbs) left(t *testing.T, want ...bool) {
	t.Helper()
	for k, at := range f.at {
		files, err := os.ReadDir(filepath.Dir(f.segment(at)))
		switch {
		case want[k] && len(files) != 3:
			t.Errorf("footage of %v: %d files, %v; want the segment and two thumbnails", at, len(files), err)
		case !want[k] && !os.IsNotExist(err):
			t.Errorf("footage of %v: %v still in its day directory, %v", at, files, err)
		}
	}
}

func TestRetentionByAgeTakesTheThumbnailsWithTheFootage(t *testing.T) {
	f := newThumbs(t)
	if rep, err := f.sweeper(retention.Policy{DefaultDays: 7}, nil).Sweep(context.Background()); err != nil || rep.ByAge != 2 {
		t.Fatalf("Sweep = %+v, %v; want two segments by age", rep, err)
	}
	f.left(t, false, false, true)
}

func TestACamerasOwnRetentionTakesTheThumbnailsWithTheFootage(t *testing.T) {
	f := newThumbs(t)
	own := func(context.Context) (map[string]int, error) { return map[string]int{"cam_a": 7}, nil }
	if rep, err := f.sweeper(retention.Policy{CameraDays: own}, nil).Sweep(context.Background()); err != nil || rep.ByAge != 2 {
		t.Fatalf("Sweep = %+v, %v; want two segments by the camera's days", rep, err)
	}
	f.left(t, false, false, true)
}

func TestTheOwnersDeletionOfARangeTakesTheThumbnailsWithTheFootage(t *testing.T) {
	f := newThumbs(t)
	sc := retention.Scope{Cameras: []string{"cam_a"}, From: f.at[1].Add(-time.Minute), To: f.at[1].Add(time.Minute)}
	sw := f.sweeper(retention.Policy{}, nil)
	if _, err := sw.Delete(context.Background(), sc, true); err != nil {
		t.Fatal(err)
	}
	f.left(t, true, true, true) // a dry run
	if _, err := sw.Delete(context.Background(), sc, false); err != nil {
		t.Fatal(err)
	}
	f.left(t, true, false, true)
}

// fullDisk is the real file system on a disk that has room again once a
// segment is gone.
type fullDisk struct{ segment string }

func (fullDisk) Remove(path string) error {
	err := os.Remove(path)
	archive.RemoveEmptyDay(path)
	return err
}

func (fullDisk) Modified(string) (time.Time, error) { return time.Time{}, nil }

func (d fullDisk) Free(string) (int64, error) {
	if _, err := os.Stat(d.segment); err == nil {
		return 0, nil
	}
	return 1 << 40, nil
}

func TestAFullDiskTakesTheThumbnailsWithTheOldestFootage(t *testing.T) {
	f := newThumbs(t)
	disk := fullDisk{f.segment(f.at[0])}
	if rep, err := f.sweeper(retention.Policy{MinFreeBytes: 1 << 30}, disk).Sweep(context.Background()); err != nil || rep.BySpace != 1 {
		t.Fatalf("Sweep = %+v, %v; want one segment for space", rep, err)
	}
	f.left(t, false, true, true)
}

// Footage an older hive deleted, which knows no thumbnails: the next
// sweep takes those it left, and the day directory they kept.
func TestASweepTakesThumbnailsWhoseFootageIsGone(t *testing.T) {
	f := newThumbs(t)
	if err := os.Remove(f.segment(f.at[0])); err != nil {
		t.Fatal(err)
	}
	if _, err := f.idx.Reconcile(context.Background(), f.root); err != nil {
		t.Fatal(err)
	}
	if rep, err := f.sweeper(retention.Policy{}, nil).Sweep(context.Background()); err != nil || rep.Bytes != 0 {
		t.Fatalf("Sweep = %+v, %v; want no footage deleted", rep, err)
	}
	f.left(t, false, true, true)
}

// openPicture is the real file system with one thumbnail that cannot be
// deleted (Windows: a viewer holds it open), and a full or empty disk.
type openPicture struct {
	fullDisk
	held string
}

func (o openPicture) Remove(path string) error {
	if strings.Contains(path, o.held) {
		return &os.PathError{Op: "remove", Path: path, Err: os.ErrPermission}
	}
	return o.fullDisk.Remove(path)
}

func (openPicture) Free(string) (int64, error) { return 0, nil }

// A thumbnail that cannot be deleted stops neither rule: all footage due
// goes in the same sweep, and the thumbnail once it can.
func TestAThumbnailThatCannotGoDoesNotStopTheSweep(t *testing.T) {
	ctx := context.Background()
	for name, p := range map[string]retention.Policy{"age": {DefaultDays: 7}, "space": {MinFreeBytes: 1 << 30}} {
		f := newThumbs(t)
		held := f.at[0].Format("2006-01-02_15-04-05") + "-000000_Z.1.jpg"
		rep, err := f.sweeper(p, openPicture{held: held}).Sweep(ctx)
		if err != nil || rep.ByAge+rep.BySpace != 2 {
			t.Fatalf("%s: Sweep = %+v, %v; want both old segments in one sweep", name, rep, err)
		}
		if log, _ := f.st.Segments().Deletions(ctx, 10); len(log) != 2 {
			t.Fatalf("%s: deletion log %+v, want two", name, log)
		}
		if files, _ := os.ReadDir(filepath.Dir(f.segment(f.at[0]))); len(files) != 1 || files[0].Name() != held {
			t.Fatalf("%s: left %v, want only %s", name, files, held)
		}
		if _, err := f.idx.Reconcile(ctx, f.root); err != nil {
			t.Fatal(err)
		}
		if _, err := f.sweeper(retention.Policy{}, nil).Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		f.left(t, false, false, true)
	}
}

// The owner's deletion goes on past it too and is done; the plan says that
// a picture is left, and the sweeps to come take it.
func TestTheOwnersDeletionCountsTheThumbnailsThatCouldNotGo(t *testing.T) {
	ctx := context.Background()
	f := newThumbs(t)
	held := f.at[0].Format("2006-01-02_15-04-05") + "-000000_Z.1.jpg"
	scope := retention.Scope{To: f.at[1].Add(time.Minute)}
	sw := f.sweeper(retention.Policy{}, openPicture{held: held})
	if plan, err := sw.Delete(ctx, scope, true); err != nil || plan.ThumbnailsLeft != 0 {
		t.Fatalf("preview = %+v, %v; want none left", plan, err)
	}
	plan, err := sw.Delete(ctx, scope, false)
	if err != nil || plan.ThumbnailsLeft != 1 || len(plan.Cameras) != 1 || plan.Cameras[0].Segments != 2 {
		t.Fatalf("Delete = %+v, %v; want two segments and one with a thumbnail left", plan, err)
	}
	if _, err := os.Stat(f.segment(f.at[1])); !os.IsNotExist(err) {
		t.Fatalf("the footage after it is still there: %v", err)
	}
	if _, err := f.idx.Reconcile(ctx, f.root); err != nil {
		t.Fatal(err)
	}
	if _, err := f.sweeper(retention.Policy{}, nil).Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	f.left(t, false, false, true)
}
