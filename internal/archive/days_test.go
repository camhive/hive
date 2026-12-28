package archive

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/camhive/hive/internal/store"
)

// The archive keeps a directory per day (ADR-0009 addendum, #173).

func newIndex(t testing.TB, opts ...Option) *Index {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return NewIndex(s, opts...)
}

var berlin = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		panic(err)
	}
	return loc
}()

// localName is the file name the engine gives a segment starting at t in
// the hive's zone loc: local time with its UTC offset.
func localName(t time.Time, loc *time.Location) string {
	l := t.In(loc)
	return l.Format("2006-01-02_15-04-05") + "-000000_" + l.Format("-0700") + ".mp4"
}

// writeSegment writes a readable segment of seconds at path, closed an
// hour ago.
func writeSegment(t *testing.T, path string, seconds int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, segmentBytes(t, nil, seconds), 0o600); err != nil {
		t.Fatal(err)
	}
	ago := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, ago, ago); err != nil {
		t.Fatal(err)
	}
}

func rowsOf(t *testing.T, idx *Index) []Segment {
	t.Helper()
	all, err := idx.All(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// counting is an archive opener that counts the files it opened.
type counting struct {
	mu sync.Mutex
	n  int
}

func (c *counting) open(seg Segment) (SegmentFile, error) {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	return OpenPlain(seg)
}

func (c *counting) opened() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

func TestParsePathTakesTheStreamAndTheDayShape(t *testing.T) {
	root := filepath.Join("/", "archive")
	name := "2026-11-10_00-30-00-000000_+0100.mp4"
	want := time.Date(2026, 11, 9, 23, 30, 0, 0, time.UTC)
	for _, p := range []string{
		filepath.Join(root, "cam_a", "main", name),
		filepath.Join(root, "cam_a", "main", "2026-11-10", name),
		filepath.Join(root, "cam_a", "main", "2026-11-05", name), // the wrong day: the name decides
		filepath.Join(root, "cam_a", "main", "2026-11-10", name+SealedExt),
	} {
		seg, ok := ParsePath(root, p)
		if !ok || seg.Camera != "cam_a" || seg.Stream != "main" || !seg.Start.Equal(want) || seg.Path != p {
			t.Errorf("%s: %+v, %v", p, seg, ok)
		}
	}
	for _, bad := range []string{
		filepath.Join(root, "cam_a", "main", "old", name),
		filepath.Join(root, "cam_a", "main", "2026-11-10", "x", name),
		filepath.Join(root, "cam_a", "main", "2026-11-10", "notes.txt"),
	} {
		if _, ok := ParsePath(root, bad); ok {
			t.Errorf("%s must not parse", bad)
		}
	}
}

// An upgraded hive moves its flat archive into day directories: renames
// only, the rows follow without a file being read again, and the
// timeline is what it was. The day is the date in the file name, the
// hive's local date, also where it differs from the UTC date.
func TestFilingMovesAFlatArchiveIntoItsDaysWithoutReadingIt(t *testing.T) {
	ctx := context.Background()
	c := &counting{}
	idx := newIndex(t, WithOpener(c.open))
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	first := time.Date(2026, 11, 9, 22, 40, 0, 0, time.UTC) // 23:40 in Berlin
	names := make([]string, 0, 4)
	for k := range 4 { // 23:40, 23:50, 00:00 and 00:10 in Berlin, the last still written
		names = append(names, localName(first.Add(time.Duration(k)*10*time.Minute), berlin))
		writeSegment(t, filepath.Join(stream, names[k]), 2)
	}
	watched(t, idx, root)
	if _, err := idx.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	before := rowsOf(t, idx)
	read := c.opened()

	n, err := idx.File(ctx)
	if err != nil || n != 3 {
		t.Fatalf("File = %d, %v; want 3 segments filed", n, err)
	}
	for path, want := range map[string]bool{
		filepath.Join(stream, "2026-11-09", names[0]): true,
		filepath.Join(stream, "2026-11-09", names[1]): true,
		filepath.Join(stream, "2026-11-10", names[2]): true, // 23:00 UTC, the 10th in Berlin
		filepath.Join(stream, names[3]):               true, // the engine's newest stays
		filepath.Join(stream, names[0]):               false,
	} {
		if exists(path) != want {
			t.Errorf("%s exists = %v, want %v", path, !want, want)
		}
	}
	after := rowsOf(t, idx)
	if len(after) != len(before) {
		t.Fatalf("rows %d, want %d", len(after), len(before))
	}
	for k := range before {
		b, a := before[k], after[k]
		if k < 3 && a.Path != placed(b) || k == 3 && a.Path != b.Path {
			t.Errorf("row %d path %s", k, a.Path)
		}
		a.Path, b.Path = "", ""
		if a.Duration != b.Duration || a.Bytes != b.Bytes || a.Complete != b.Complete || a.Analysis != b.Analysis {
			t.Errorf("row %d changed: %+v, was %+v", k, a, b)
		}
	}
	rep, err := idx.Reconcile(ctx, root)
	if err != nil || rep.Added+rep.Removed+rep.Updated != 0 {
		t.Fatalf("reconcile after filing = %+v, %v", rep, err)
	}
	if got := c.opened() - read; got != 0 {
		t.Fatalf("%d files read after filing, want none", got)
	}
	if n, err := idx.File(ctx); n != 0 || err != nil {
		t.Fatalf("filing again = %d, %v; want nothing", n, err)
	}
}

// A segment left in the stream directory, or placed by hand in another
// day's directory, is indexed from its name and filed where it belongs.
func TestAMixedTreeIsIndexedFromTheNamesAndFiledByThem(t *testing.T) {
	ctx := context.Background()
	idx := newIndex(t)
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	at := func(h int) time.Time { return time.Date(2026, 11, 9, h, 0, 0, 0, time.UTC) }
	paths := []string{
		filepath.Join(stream, formatFileTime(at(8))+".mp4"),                // flat
		filepath.Join(stream, "2026-11-09", formatFileTime(at(9))+".mp4"),  // in place
		filepath.Join(stream, "2026-11-05", formatFileTime(at(10))+".mp4"), // the wrong day
		filepath.Join(stream, formatFileTime(at(11))+".mp4"),               // the newest
	}
	for _, p := range paths {
		writeSegment(t, p, 1)
	}
	watched(t, idx, root)
	if rep, err := idx.Reconcile(ctx, root); err != nil || rep.Added != 4 {
		t.Fatalf("Reconcile = %+v, %v", rep, err)
	}
	for k, seg := range rowsOf(t, idx) {
		if !seg.Start.Equal(at(8+k)) || seg.Path != paths[k] {
			t.Errorf("row %d = %v %s", k, seg.Start, seg.Path)
		}
	}
	if n, err := idx.File(ctx); n != 2 || err != nil {
		t.Fatalf("File = %d, %v; want the flat one and the misplaced one", n, err)
	}
	if !exists(filepath.Join(stream, "2026-11-09", formatFileTime(at(10))+".mp4")) {
		t.Fatal("the misplaced segment is not in its day")
	}
	if rep, err := idx.Reconcile(ctx, root); err != nil || rep.Added+rep.Removed != 0 {
		t.Fatalf("Reconcile after filing = %+v, %v", rep, err)
	}
}

// A power cut between a rename and the row's update: the next reconcile
// points the row at the file without reading it, and the next filing
// pass moves what is left.
func TestAnInterruptedFilingIsFinishedByTheNextPass(t *testing.T) {
	ctx := context.Background()
	c := &counting{}
	idx := newIndex(t, WithOpener(c.open))
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	names := make([]string, 0, 4)
	for k := range 4 {
		names = append(names, formatFileTime(t0.Add(time.Duration(k)*10*time.Minute))+".mp4")
		writeSegment(t, filepath.Join(stream, names[k]), 1)
	}
	watched(t, idx, root)
	if _, err := idx.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	day := filepath.Join(stream, "2026-11-09")
	_ = os.MkdirAll(day, 0o750)
	if err := os.Rename(filepath.Join(stream, names[0]), filepath.Join(day, names[0])); err != nil {
		t.Fatal(err)
	}
	read := c.opened()

	rep, err := idx.Reconcile(ctx, root)
	if err != nil || rep.Added != 0 || rep.Removed != 0 {
		t.Fatalf("Reconcile = %+v, %v; want the row kept", rep, err)
	}
	if got := rowsOf(t, idx)[0]; got.Path != filepath.Join(day, names[0]) || got.Duration != time.Second {
		t.Fatalf("row = %+v", got)
	}
	if got := c.opened() - read; got != 0 {
		t.Fatalf("%d files read, want none", got)
	}
	if n, err := idx.File(ctx); n != 2 || err != nil {
		t.Fatalf("File = %d, %v; want the two left", n, err)
	}
}

// Filing never replaces a file: when the day directory already holds a
// file of the same name, both stay.
func TestFilingNeverReplacesAFile(t *testing.T) {
	ctx := context.Background()
	idx := newIndex(t)
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	name := formatFileTime(t0) + ".mp4"
	flat, day := filepath.Join(stream, name), filepath.Join(stream, "2026-11-09", name)
	writeSegment(t, flat, 1)
	writeSegment(t, filepath.Join(stream, formatFileTime(t0.Add(time.Hour))+".mp4"), 1)
	if _, err := idx.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	// A copy appears in the day after the rows were read (by hand).
	writeSegment(t, day, 2)
	want, _ := os.ReadFile(day)
	if n, err := idx.File(ctx); n != 0 || err != nil {
		t.Fatalf("File = %d, %v; want nothing moved", n, err)
	}
	if got, _ := os.ReadFile(day); !exists(flat) || !bytes.Equal(got, want) {
		t.Fatal("the copy in the day was replaced")
	}
	// The next reconcile takes the copy in its day; the other one stays.
	if _, err := idx.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	if got := rowsOf(t, idx)[0]; got.Path != day || got.Duration != 2*time.Second {
		t.Fatalf("row = %+v; want the one in its day", got)
	}
}

// A sealed segment whose plain leftover still lies beside it (a crash
// while sealing) waits until the sealer has removed the leftover.
func TestFilingWaitsForTheSealersLeftover(t *testing.T) {
	ctx := context.Background()
	idx := newIndex(t)
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	plain := filepath.Join(stream, formatFileTime(t0)+".mp4")
	writeSegment(t, plain, 1)
	writeSegment(t, plain+SealedExt, 1) // stands in for the sealed file
	writeSegment(t, filepath.Join(stream, formatFileTime(t0.Add(time.Hour))+".mp4"), 1)
	if _, err := idx.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	if n, err := idx.File(ctx); n != 0 || err != nil {
		t.Fatalf("File = %d, %v; want nothing while the leftover is there", n, err)
	}
	_ = os.Remove(plain)
	if n, err := idx.File(ctx); n != 1 || err != nil {
		t.Fatalf("File = %d, %v; want the sealed one filed", n, err)
	}
	if !exists(filepath.Join(stream, "2026-11-09", filepath.Base(plain)+SealedExt)) {
		t.Fatal("the sealed segment is not in its day")
	}
}

// Run files nothing until it has run for its wait: a version the
// updater rolls back within its health check finds the archive as the
// previous version knew it.
func TestRunFilesOnlyAfterItsWait(t *testing.T) {
	ctx := context.Background()
	idx := newIndex(t, WithFiling(15*time.Minute))
	clock := time.Now()
	idx.now = func() time.Time { return clock }
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	old := filepath.Join(stream, formatFileTime(t0)+".mp4")
	writeSegment(t, old, 1)
	writeSegment(t, filepath.Join(stream, formatFileTime(t0.Add(time.Hour))+".mp4"), 1)
	filed := filepath.Join(stream, "2026-11-09", filepath.Base(old))
	watched(t, idx, root)
	began := clock
	clock = began.Add(15*time.Minute - time.Second)
	idx.pass(ctx, root, began)
	if exists(filed) || len(rowsOf(t, idx)) != 2 {
		t.Fatal("filed before the wait, or not reconciled")
	}
	clock = began.Add(15 * time.Minute)
	idx.pass(ctx, root, began)
	if !exists(filed) {
		t.Fatal("not filed after the wait")
	}
}

// Run reconciles at once, not after its first interval, and stops with
// its context.
func TestRunReconcilesAtOnceAndStops(t *testing.T) {
	idx := newIndex(t)
	root := t.TempDir()
	writeSegment(t, filepath.Join(root, "cam_a", "main", formatFileTime(t0)+".mp4"), 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { idx.Run(ctx, root, time.Hour); close(done) }()
	for deadline := time.Now().Add(10 * time.Second); len(rowsOf(t, idx)) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("Run did not reconcile")
		}
	}
	cancel()
	<-done
}

// The recording watchdog's newest segment is still the engine's: filing
// never moves the newest segment of a stream.
func TestNewestAfterFiling(t *testing.T) {
	ctx := context.Background()
	idx := newIndex(t)
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	for k := range 3 {
		writeSegment(t, filepath.Join(stream, formatFileTime(t0.Add(time.Duration(k)*time.Hour))+".mp4"), 1)
	}
	if _, err := idx.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.File(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := Newest(root); err != nil || !got.Equal(t0.Add(2*time.Hour)) {
		t.Fatalf("Newest = %v, %v", got, err)
	}
}

// countingDirs counts which directories a reconcile read.
type countingDirs struct {
	mu   sync.Mutex
	read map[string]int
}

func (c *countingDirs) readDir(dir string) ([]fs.DirEntry, error) {
	c.mu.Lock()
	c.read[dir]++
	c.mu.Unlock()
	return os.ReadDir(dir)
}

// days lists the day directories read since the last call.
func (c *countingDirs) days() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for dir := range c.read {
		if isDay(filepath.Base(dir)) {
			out = append(out, dir)
		}
	}
	sort.Strings(out)
	c.read = map[string]int{}
	return out
}

// thirtyDays writes 30 days of two streams, three segments a day in
// their day directories, and the live segment of each stream; every day
// directory was last changed an hour ago.
func thirtyDays(t *testing.T, root string) (live string) {
	t.Helper()
	ago := time.Now().Add(-time.Hour)
	for _, stream := range []string{"main", "sub"} {
		dir := filepath.Join(root, "cam_a", stream)
		for d := range 30 {
			day := t0.AddDate(0, 0, d)
			for k := range 3 {
				writeSegment(t, filepath.Join(dir, day.Format("2006-01-02"), formatFileTime(day.Add(time.Duration(k)*time.Hour))+".mp4"), 1)
			}
			if err := os.Chtimes(filepath.Join(dir, day.Format("2006-01-02")), ago, ago); err != nil {
				t.Fatal(err)
			}
		}
		live = filepath.Join(dir, formatFileTime(t0.AddDate(0, 0, 30))+".mp4")
		writeSegment(t, live, 1)
	}
	return live
}

// Acceptance of #173: the minute's reconcile of a 30-day archive, the
// live segment growing, reads no old day.
func TestRefreshReadsOnlyTheDaysThatChanged(t *testing.T) {
	ctx := context.Background()
	dirs := &countingDirs{read: map[string]int{}}
	idx := newIndex(t)
	idx.readDir = dirs.readDir
	root := t.TempDir()
	live := thirtyDays(t, root)
	watched(t, idx, root)
	if rep, err := idx.Reconcile(ctx, root); err != nil || rep.Added != 182 {
		t.Fatalf("Reconcile = %+v, %v", rep, err)
	}
	if got := dirs.days(); len(got) != 60 {
		t.Fatalf("the full reconcile read %d days, want 60", len(got))
	}

	writeSegment(t, live, 3) // the engine wrote on
	rep, err := idx.Refresh(ctx, root)
	if err != nil || rep.Updated != 1 || rep.Added+rep.Removed != 0 { // the live segment that did not grow is not read again
		t.Fatalf("Refresh = %+v, %v; want the live segment updated", rep, err)
	}
	if got := dirs.days(); len(got) != 0 {
		t.Fatalf("Refresh read %v, want no day", got)
	}

	// A file copied into an old day by hand changes that day only.
	day := filepath.Join(root, "cam_a", "main", "2026-11-12")
	writeSegment(t, filepath.Join(day, formatFileTime(time.Date(2026, 11, 12, 20, 0, 0, 0, time.UTC))+".mp4"), 1)
	watched(t, idx, root)
	later := time.Now().Add(-30 * time.Minute)
	_ = os.Chtimes(day, later, later)
	if rep, err := idx.Refresh(ctx, root); err != nil || rep.Added != 1 {
		t.Fatalf("Refresh = %+v, %v; want the copied segment", rep, err)
	}
	if got := dirs.days(); len(got) != 1 || got[0] != day {
		t.Fatalf("Refresh read %v, want only %s", got, day)
	}
	if _, err := idx.Refresh(ctx, root); err != nil {
		t.Fatal(err)
	}
	if got := dirs.days(); len(got) != 0 {
		t.Fatalf("Refresh read %v again", got)
	}

	// Gone by hand: a whole day removed is noticed without reading it.
	if err := os.RemoveAll(filepath.Join(root, "cam_a", "sub", "2026-11-20")); err != nil {
		t.Fatal(err)
	}
	if rep, err := idx.Refresh(ctx, root); err != nil || rep.Removed != 3 {
		t.Fatalf("Refresh = %+v, %v; want the day's three rows removed", rep, err)
	}
}

// A directory changed within the file system's timestamp granularity of
// its reading is read again next time (FAT keeps 2 seconds).
func TestADayChangedAsItIsReadIsReadAgain(t *testing.T) {
	ctx := context.Background()
	dirs := &countingDirs{read: map[string]int{}}
	idx := newIndex(t)
	idx.readDir = dirs.readDir
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	writeSegment(t, filepath.Join(stream, "2026-11-09", formatFileTime(t0)+".mp4"), 1) // the day changed just now
	writeSegment(t, filepath.Join(stream, formatFileTime(t0.Add(time.Hour))+".mp4"), 1)
	watched(t, idx, root)
	if _, err := idx.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	dirs.days()
	if _, err := idx.Refresh(ctx, root); err != nil {
		t.Fatal(err)
	}
	if got := dirs.days(); len(got) != 1 {
		t.Fatalf("Refresh read %v, want the recent day again", got)
	}
}

// A day holding a segment the current reading has not filled (unreadable,
// or sealed while the archive is locked) is read again every minute, as
// before.
func TestADayWithAnUnfilledSegmentIsReadAgain(t *testing.T) {
	ctx := context.Background()
	dirs := &countingDirs{read: map[string]int{}}
	idx := newIndex(t)
	idx.readDir = dirs.readDir
	root := t.TempDir()
	live := thirtyDays(t, root)
	broken := filepath.Join(root, "cam_a", "main", "2026-11-15", formatFileTime(time.Date(2026, 11, 15, 22, 0, 0, 0, time.UTC))+".mp4")
	if err := os.WriteFile(broken, []byte("not an mp4"), 0o600); err != nil {
		t.Fatal(err)
	}
	ago := time.Now().Add(-time.Hour)
	_ = os.Chtimes(filepath.Dir(broken), ago, ago)
	_ = live
	watched(t, idx, root)
	if _, err := idx.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	dirs.days()
	if _, err := idx.Refresh(ctx, root); err != nil {
		t.Fatal(err)
	}
	if got := dirs.days(); len(got) != 1 || got[0] != filepath.Dir(broken) {
		t.Fatalf("Refresh read %v, want the day with the unfilled segment", got)
	}
}

// #172's rules hold in the minute's reconcile: a missing root, or one
// without a single segment while the index has rows, fails and keeps
// every row.
func TestRefreshKeepsTheIndexWhenTheRootIsGoneOrEmpty(t *testing.T) {
	ctx := context.Background()
	idx := newIndex(t)
	root := filepath.Join(t.TempDir(), "archive")
	thirtyDays(t, root)
	if _, err := idx.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Refresh(ctx, root); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "cam_a")); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Refresh(ctx, root); !errors.Is(err, ErrRootMissing) {
		t.Fatalf("empty root: err = %v", err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Refresh(ctx, root); !errors.Is(err, ErrRootMissing) {
		t.Fatalf("missing root: err = %v", err)
	}
	if got := len(rowsOf(t, idx)); got != 182 {
		t.Fatalf("%d rows left, want 182", got)
	}
}

// Playback lists the stream directory and the days around the span: a
// span across filed and unfiled segments plays whole, and so does one
// whose segment was filed between listing and opening it.
func TestSpansReadFiledSegments(t *testing.T) {
	root := t.TempDir()
	for k := range 3 {
		putSegment(t, root, t0.Add(time.Duration(k)*4*time.Second), segmentBytes(t, nil, 4))
	}
	stream := filepath.Join(root, "cam_1", "main")
	name := formatFileTime(t0) + ".mp4"
	_ = os.MkdirAll(filepath.Join(stream, "2026-11-09"), 0o750)
	if err := os.Rename(filepath.Join(stream, name), filepath.Join(stream, "2026-11-09", name)); err != nil {
		t.Fatal(err)
	}
	if got := spanLength(t, root, t0, 12*time.Second); got != 12*time.Second {
		t.Fatalf("span = %v, want 12s", got)
	}

	// The second segment is filed after the reader listed it.
	second := filepath.Join(stream, formatFileTime(t0.Add(4*time.Second))+".mp4")
	fileFirst := func(seg Segment) (SegmentFile, error) {
		if seg.Path == second && exists(second) {
			if err := os.Rename(second, placed(seg)); err != nil {
				return nil, err
			}
		}
		return OpenPlain(seg)
	}
	if got := spanLengthWith(t, root, fileFirst, t0, 12*time.Second); got != 12*time.Second {
		t.Fatalf("span = %v, want 12s", got)
	}
}

// A day far from the span is not read for it.
func TestSpansReadOnlyTheDaysAroundThem(t *testing.T) {
	root := t.TempDir()
	putSegment(t, root, t0, segmentBytes(t, nil, 4))
	stream := filepath.Join(root, "cam_1", "main")
	far := filepath.Join(stream, "2026-10-01")
	if err := os.MkdirAll(far, 0o000); err != nil { // reading it would fail
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(far, 0o750) })
	if got := spanLength(t, root, t0, 4*time.Second); got != 4*time.Second {
		t.Fatalf("span = %v", got)
	}
}

// Archive encryption switched on over a filed archive seals the segments
// in their day directories, and the rows follow.
func TestSealingWorksInTheDayDirectories(t *testing.T) {
	ctx := context.Background()
	idx := newIndex(t)
	root := t.TempDir()
	stream := filepath.Join(root, "cam_a", "main")
	for k := range 3 {
		writeSegment(t, filepath.Join(stream, formatFileTime(t0.Add(time.Duration(k)*time.Hour))+".mp4"), 1)
	}
	watched(t, idx, root)
	if _, err := idx.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	if n, err := idx.File(ctx); n != 2 || err != nil {
		t.Fatalf("File = %d, %v", n, err)
	}
	key := newKey(t)
	if n, err := sealTwice(ctx, idx, root, key.Recipient()); n != 3 || err != nil {
		t.Fatalf("Seal = %d, %v; want all three", n, err)
	}
	rows := rowsOf(t, idx)
	for k, want := range []string{
		filepath.Join(stream, "2026-11-09", formatFileTime(t0)+".mp4"+SealedExt),
		filepath.Join(stream, "2026-11-09", formatFileTime(t0.Add(time.Hour))+".mp4"+SealedExt),
		filepath.Join(stream, formatFileTime(t0.Add(2*time.Hour))+".mp4"+SealedExt),
	} {
		if rows[k].Path != want || !exists(want) {
			t.Errorf("row %d = %s, want %s", k, rows[k].Path, want)
		}
	}
	// The sealed newest is filed once a newer one comes.
	writeSegment(t, filepath.Join(stream, formatFileTime(t0.Add(3*time.Hour))+".mp4"), 1)
	if _, err := idx.Refresh(ctx, root); err != nil {
		t.Fatal(err)
	}
	if n, err := idx.File(ctx); n != 1 || err != nil {
		t.Fatalf("File = %d, %v", n, err)
	}
}

// The sealer (every 10 seconds while archive encryption is on) reads a
// day directory again only when it changed since it held no plain
// segment.
func TestSealingReadsOnlyTheDaysThatChanged(t *testing.T) {
	ctx := context.Background()
	dirs := &countingDirs{read: map[string]int{}}
	idx := newIndex(t)
	idx.readDir = dirs.readDir
	root := t.TempDir()
	thirtyDays(t, root)
	watched(t, idx, root)
	key := newKey(t)
	if n, err := sealTwice(ctx, idx, root, key.Recipient()); err != nil || n != 182 {
		t.Fatalf("Seal = %d, %v", n, err)
	}
	ago := time.Now().Add(-time.Hour)
	for _, stream := range []string{"main", "sub"} {
		days, _ := os.ReadDir(filepath.Join(root, "cam_a", stream))
		for _, d := range days {
			if d.IsDir() {
				_ = os.Chtimes(filepath.Join(root, "cam_a", stream, d.Name()), ago, ago)
			}
		}
	}
	if _, err := sealTwice(ctx, idx, root, key.Recipient()); err != nil {
		t.Fatal(err)
	}
	dirs.days()
	if n, err := sealTwice(ctx, idx, root, key.Recipient()); err != nil || n != 0 {
		t.Fatalf("Seal = %d, %v", n, err)
	}
	if got := dirs.days(); len(got) != 0 {
		t.Fatalf("Seal read %v, want no day", got)
	}

	// A plain segment copied into an old day is sealed there.
	day := filepath.Join(root, "cam_a", "main", "2026-11-12")
	writeSegment(t, filepath.Join(day, formatFileTime(time.Date(2026, 11, 12, 20, 0, 0, 0, time.UTC))+".mp4"), 1)
	_ = os.Chtimes(day, ago.Add(time.Minute), ago.Add(time.Minute))
	watched(t, idx, root)
	if n, err := sealTwice(ctx, idx, root, key.Recipient()); err != nil || n != 1 {
		t.Fatalf("Seal = %d, %v; want the copied segment", n, err)
	}
	if got := dirs.days(); len(got) != 1 || got[0] != day {
		t.Fatalf("Seal read %v, want only %s", got, day)
	}
}
