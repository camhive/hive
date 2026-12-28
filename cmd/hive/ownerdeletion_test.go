package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/camhive/hive/internal/hiveconfig"
	"github.com/camhive/hive/internal/retention"
	"github.com/camhive/hive/internal/store"
)

// The owner reads in the hive's activity that what the receipt called
// pending is gone (#281).
func TestTheActionLogSaysWhatADeletionWaitedFor(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	to := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	tell := recordOwnerDeletion(st, slog.New(slog.DiscardHandler))
	tell(retention.OwnerDeletion{Camera: "cam_1", To: to, Segments: 1, Bytes: 7, Pending: 1})
	tell(retention.OwnerDeletion{Camera: "cam_1", From: to.Add(-time.Hour), To: to, Segments: 1, Bytes: 8})
	tell(retention.OwnerDeletion{Camera: "cam_1", To: to, Pending: 2, GaveUp: true})
	got, err := st.Actions().Recent(ctx, 10)
	if err != nil || len(got) != 3 {
		t.Fatalf("actions = %+v, %v", got, err)
	}
	if a := got[0]; a.Actor != "hive" || a.Action != "archive.delete_gave_up" || a.Target != "cam_1" || string(a.Details) != `{"bytes":0,"left":2,"segments":0,"to":"2026-12-27T12:00:00Z"}` {
		t.Errorf("gave up: %+v, details %s", a, a.Details)
	}
	for k, want := range []string{ // newest first
		`{"bytes":8,"from":"2026-12-27T11:00:00Z","pending":0,"segments":1,"to":"2026-12-27T12:00:00Z"}`,
		`{"bytes":7,"pending":1,"segments":1,"to":"2026-12-27T12:00:00Z"}`,
	} {
		if a := got[k+1]; a.Actor != "hive" || a.Action != "archive.delete_pending" || a.Target != "cam_1" || string(a.Details) != want {
			t.Errorf("action %+v, details %s; want %s", a, a.Details, want)
		}
	}
}

// An assembled hive's sweeper writes it there: a deletion that a crash cut
// off is over once its last file is gone.
func TestAnAssembledHiveTellsOfADeletionThatWaited(t *testing.T) {
	ctx := context.Background()
	paths := hiveconfig.DefaultPaths().WithDataDir(t.TempDir())
	cfg, _, err := hiveconfig.Load(paths)
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := hiveconfig.LoadOrCreateKey(paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.ArchiveDir, "cam_1", "main"), 0o750); err != nil {
		t.Fatal(err)
	}
	parts, err := assemble(ctx, cfg, paths, key, "hv_test", "test", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer parts.close()
	if parts.sweeper == nil {
		t.Skip("no video engine here")
	}
	p := store.PendingDeletion{Camera: "cam_1", To: time.Now(), CreatedAt: time.Now(), Files: []string{"main/2026-12-27_12-00-00-000000_Z.mp4"}}
	if _, err := parts.store.Segments().AddPending(ctx, []store.PendingDeletion{p}); err != nil {
		t.Fatal(err)
	}
	if _, err := parts.sweeper.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := parts.store.Actions().Recent(ctx, 10)
	if err != nil || !slices.ContainsFunc(got, func(a store.Action) bool { return a.Action == "archive.delete_pending" && a.Target == "cam_1" }) {
		t.Fatalf("actions = %+v, %v; want archive.delete_pending", got, err)
	}
}
