package archive

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// within fails the test unless fn returns within a few seconds.
func within(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s waited for a file read", what)
	}
}

// A reconcile reading a file (for hours, on a start that reads every
// file of a slow disk) holds back neither a deletion nor the storage
// overview's count of second copies: retention must free space
// meanwhile.
func TestDeletionsAndStraysDoNotWaitForAReconcilesRead(t *testing.T) {
	ctx := context.Background()
	entered, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	slow := func(seg Segment) (SegmentFile, error) {
		first.Do(func() { // closed, not sent: seen however late the test looks
			close(entered)
			<-release
		})
		return OpenPlain(seg)
	}
	idx := newIndex(t, WithOpener(slow))
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	old := filepath.Join(stream, "2026-11-09", formatFileTime(t0)+".mp4")
	writeSegment(t, old, 1)
	writeSegment(t, filepath.Join(stream, formatFileTime(t0.Add(time.Hour))+".mp4"), 1)
	done := make(chan error, 1)
	go func() { _, err := idx.Reconcile(ctx, root); done <- err }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("the reconcile ended without reading a file: %v", err)
	}
	within(t, "RemoveFile", func() {
		if _, err := idx.RemoveFile(Segment{Camera: "cam_a", Stream: "main", Start: t0, Path: old}, os.Remove); err != nil {
			t.Error(err)
		}
	})
	within(t, "Strays", func() { idx.Strays() })
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Sealing and a deletion of the same segment: whichever comes second
// finds the other's work done, and no sealed file outlives a deletion.
func TestADeletionDuringASealLeavesNoSealedFile(t *testing.T) {
	ctx := context.Background()
	idx := newIndex(t)
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	plain := filepath.Join(stream, formatFileTime(t0)+".mp4")
	writeSegment(t, plain, 1)
	writeSegment(t, filepath.Join(stream, formatFileTime(t0.Add(time.Hour))+".mp4"), 1)
	watched(t, idx, root)
	if _, err := idx.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	seg := rowsOf(t, idx)[0]
	var once sync.Once
	idx.sealedDuring = func() { // the first seal is written, not yet in place
		once.Do(func() {
			if _, err := idx.RemoveFile(seg, os.Remove); err != nil {
				t.Error(err)
			}
		})
	}
	if _, err := sealTwice(ctx, idx, root, newKey(t).Recipient()); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{plain, plain + SealedExt} {
		if exists(p) {
			t.Errorf("%s outlived its deletion", p)
		}
	}
	if tmps, _ := filepath.Glob(filepath.Join(stream, ".*")); len(tmps) != 0 {
		t.Errorf("temp files left: %v", tmps)
	}
}

// An owner deletion takes every copy of a segment: a second copy left
// beside it would otherwise be indexed again by the next pass.
func TestADeletionTakesEveryCopy(t *testing.T) {
	ctx := context.Background()
	idx := newIndex(t)
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	name := formatFileTime(t0) + ".mp4"
	copies := []string{
		filepath.Join(stream, name),
		filepath.Join(stream, "2026-11-09", name),
		filepath.Join(stream, "2026-11-09", name) + SealedExt,
		filepath.Join(stream, "2026-11-11", name), // in another day's directory
	}
	for _, p := range copies {
		writeSegment(t, p, 1)
	}
	writeSegment(t, filepath.Join(stream, formatFileTime(t0.Add(time.Hour))+".mp4"), 1)
	if _, err := idx.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	row := rowsOf(t, idx)[0]
	if _, err := idx.RemoveFile(row, os.Remove); err != nil {
		t.Fatal(err)
	}
	if err := idx.Delete(ctx, row.Camera, row.Stream, row.Start); err != nil {
		t.Fatal(err)
	}
	for _, p := range copies {
		if exists(p) {
			t.Errorf("%s is left", p)
		}
	}
	if rep, err := idx.Refresh(ctx, root); err != nil || rep.Added != 0 {
		t.Fatalf("Refresh = %+v, %v; want nothing back", rep, err)
	}
	if n, _ := idx.Strays(); n != 0 {
		t.Fatalf("Strays = %d after the deletion", n)
	}
}

// A file whose time is in the future (the clock stepped back since it was
// written) says nothing about when that was: it waits until it was seen
// unchanged for the WritingWindow, then it is filed, and filing does not keep
// coming back for it.
func TestAFileFromTheFutureIsFiled(t *testing.T) {
	ctx := context.Background()
	idx := newIndex(t)
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	future := filepath.Join(stream, formatFileTime(t0)+".mp4")
	justAhead := filepath.Join(stream, formatFileTime(t0.Add(time.Minute))+".mp4")
	writeSegment(t, future, 1)
	writeSegment(t, justAhead, 1)
	writeSegment(t, filepath.Join(stream, formatFileTime(t0.Add(time.Hour))+".mp4"), 1)
	for path, by := range map[string]time.Duration{future: 24 * time.Hour, justAhead: 30 * time.Second} {
		at := time.Now().Add(by)
		_ = os.Chtimes(path, at, at)
	}
	for _, want := range []struct{ moved, left int }{{0, 2}, {2, 0}} {
		if _, err := idx.Reconcile(ctx, root); err != nil {
			t.Fatal(err)
		}
		if n, left, err := idx.file(ctx); n != want.moved || left != want.left || err != nil {
			t.Fatalf("file = %d moved, %d left, %v; want %+v", n, left, err, want)
		}
		tick(idx, WritingWindow)
	}
}

// The sealer's hourly full read falls half an hour after Refresh's, so
// the two never walk the whole tree in the same minute.
func TestTheHourlyPassesFallHalfAnHourApart(t *testing.T) {
	ctx := context.Background()
	dirs := &countingDirs{read: map[string]int{}}
	idx := newIndex(t)
	idx.readDir = dirs.readDir
	start := time.Now()
	clock := start
	idx.now = func() time.Time { return clock }
	root := t.TempDir()
	thirtyDays(t, root)
	watched(t, idx, root)
	key := newKey(t)
	at := func(d time.Duration) (refresh, seal int) {
		t.Helper()
		clock = start.Add(d)
		dirs.days()
		if _, err := idx.Refresh(ctx, root); err != nil {
			t.Fatal(err)
		}
		refresh = len(dirs.days())
		if _, err := sealTwice(ctx, idx, root, key.Recipient()); err != nil {
			t.Fatal(err)
		}
		return refresh, len(dirs.days())
	}
	at(0) // both read everything; sealing changes every day
	ago := time.Now().Add(-time.Hour)
	for _, stream := range []string{"main", "sub"} {
		days, _ := os.ReadDir(filepath.Join(root, "cam_a", stream))
		for _, d := range days {
			if d.IsDir() {
				_ = os.Chtimes(filepath.Join(root, "cam_a", stream, d.Name()), ago, ago)
			}
		}
	}
	at(time.Minute) // both read the changed days again
	for _, tc := range []struct {
		at            time.Duration
		refresh, seal int
	}{{2 * time.Minute, 0, 0}, {31 * time.Minute, 0, 60}, {61 * time.Minute, 60, 0}, {91 * time.Minute, 0, 60}} {
		if r, s := at(tc.at); r != tc.refresh || s != tc.seal {
			t.Errorf("at %v: Refresh read %d days, Seal %d; want %d, %d", tc.at, r, s, tc.refresh, tc.seal)
		}
	}
}
