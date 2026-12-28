package archive

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A reconcile that failed files nothing: what it could not read may be
// a disk on its way out, and the rows may not say what is there.
func TestNoFilingAfterAFailedReconcile(t *testing.T) {
	ctx := context.Background()
	idx := newIndex(t, WithFiling(0))
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	old := filepath.Join(stream, formatFileTime(t0)+".mp4")
	writeSegment(t, old, 1)
	writeSegment(t, filepath.Join(stream, formatFileTime(t0.Add(time.Hour))+".mp4"), 1)
	if _, err := idx.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	var failed error
	idx.failed = func(err error) { failed = err }
	idx.readDir = func(dir string) ([]fs.DirEntry, error) {
		if dir == stream {
			return nil, errors.New("input/output error")
		}
		return os.ReadDir(dir)
	}
	idx.pass(ctx, root, idx.now())
	if failed == nil {
		t.Fatal("the reconcile did not fail")
	}
	if !exists(old) {
		t.Fatal("filed after a failed reconcile")
	}
}

// Filing runs when a segment closed (one was added), when the last pass
// left something, and hourly; a minute with nothing new reads no rows
// for it.
func TestFilingRunsWhenThereCanBeSomethingToFile(t *testing.T) {
	ctx := context.Background()
	idx := newIndex(t, WithFiling(0))
	clock := time.Now()
	idx.now = func() time.Time { return clock }
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	writeSegment(t, filepath.Join(stream, formatFileTime(t0)+".mp4"), 1)
	writeSegment(t, filepath.Join(stream, formatFileTime(t0.Add(2*time.Hour))+".mp4"), 1)
	watched(t, idx, root)
	began := clock
	idx.pass(ctx, root, began)
	if !exists(filepath.Join(stream, "2026-11-09", formatFileTime(t0)+".mp4")) {
		t.Fatal("the first pass filed nothing")
	}
	// A segment the index knows already, not in its day: no reconcile
	// adds it, so only the hourly pass files it.
	odd := filepath.Join(stream, formatFileTime(t0.Add(time.Hour))+".mp4")
	writeSegment(t, odd, 1)
	seg, ok := ParsePath(root, odd)
	if !ok {
		t.Fatal("bad name")
	}
	if err := idx.fill(&seg); err != nil {
		t.Fatal(err)
	}
	seg.Complete, seg.Analysis = true, AnalysisVersion
	if err := idx.Upsert(ctx, seg); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(time.Minute)
	idx.pass(ctx, root, began)
	if !exists(odd) {
		t.Fatal("filed in a minute where nothing was added")
	}
	clock = clock.Add(FullEvery)
	idx.pass(ctx, root, began)
	if exists(odd) {
		t.Fatal("not filed by the hourly pass")
	}
}

// The clock stepped back: the segment the engine writes is no longer
// the newest by name. Filing leaves it alone while it is written, and its
// row follows it as it grows.
func TestFilingNeverMovesASegmentStillWritten(t *testing.T) {
	ctx := context.Background()
	idx := newIndex(t)
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	closedOld := filepath.Join(stream, formatFileTime(t0)+".mp4")
	writing := filepath.Join(stream, formatFileTime(t0.Add(time.Hour))+".mp4")
	newestByName := filepath.Join(stream, formatFileTime(t0.Add(2*time.Hour))+".mp4")
	writeSegment(t, closedOld, 1)
	writeSegment(t, newestByName, 1)
	writeSegment(t, writing, 1)
	now := time.Now()
	if err := os.Chtimes(writing, now, now); err != nil { // the engine writes it now
		t.Fatal(err)
	}
	watched(t, idx, root, writing)
	if _, err := idx.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	if n, err := idx.File(ctx); n != 1 || err != nil {
		t.Fatalf("File = %d, %v; want only the closed old one", n, err)
	}
	if !exists(writing) {
		t.Fatal("the segment being written was filed")
	}
	if err := os.WriteFile(writing, segmentBytes(t, nil, 3), 0o600); err != nil { // the engine wrote on
		t.Fatal(err)
	}
	if _, err := idx.Refresh(ctx, root); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(writing)
	for _, r := range rowsOf(t, idx) {
		if r.Path == writing && (r.Bytes != st.Size() || r.Duration != 3*time.Second) {
			t.Fatalf("row = %d bytes %v, file %d bytes 3s", r.Bytes, r.Duration, st.Size())
		}
	}
}

// On a file system that does not update a directory's modification time
// (FAT under some systems), a segment copied into an old day is found by
// the hourly full pass at the latest.
func TestRefreshReadsEverythingHourly(t *testing.T) {
	ctx := context.Background()
	idx := newIndex(t)
	clock := time.Now()
	idx.now = func() time.Time { return clock }
	root := t.TempDir()
	thirtyDays(t, root)
	watched(t, idx, root)
	if _, err := idx.Refresh(ctx, root); err != nil { // the first one reads everything
		t.Fatal(err)
	}
	day := filepath.Join(root, "cam_a", "main", "2026-11-12")
	st, _ := os.Stat(day)
	writeSegment(t, filepath.Join(day, formatFileTime(time.Date(2026, 11, 12, 20, 0, 0, 0, time.UTC))+".mp4"), 1)
	_ = os.Chtimes(day, st.ModTime(), st.ModTime()) // as if the directory's time had not changed
	clock = clock.Add(time.Minute)
	if rep, err := idx.Refresh(ctx, root); err != nil || rep.Added != 0 {
		t.Fatalf("Refresh = %+v, %v; want the unchanged day left unread", rep, err)
	}
	clock = clock.Add(FullEvery)
	if rep, err := idx.Refresh(ctx, root); err != nil || rep.Added != 1 {
		t.Fatalf("Refresh = %+v, %v; want the copied segment from the hourly full read", rep, err)
	}
}

// The same for the sealer: a plain segment in a day it remembered as
// sealed is sealed by the hourly full pass at the latest.
func TestSealingReadsEverythingHourly(t *testing.T) {
	ctx := context.Background()
	idx := newIndex(t)
	clock := time.Now()
	idx.now = func() time.Time { return clock }
	root := t.TempDir()
	thirtyDays(t, root)
	watched(t, idx, root)
	key := newKey(t)
	if _, err := sealTwice(ctx, idx, root, key.Recipient()); err != nil {
		t.Fatal(err)
	}
	day := filepath.Join(root, "cam_a", "main", "2026-11-12")
	ago := time.Now().Add(-time.Hour)
	_ = os.Chtimes(day, ago, ago)
	clock = clock.Add(time.Minute)
	if _, err := sealTwice(ctx, idx, root, key.Recipient()); err != nil { // remembers the day as sealed
		t.Fatal(err)
	}
	writeSegment(t, filepath.Join(day, formatFileTime(time.Date(2026, 11, 12, 20, 0, 0, 0, time.UTC))+".mp4"), 1)
	_ = os.Chtimes(day, ago, ago)
	clock = clock.Add(time.Minute)
	if n, err := sealTwice(ctx, idx, root, key.Recipient()); err != nil || n != 0 {
		t.Fatalf("Seal = %d, %v; want the unchanged day left unread", n, err)
	}
	clock = clock.Add(FullEvery)
	watched(t, idx, root)
	if n, err := sealTwice(ctx, idx, root, key.Recipient()); err != nil || n != 1 {
		t.Fatalf("Seal = %d, %v; want the plain segment sealed by the hourly full read", n, err)
	}
}

// A day directory in which the sealer left a plain segment (not closed
// yet) is read again by the next pass even though it did not change.
func TestSealingRereadsADayWithAPlainSegmentLeft(t *testing.T) {
	ctx := context.Background()
	idx := newIndex(t)
	root := t.TempDir()
	day := filepath.Join(root, "cam_a", "main", "2026-11-09")
	seg := filepath.Join(day, formatFileTime(t0)+".mp4")
	writeSegment(t, seg, 1)
	now := time.Now()
	_ = os.Chtimes(seg, now, now) // the stream's newest, written now
	ago := now.Add(-time.Hour)
	_ = os.Chtimes(day, ago, ago)
	key := newKey(t)
	if n, err := sealTwice(ctx, idx, root, key.Recipient()); err != nil || n != 0 {
		t.Fatalf("Seal = %d, %v; want the open segment left", n, err)
	}
	tick(idx, time.Hour)
	if n, err := sealTwice(ctx, idx, root, key.Recipient()); err != nil || n != 1 {
		t.Fatalf("Seal = %d, %v; want it sealed once closed", n, err)
	}
}

// Spans read the day directories named by the hive's local date, which
// is a day off the UTC one around midnight, east and west of UTC.
func TestSpansReadTheLocalDayAcrossUTCMidnight(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		loc   *time.Location
		start time.Time
	}{
		{berlin, time.Date(2026, 11, 9, 23, 30, 0, 0, time.UTC)}, // 10 Nov local
		{newYork, time.Date(2026, 11, 10, 1, 0, 0, 0, time.UTC)}, // 9 Nov local
	} {
		root := t.TempDir()
		stream := filepath.Join(root, "cam_1", "main")
		name := localName(tc.start, tc.loc)
		writeSegment(t, filepath.Join(stream, name[:10], name), 4)
		if got := spanLength(t, root, tc.start, 4*time.Second); got != 4*time.Second {
			t.Errorf("%s: span = %v, want 4s", tc.loc, got)
		}
	}
}

// RemoveFile deletes a segment's file where its row says, or where the
// hive put it since: sealed beside it, or filed, plain or sealed, from a
// plain or a sealed row; nothing there is ErrNotExist.
func TestRemoveFileFollowsTheFile(t *testing.T) {
	idx := newIndex(t)
	stream := filepath.Join(t.TempDir(), "cam_a", "main")
	flat := filepath.Join(stream, formatFileTime(t0)+".mp4")
	day := filepath.Join(stream, "2026-11-09", filepath.Base(flat))
	for _, tc := range []struct{ row, file, removed string }{
		{flat, flat, flat},
		{flat, flat + SealedExt, flat + SealedExt},
		{flat, day, day},
		{flat, day + SealedExt, day + SealedExt},
		{flat + SealedExt, day + SealedExt, day + SealedExt},
		{day, day, day},
		{flat + SealedExt, day, day},
		{flat, "", ""},
	} {
		if tc.file != "" {
			writeSegment(t, tc.file, 1)
		}
		path, err := idx.RemoveFile(Segment{Camera: "cam_a", Stream: "main", Start: t0, Path: tc.row}, os.Remove)
		switch {
		case tc.removed == "" && !errors.Is(err, fs.ErrNotExist):
			t.Errorf("row %s, file %s: %v, want not exist", tc.row, tc.file, err)
		case tc.removed != "" && (err != nil || path != tc.removed || exists(tc.file)):
			t.Errorf("row %s, file %s: removed %s, %v", tc.row, tc.file, path, err)
		}
		_ = os.Remove(day)
	}
}

// A second copy of a segment (a copy by hand, or a move cut off and
// resumed by an older version) is not indexed: it is logged once, counted
// until it is gone, and never taken for the sealer's leftover.
func TestASecondCopyIsLoggedOnceAndCounted(t *testing.T) {
	ctx := context.Background()
	var log strings.Builder
	idx := newIndex(t, WithLogger(slog.New(slog.NewTextHandler(&log, nil))))
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	name := formatFileTime(t0) + ".mp4"
	flat := filepath.Join(stream, name)
	writeSegment(t, flat, 1)
	writeSegment(t, filepath.Join(stream, "2026-11-09", name), 2)
	leftover := filepath.Join(stream, formatFileTime(t0.Add(time.Hour))+".mp4")
	writeSegment(t, leftover, 1)
	writeSegment(t, leftover+SealedExt, 1) // stands in for its seal
	writeSegment(t, filepath.Join(stream, formatFileTime(t0.Add(2*time.Hour))+".mp4"), 1)
	st, _ := os.Stat(flat)
	for range 2 {
		if _, err := idx.Refresh(ctx, root); err != nil {
			t.Fatal(err)
		}
		if n, b := idx.Strays(); n != 1 || b != st.Size() {
			t.Fatalf("Strays = %d, %d; want the flat copy, %d bytes", n, b, st.Size())
		}
	}
	if got := strings.Count(log.String(), flat); got != 1 {
		t.Fatalf("logged %d times, want once:\n%s", got, log.String())
	}
	_ = os.Remove(flat)
	if _, err := idx.Refresh(ctx, root); err != nil {
		t.Fatal(err)
	}
	if n, b := idx.Strays(); n != 0 || b != 0 {
		t.Fatalf("Strays = %d, %d after it went", n, b)
	}
}
