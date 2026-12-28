package retention_test

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/retention"
	"github.com/camhive/hive/internal/store"
)

// #173: retention removes whole days from the old end, and a day whose
// last segment it deleted goes with it; a day that still holds footage,
// and the stream directory, stay.
func TestRetentionRemovesTheDayItEmptied(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	name := func(t time.Time) string { return t.Format("2006-01-02_15-04-05") + "-000000_Z.mp4" }
	old, kept := now.AddDate(0, 0, -10), now.AddDate(0, 0, -1)
	for _, p := range []string{
		filepath.Join(stream, old.Format("2006-01-02"), name(old)),
		filepath.Join(stream, old.Format("2006-01-02"), name(old.Add(time.Hour))),
		filepath.Join(stream, kept.Format("2006-01-02"), name(kept)),
		filepath.Join(stream, name(now)),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("footage"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	idx := watched(t, st, root)
	sw := retention.New(idx, st.Segments(), retention.Policy{DefaultDays: 7}, retention.Options{ArchiveDir: root, Now: func() time.Time { return now }})
	rep, err := sw.Sweep(ctx)
	if err != nil || rep.ByAge != 2 {
		t.Fatalf("Sweep = %+v, %v; want the old day's two segments", rep, err)
	}
	if _, err := os.Stat(filepath.Join(stream, old.Format("2006-01-02"))); !os.IsNotExist(err) {
		t.Fatalf("the emptied day is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stream, kept.Format("2006-01-02"))); err != nil {
		t.Fatalf("the kept day: %v", err)
	}
}

// #173: a segment the hive filed into its day directory, or sealed, after
// a deletion read its row is deleted where it lies: an owner deletion
// never logs a deletion for footage that stays on disk.
func TestADeletionFollowsASegmentFiledOrSealedMeanwhile(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	start := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	name := func(k int) string {
		return start.Add(time.Duration(k)*time.Minute).Format("2006-01-02_15-04-05") + "-000000_Z.mp4"
	}
	day := filepath.Join(stream, start.Format("2006-01-02"))
	if err := os.MkdirAll(day, 0o750); err != nil {
		t.Fatal(err)
	}
	for k := range 4 {
		if err := os.WriteFile(filepath.Join(stream, name(k)), []byte("footage"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	idx := watched(t, st, root)
	// After the rows were read: filed, filed sealed, sealed in place.
	moves := map[string]string{
		name(0): filepath.Join(day, name(0)),
		name(1): filepath.Join(day, name(1)) + archive.SealedExt,
		name(2): filepath.Join(stream, name(2)) + archive.SealedExt,
	}
	for from, to := range moves {
		if err := os.Rename(filepath.Join(stream, from), to); err != nil {
			t.Fatal(err)
		}
	}
	now := start.Add(time.Hour)
	sw := retention.New(idx, st.Segments(), retention.Policy{}, retention.Options{ArchiveDir: root, Now: func() time.Time { return now }})
	if _, err := sw.Delete(ctx, retention.Scope{To: now}, false); err != nil {
		t.Fatal(err)
	}
	for _, to := range moves {
		if _, err := os.Lstat(to); !os.IsNotExist(err) {
			t.Errorf("%s is still there after its deletion was logged: %v", to, err)
		}
	}
	if _, err := os.Stat(day); !os.IsNotExist(err) {
		t.Errorf("the emptied day is still there: %v", err)
	}
	if rep, err := idx.Reconcile(ctx, root); err != nil || rep.Added != 0 {
		t.Fatalf("Reconcile after the deletion = %+v, %v; want nothing found again", rep, err)
	}
}

// failingCopy is the real file system, except that one path cannot be
// removed.
type failingCopy struct{ path string }

func (f failingCopy) Remove(path string) error {
	if path == f.path {
		return &os.PathError{Op: "remove", Path: path, Err: syscall.EACCES}
	}
	return os.Remove(path)
}
func (failingCopy) Free(string) (int64, error) { return 1 << 40, nil }

// A deletion whose segment went but one of its second copies could not
// be removed says both: the deletion is logged and the row goes, and the
// copy that stayed is pending until a sweep has removed it.
func TestADeletionThatLeavesACopyIsLoggedAndGoesOn(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	start := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	name := start.Format("2006-01-02_15-04-05") + "-000000_Z.mp4"
	indexed, stray := filepath.Join(stream, start.Format("2006-01-02"), name), filepath.Join(stream, "2026-12-21", name)
	newest := filepath.Join(stream, start.Add(time.Hour).Format("2006-01-02_15-04-05")+"-000000_Z.mp4")
	for _, p := range []string{indexed, stray, newest} {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("footage"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	idx := watched(t, st, root)
	now := start.Add(2 * time.Hour)
	sw := retention.New(idx, st.Segments(), retention.Policy{}, retention.Options{ArchiveDir: root, FS: failingCopy{stray}, Now: func() time.Time { return now }})
	plan, err := sw.Delete(ctx, retention.Scope{To: start.Add(time.Minute)}, false)
	if err != nil || len(plan.Cameras) != 1 || plan.Cameras[0].Pending != 1 {
		t.Fatalf("Delete = %+v, %v; want the copy that stayed pending", plan, err)
	}
	if _, err := os.Stat(indexed); !os.IsNotExist(err) {
		t.Fatalf("the segment is still there: %v", err)
	}
	if log, _ := st.Segments().Deletions(ctx, 10); len(log) != 1 {
		t.Fatalf("deletion log = %+v; want the deletion of the segment that went", log)
	}
	if rows, _ := st.Segments().All(ctx); len(rows) != 1 {
		t.Fatalf("rows = %d; want only the newest", len(rows))
	}
	sweep := func(idx *archive.Index) int {
		if _, err := retention.New(idx, st.Segments(), retention.Policy{}, retention.Options{ArchiveDir: root, Now: func() time.Time { return now }}).Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		p, err := st.Segments().Pending(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(p)
	}
	if n := sweep(idx); n != 1 { // the hive has not looked at the copy for long enough
		t.Fatalf("%d deletions wait for the copy; want one", n)
	}
	if n := sweep(watched(t, st, root)); n != 0 {
		t.Fatalf("%d deletions wait", n)
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Fatalf("the copy is still there: %v", err)
	}
}
