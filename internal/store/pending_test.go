package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/camhive/hive/internal/store"
)

// ADR-0016: a deletion that waits for a segment still being written
// survives a restart until it is done.
func TestPendingDeletionsArePersistedUntilDone(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	r := s.Segments()
	t0 := time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC)
	a := store.PendingDeletion{Camera: "cam_1", From: t0, To: t0.Add(time.Hour), CreatedAt: t0.Add(2 * time.Hour)}
	b := store.PendingDeletion{Camera: "cam_2", To: t0} // from the beginning
	a.Files = []string{"sub/b.mp4", "main/a.mp4"}
	ids, err := r.AddPending(ctx, []store.PendingDeletion{a, b})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != ids[0] || got[1].ID != ids[1] || got[0].Camera != "cam_1" || !got[0].From.Equal(t0) || !got[0].To.Equal(t0.Add(time.Hour)) || !got[1].From.IsZero() || got[0].Nameless {
		t.Fatalf("pending = %+v", got)
	}
	files := func(id int64) string {
		f, err := r.PendingFiles(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(f, " ")
	}
	if files(ids[0]) != "main/a.mp4 sub/b.mp4" || files(ids[1]) != "" {
		t.Fatalf("files %q and %q", files(ids[0]), files(ids[1]))
	}
	for range 2 { // the same again changes nothing
		if err := r.KeepPending(ctx, ids[0], 90*time.Second, []string{"sub/b.mp4"}); err != nil {
			t.Fatal(err)
		}
	}
	if got, err = r.Pending(ctx); err != nil || got[0].Waited != 90*time.Second || got[1].Waited != 0 || files(ids[0]) != "sub/b.mp4" {
		t.Fatalf("kept: %+v, %v, files %q", got, err, files(ids[0]))
	}
	if err := r.DonePending(ctx, got[0].ID); err != nil {
		t.Fatal(err)
	}
	if got, _ = r.Pending(ctx); len(got) != 1 || got[0].Camera != "cam_2" || files(ids[0]) != "" {
		t.Fatalf("after done = %+v", got)
	}
}

// The deletions of one request are recorded all or none, and one that a hive
// up to v0.1.13 recorded is known by having no files with it.
func TestPendingDeletionsAreRecordedTogether(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "hive.db")
	s, err := store.Open(ctx, path, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, q := range []string{
		`CREATE TRIGGER no_b BEFORE INSERT ON pending_deletion WHEN NEW.camera = 'cam_b' BEGIN SELECT RAISE(ABORT, 'no'); END`,
		`INSERT INTO pending_deletion (camera, from_utc, to_utc, created_at) VALUES ('cam_old', '', '2026-12-27T00:00:00.000Z', '2026-12-27T00:00:00.000Z')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Segments().AddPending(ctx, []store.PendingDeletion{{Camera: "cam_a", Files: []string{"main/a.mp4"}}, {Camera: "cam_b"}}); err == nil {
		t.Fatal("the second was refused, and no error")
	}
	if got, err := s.Segments().Pending(ctx); err != nil || len(got) != 1 || got[0].Camera != "cam_old" || !got[0].Nameless {
		t.Fatalf("pending = %+v, %v; want the old hive's alone", got, err)
	}
}
