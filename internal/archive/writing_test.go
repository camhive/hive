package archive

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/camhive/hive/internal/store"
)

// Whether the engine still writes a file (#278).

// engine writes a stream as MediaMTX does, a second at a time: it holds its
// file open, names it by the wall clock and begins the next after 2 minutes.
// The wall clock is off from the hive's by step; the hive's is right in the
// end, so a clock that steps back is one that was ahead before.
type engine struct {
	stream string
	data   []byte
	step   time.Duration
	frozen bool // the file system does not move the time of an open file

	f       *os.File
	path    string
	begun   time.Time
	sec     int
	written map[string]int64     // bytes, by path in the stream directory
	closed  map[string]time.Time // when each was closed
}

func (e *engine) write(t *testing.T, now time.Time) {
	t.Helper()
	if e.f != nil && e.sec == 120 {
		e.close(t, now)
	}
	if e.f == nil {
		e.begun, e.sec = now, 0
		e.path = filepath.Join(e.stream, formatFileTime(now.Add(e.step))+".mp4")
		f, err := os.OpenFile(e.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		e.f = f
	}
	part := e.data[e.sec*len(e.data)/120 : (e.sec+1)*len(e.data)/120]
	e.sec++
	if _, err := e.f.Write(part); err != nil {
		t.Fatal(err)
	}
	e.written[e.path] += int64(len(part))
	at := now
	if e.frozen {
		at = e.begun
	}
	if !e.gone(t) {
		if err := os.Chtimes(e.path, at.Add(e.step), at.Add(e.step)); err != nil {
			t.Fatal(err)
		}
	}
}

// gone says whether the file the engine writes is no longer in its place.
func (e *engine) gone(t *testing.T) bool {
	t.Helper()
	mine, err := e.f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	there, err := os.Stat(e.path)
	return err != nil || !os.SameFile(mine, there)
}

func (e *engine) close(t *testing.T, now time.Time) {
	t.Helper()
	if err := e.f.Close(); err != nil {
		t.Fatal(err)
	}
	e.closed[e.path], e.f = now, nil
}

// The engine records for ten minutes while the hive indexes, files and seals
// as it does; the clock steps, file times stand still, the hive starts again.
// The file being written stays in its place with all that was written, and
// every closed one is sealed whole, within 20 seconds, also while a file
// named ahead stays for ever.
func TestNoFootageIsLostWhateverTheClockDoes(t *testing.T) {
	const s = time.Second
	steps := map[string][]struct{ at, off time.Duration }{ // from at on the engine's clock is off by off
		"a right clock":                     nil,
		"a minute back":                     {{0, time.Minute}, {70 * s, 0}},
		"an hour back":                      {{0, time.Hour}, {70 * s, 0}},
		"an hour back as a segment begins":  {{0, time.Hour}, {120 * s, 0}},
		"an hour forward":                   {{0, -time.Hour}, {70 * s, 0}},
		"forward, and corrected back later": {{0, 0}, {70 * s, time.Hour}, {290 * s, 0}},
		"years behind":                      {{0, -20000 * time.Hour}, {290 * s, 0}},
	}
	for name, clock := range steps {
		for _, frozen := range []bool{false, true} {
			for _, restart := range []string{"none", "of both", "of the hive alone"} { // alone: its engine outlives it, and pauses
				t.Run(fmt.Sprintf("%s, times stand still %v, restart %s", name, frozen, restart), func(t *testing.T) {
					t.Parallel()
					ctx, root, keys := context.Background(), t.TempDir(), &lockable{key: newKey(t)}
					begin := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
					now := begin
					st := openStore(t)
					hive := func() *Index {
						return NewIndex(st, WithOpener(keys.open), WithClock(func() time.Time { return now }))
					}
					idx := hive()
					e := &engine{stream: filepath.Join(root, "cam_1", "main"), data: segmentBytes(t, nil, 120), frozen: frozen, written: map[string]int64{}, closed: map[string]time.Time{}}
					if err := os.MkdirAll(e.stream, 0o750); err != nil {
						t.Fatal(err)
					}
					for sec := range 600 {
						now = begin.Add(time.Duration(sec) * s)
						for _, c := range clock {
							if now.Sub(begin) >= c.at {
								e.step = c.off
							}
						}
						if sec == 333 && restart != "none" {
							idx = hive()
							if restart == "of both" {
								e.close(t, now)
							}
						}
						if restart != "of the hive alone" || sec < 335 || sec > 355 {
							e.write(t, now)
						}
						if sec%10 == 3 {
							if _, err := idx.Seal(ctx, root, keys.key.Recipient()); err != nil {
								t.Fatal(err)
							}
						}
						if sec%60 == 7 {
							if _, err := idx.Refresh(ctx, root); err != nil {
								t.Fatal(err)
							}
							if _, err := idx.File(ctx); err != nil {
								t.Fatal(err)
							}
						}
						if e.gone(t) {
							t.Fatalf("after %d s the file being written, %s, is not in its place", sec, filepath.Base(e.path))
						}
						for p, at := range e.closed {
							if now.Sub(at) > 20*s {
								assertSealedWhole(t, keys.key, p, e.written[p])
							}
						}
					}
					if len(e.closed) < 4 {
						t.Fatalf("only %d files closed", len(e.closed))
					}
				})
			}
		}
	}
}

// assertSealedWhole checks that the segment written at path is sealed there
// or in its day, holds all that was written, and has no plain copy left.
func assertSealedWhole(t *testing.T, key *age.X25519Identity, path string, bytes int64) {
	t.Helper()
	for _, p := range copiesOf(Segment{Stream: "main", Path: path}) {
		if !exists(p) {
			continue
		}
		if !IsSealed(p) {
			t.Fatalf("%s is still plain", p)
		}
		f, err := OpenSealed(p, key)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		if f.Size() != bytes {
			t.Fatalf("%s holds %d bytes of %d", p, f.Size(), bytes)
		}
		return
	}
	t.Fatalf("%s is gone", path)
}

// The bound where nothing else of the stream is written: the last file of a
// recording that stopped is sealed 2 minutes after it was first seen as it
// is, by the next pass, whatever its time says and whatever is named ahead.
func TestTheLastFileOfAStreamIsSealedWithinTheWindow(t *testing.T) {
	now := time.Now()
	for name, modified := range map[string]time.Time{
		"written a moment ago":     now,
		"a time in the future":     now.Add(time.Hour),
		"written a long while ago": now.Add(-time.Hour),
	} {
		t.Run(name, func(t *testing.T) {
			root, key := t.TempDir(), newKey(t)
			last := segPath(root, now)
			writeSegment(t, last, 2)
			if err := os.Chtimes(last, modified, modified); err != nil {
				t.Fatal(err)
			}
			idx := newIndex(t, WithClock(func() time.Time { return now }))
			took := time.Duration(0)
			for !exists(last + SealedExt) {
				if took > WritingWindow {
					t.Fatalf("plain after %v", took)
				}
				if _, err := idx.Seal(context.Background(), root, key.Recipient()); err != nil {
					t.Fatal(err)
				}
				tick(idx, 10*time.Second)
				took += 10 * time.Second
			}
			if took < settleTime {
				t.Fatalf("sealed after one look")
			}
		})
	}
}

// The engine writes on between the sealer's look and the seal: the seal goes,
// the file stays, and later passes seal all of it.
func TestAFileWrittenOnWhileItIsSealedStays(t *testing.T) {
	ctx, root, key := context.Background(), t.TempDir(), newKey(t)
	live := segPath(root, t0)
	writeSegment(t, live, 2)
	var log strings.Builder
	idx := newIndex(t, WithLogger(slog.New(slog.NewTextHandler(&log, nil))))
	watched(t, idx, root)
	idx.sealedDuring = func() { appendTo(t, live, []byte("more footage")) }
	if n, err := sealTwice(ctx, idx, root, key.Recipient()); n != 0 || err != nil || !strings.Contains(log.String(), "written on") {
		t.Fatalf("Seal = %d, %v; want it left, no error, and a line in the log:\n%s", n, err, log.String())
	}
	assertFiles(t, filepath.Dir(live), []string{filepath.Base(live)})
	st, _ := os.Stat(live)
	idx.sealedDuring = func() {}
	tick(idx, 10*time.Second)
	if n, err := sealTwice(ctx, idx, root, key.Recipient()); n != 0 || err != nil {
		t.Fatalf("Seal = %d, %v; want it left until it is closed", n, err)
	}
	tick(idx, WritingWindow)
	if n, err := sealTwice(ctx, idx, root, key.Recipient()); n != 1 || err != nil {
		t.Fatalf("Seal = %d, %v", n, err)
	}
	assertSealedWhole(t, key, live, st.Size())
}

// Where an open file cannot be removed (Windows), a hive up to v0.1.13 left
// the whole recording beside the seal of its first seconds: it is sealed
// anew, not taken for the seal's leftover.
func TestAPlainFileLargerThanItsSealIsSealedAnew(t *testing.T) {
	ctx, root, key := context.Background(), t.TempDir(), newKey(t)
	plain := segPath(root, t0)
	writeSegment(t, plain, 1)
	whole := segmentBytes(t, nil, 60)
	if _, err := SealFile(plain, key.Recipient()); err != nil {
		t.Fatal(err)
	}
	writeSegment(t, plain, 60)
	idx := newIndex(t)
	watched(t, idx, root)
	if n, err := sealTwice(ctx, idx, root, key.Recipient()); n != 1 || err != nil {
		t.Fatalf("Seal = %d, %v", n, err)
	}
	assertSealedWhole(t, key, plain, int64(len(whole)))
}

// The index does not call a file closed while it grows, and says once that
// its name is behind another one's; nothing is said while the clock is right.
func TestAFileThatGrowsUnderAFileNamedAheadIsOpenAndLoggedOnce(t *testing.T) {
	for _, ahead := range []bool{true, false} {
		var log strings.Builder
		idx := newIndex(t, WithLogger(slog.New(slog.NewTextHandler(&log, nil))))
		root, now := t.TempDir(), time.Now()
		if ahead {
			writeSegment(t, segPath(root, now.Add(time.Hour)), 2)
		}
		for k := range 6 { // a file a minute
			live := segPath(root, now.Add(time.Duration(k)*time.Minute))
			if k > 0 { // the engine's last write to the file before
				appendTo(t, segPath(root, now.Add(time.Duration(k-1)*time.Minute)), []byte("footage"))
			}
			for range 3 {
				appendTo(t, live, []byte("footage"))
				if err := os.Chtimes(live, idx.now(), idx.now()); err != nil {
					t.Fatal(err)
				}
				if _, err := idx.Refresh(context.Background(), root); err != nil {
					t.Fatal(err)
				}
				for _, r := range rowsOf(t, idx) {
					if r.Path == live && r.Complete {
						t.Fatalf("ahead %v: file %d is closed for the index while it grows", ahead, k)
					}
				}
				tick(idx, 20*time.Second)
			}
		}
		if got, want := strings.Count(log.String(), "earlier name"), map[bool]int{true: 1, false: 0}[ahead]; got != want {
			t.Fatalf("ahead %v: logged %d times, want %d:\n%s", ahead, got, want, log.String())
		}
	}
}

// What cannot be looked at may be written; what is gone or sealed is not.
func TestWritingWithoutALook(t *testing.T) {
	root, idx := t.TempDir(), newIndex(t)
	seg := Segment{Camera: "cam_1", Stream: "main", Start: t0, Path: segPath(root, t0)}
	if idx.Writing(seg) {
		t.Error("a file that is gone is being written")
	}
	writeSegment(t, seg.Path, 1)
	if !idx.Writing(seg) {
		t.Error("a file seen for the first time is known to be closed")
	}
	if tick(idx, WritingWindow); idx.Writing(seg) {
		t.Error("a file unchanged for the WritingWindow is being written")
	}
	if err := os.Rename(seg.Path, seg.Path+SealedExt); err != nil {
		t.Fatal(err)
	}
	if idx.Writing(seg) {
		t.Error("a sealed file is being written")
	}
	if os.Geteuid() == 0 {
		return // root looks everywhere
	}
	dir := filepath.Dir(seg.Path)
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o750) })
	if !idx.Writing(seg) {
		t.Error("a file that cannot be looked at is known to be closed")
	}
}

// What one look after another tells of the last write to a file.
func TestALookSaysWhenAFileWasWrittenAtTheLatest(t *testing.T) {
	now := t0.Add(time.Hour)
	const pass = 10 * time.Second
	old := sight{bytes: 5, modified: t0, since: now.Add(-pass), seen: now.Add(-pass), written: now.Add(-pass)}
	for name, c := range map[string]struct {
		before   *sight
		bytes    int64
		modified time.Time
		written  time.Time
		since    time.Time
	}{
		"first look, fresh":             {nil, 5, now, now, now},
		"first look, old":               {nil, 5, now.Add(-24 * time.Hour), now, now},
		"first look, from the future":   {nil, 5, now.Add(time.Hour), now, now},
		"unchanged":                     {&old, 5, t0, old.written, old.since},
		"only the size changed":         {&old, 6, t0, now, now},
		"only the time changed":         {&old, 5, t0.Add(1), now, now},
		"changed since the look before": {&old, 6, now.Add(-pass + 1), now.Add(-pass + 1), now},
		"changed at the look before":    {&old, 6, now.Add(-pass), now, now},
		"changed, from the future":      {&old, 6, now.Add(1), now, now},
	} {
		got := lookAgain(c.before, c.bytes, c.modified, now)
		if !got.written.Equal(c.written) || !got.since.Equal(c.since) || !got.seen.Equal(now) || got.bytes != c.bytes || !got.modified.Equal(c.modified) {
			t.Errorf("%s: %+v; want written %v, since %v", name, got, c.written, c.since)
		}
	}
}

// Only a file that gets larger is one the engine records into: one cut short
// changed, but says nothing about the others of its stream.
func TestAFileThatGetsSmallerDoesNotGrow(t *testing.T) {
	root, idx := t.TempDir(), newIndex(t)
	seg := Segment{Camera: "cam_1", Stream: "main", Path: segPath(root, t0)}
	look := func() (sight, time.Time) {
		tick(idx, 10*time.Second)
		idx.lookAt([]Segment{seg}, idx.now(), func(Segment) bool { return false })
		return idx.watch.files[seg.Path], idx.watch.last[streamKey(seg)]
	}
	appendTo(t, seg.Path, []byte("footage"))
	look()
	appendTo(t, seg.Path, []byte("footage"))
	s, grew := look()
	if !s.grown || grew.IsZero() {
		t.Fatalf("larger: %+v, the stream last grew at %v", s, grew)
	}
	if err := os.Truncate(seg.Path, 3); err != nil {
		t.Fatal(err)
	}
	if s, last := look(); s.grown || s.bytes != 3 || !last.Equal(grew) {
		t.Fatalf("smaller: %+v, the stream last grew at %v, want %v", s, last, grew)
	}
}

func TestAFileIsClosedAfterAWhileWithoutAWrite(t *testing.T) {
	s := sight{written: t0}
	for name, c := range map[string]struct {
		quiet, seen time.Duration // since the last write, since it was first seen so
		last        time.Time     // when a file of the stream last grew
		want        bool
	}{
		"alone":                        {WritingWindow - 1, time.Minute, t0, false},
		"alone, long enough":           {WritingWindow, time.Minute, t0, true},
		"alone, seen just now":         {WritingWindow, settleTime - 1, t0, false},
		"another one grew":             {time.Minute, settleTime - 1, t0.Add(1), false},
		"another one, long enough":     {settleTime, settleTime, t0.Add(1), true},
		"another one, but before this": {settleTime, settleTime, t0.Add(-1), false},
	} {
		now := t0.Add(c.quiet)
		s.since = now.Add(-c.seen)
		if got := s.closed(c.last, now); got != c.want {
			t.Errorf("%s: closed = %v", name, got)
		}
	}
}

func TestAFileIsAsItWasSeen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.mp4")
	appendTo(t, path, []byte("footage"))
	longAgo(t, path)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	seen := sight{bytes: st.Size(), modified: st.ModTime()}
	if err := seen.still(path); err != nil {
		t.Errorf("unchanged: %v", err)
	}
	for name, other := range map[string]sight{
		"size": {bytes: seen.bytes - 1, modified: seen.modified},
		"time": {bytes: seen.bytes, modified: seen.modified.Add(-time.Second)},
	} {
		if err := other.still(path); !errors.Is(err, errWrittenOn) {
			t.Errorf("another %s: %v, want errWrittenOn", name, err)
		}
	}
	if err := seen.still(path + "x"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("gone: %v", err)
	}
}

func TestARenamedFileKeepsItsLooks(t *testing.T) {
	var w watch
	w.files = map[string]sight{"a": {bytes: 1}}
	w.move("a", "b")
	w.move("c", "d") // never looked at
	if len(w.files) != 1 || w.files["b"].bytes != 1 {
		t.Fatalf("looks = %+v", w.files)
	}
}

// The file ahead is one file, also once it is sealed: it is logged once.
func TestAFileAheadIsLoggedOnce(t *testing.T) {
	var log strings.Builder
	key := newKey(t)
	ctx, root := context.Background(), t.TempDir()
	idx := newIndex(t, WithLogger(slog.New(slog.NewTextHandler(&log, nil))), WithOpener((&lockable{key: key}).open))
	live, ahead := segPath(root, t0), segPath(root, t0.Add(time.Hour))
	appendTo(t, live, segmentBytes(t, nil, 1))
	writeSegment(t, ahead, 1)
	for k := range 4 {
		if _, err := idx.Reconcile(ctx, root); err != nil {
			t.Fatal(err)
		}
		appendTo(t, live, []byte("footage"))
		tick(idx, 10*time.Second)
		if k == 0 { // the index says it first, then the sealer comes
			continue
		}
		if _, err := idx.Seal(ctx, root, key.Recipient()); err != nil {
			t.Fatal(err)
		}
		appendTo(t, live, []byte("footage"))
		tick(idx, 10*time.Second)
	}
	if !fileExists(ahead + SealedExt) {
		t.Fatal("the file ahead was not sealed")
	}
	if got := strings.Count(log.String(), "earlier name"); got != 1 {
		t.Fatalf("logged %d times:\n%s", got, log.String())
	}
}

// A closed file copied into the archive under an earlier name does not grow:
// that is no clock set back.
func TestAFileCopiedInIsNoClockSetBack(t *testing.T) {
	var log strings.Builder
	root, idx := t.TempDir(), newIndex(t, WithLogger(slog.New(slog.NewTextHandler(&log, nil))))
	writeSegment(t, segPath(root, t0.Add(time.Hour)), 1)
	for range 3 {
		if _, err := idx.Reconcile(context.Background(), root); err != nil {
			t.Fatal(err)
		}
		tick(idx, 2*time.Second)
		if copied := segPath(root, t0); !fileExists(copied) {
			appendTo(t, copied, []byte("footage"))
		}
	}
	if strings.Contains(log.String(), "earlier name") {
		t.Fatalf("logged:\n%s", log.String())
	}
}

// A segment that could not be sealed is tried again by the next pass, also
// in a day directory, which is not read again for nothing.
func TestAFailedSealIsTriedAgain(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes everywhere")
	}
	ctx, root, idx := context.Background(), t.TempDir(), newIndex(t)
	key, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	flat := segPath(root, t0)
	path := filepath.Join(filepath.Dir(flat), filepath.Base(flat)[:len(dayLayout)], filepath.Base(flat))
	writeSegment(t, path, 1)
	dir := filepath.Dir(path)
	longAgo(t, path, dir)
	watched(t, idx, root)
	t.Cleanup(func() { _ = os.Chmod(dir, 0o750) })
	for _, c := range []struct {
		mode   os.FileMode
		sealed int
	}{{0o500, 0}, {0o750, 1}} {
		if err := os.Chmod(dir, c.mode); err != nil {
			t.Fatal(err)
		}
		if n, err := sealTwice(ctx, idx, root, key.Recipient()); n != c.sealed || (err == nil) != (c.sealed == 1) {
			t.Fatalf("mode %o: Seal = %d, %v", c.mode, n, err)
		}
		tick(idx, 10*time.Second)
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// A file alone in its stream may be written on after a pause.
func TestAFileWrittenLatelyMayBeWrittenOn(t *testing.T) {
	root, idx := t.TempDir(), newIndex(t)
	seg := Segment{Camera: "cam_1", Stream: "main", Start: t0, Path: segPath(root, t0)}
	appendTo(t, seg.Path, []byte("footage"))
	for _, c := range []struct {
		after time.Duration
		want  bool
	}{{0, true}, {settleTime, true}, {WritingWindow - settleTime, false}} {
		if tick(idx, c.after); idx.Writing(seg) != c.want {
			t.Errorf("%v later: Writing = %v", c.after, !c.want)
		}
	}
}

// A recording is read once: the pass that finds it closed only says so in its
// row.
func TestAClosedRecordingIsNotReadAgain(t *testing.T) {
	c := &counting{}
	root, idx := t.TempDir(), newIndex(t, WithOpener(c.open))
	writeSegment(t, segPath(root, t0), 3)
	writeSegment(t, segPath(root, t0.Add(time.Minute)), 1)
	for _, want := range []struct {
		rep      Report
		complete bool
	}{{Report{Added: 2}, false}, {Report{Updated: 1}, true}, {Report{}, true}} {
		rep, err := idx.Reconcile(context.Background(), root)
		if row := rowsOf(t, idx)[0]; err != nil || rep != want.rep || row.Complete != want.complete || row.Duration != 3*time.Second || c.opened() != 2 {
			t.Fatalf("Reconcile = %+v, %v; row %+v; %d files read; want %+v", rep, err, row, c.opened(), want)
		}
		tick(idx, WritingWindow)
	}
}

// The row of a closed recording says so after a restart, also when an update
// of the hive reads the file again, and no longer once the file was written on.
func TestAClosedRecordingStaysClosedUntilItIsWrittenOn(t *testing.T) {
	ctx, root := context.Background(), t.TempDir()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	idx, path := NewIndex(st), segPath(root, t0)
	writeSegment(t, path, 1)
	writeSegment(t, segPath(root, t0.Add(time.Minute)), 1)
	watched(t, idx, root)
	complete := func(idx *Index, when string, want bool) {
		t.Helper()
		if _, err := idx.Reconcile(ctx, root); err != nil {
			t.Fatal(err)
		}
		if got := rowsOf(t, idx)[0]; got.Path != path || got.Complete != want {
			t.Fatalf("%s: row = %+v, want complete %v", when, got, want)
		}
	}
	complete(idx, "closed", true)
	row := rowsOf(t, idx)[0]
	row.Analysis = 0
	if err := st.Segments().Upsert(ctx, toRow(row)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, time.Now(), time.Now()); err != nil { // its time alone would not say so
		t.Fatal(err)
	}
	restarted := NewIndex(st)
	complete(restarted, "read again after a restart", true)
	appendTo(t, path, []byte("more footage"))
	complete(restarted, "written on", false)
}

// A recording copied into the stream while the camera pauses is not the
// engine's next file, however fresh its time is: it does not grow.
func TestAFileCopiedInDoesNotCloseTheOneBeingWritten(t *testing.T) {
	ctx, root, idx, key := context.Background(), t.TempDir(), newIndex(t), newKey(t)
	live, copied := segPath(root, t0), segPath(root, t0.Add(-time.Hour))
	pass := func() {
		t.Helper()
		if _, err := idx.Seal(ctx, root, key.Recipient()); err != nil {
			t.Fatal(err)
		}
		if _, err := idx.Reconcile(ctx, root); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		tick(idx, 10*time.Second)
		appendTo(t, live, []byte("footage"))
		pass()
	}
	appendTo(t, copied, []byte("a closed recording"))
	for range 3 { // the camera sends nothing
		tick(idx, 8*time.Second)
		if err := os.Chtimes(copied, idx.now(), idx.now()); err != nil { // touched is not grown
			t.Fatal(err)
		}
		pass()
	}
	if !exists(live) || !idx.Writing(Segment{Camera: "cam_1", Stream: "main", Start: t0, Path: live}) {
		t.Fatal("the file being written was taken for a closed one")
	}
}

// A hive that starts while an engine writes on, where the time of an open
// file stands still: the old time proves nothing, neither to the index after
// one look nor to the sealer after a pause between two.
func TestTheTimeOfAFileFirstSeenProvesNothing(t *testing.T) {
	ctx, root, idx, key := context.Background(), t.TempDir(), newIndex(t), newKey(t)
	live := segPath(root, t0)
	appendTo(t, live, []byte("footage"))
	writeSegment(t, segPath(root, t0.Add(time.Hour)), 1) // the clock was set back
	longAgo(t, live)
	if _, err := idx.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	if row := rowsOf(t, idx)[0]; row.Complete || !idx.Writing(row) {
		t.Errorf("after one look the file being written is closed: %+v", row)
	}
	if n, err := sealTwice(ctx, idx, root, key.Recipient()); n != 0 || err != nil || !exists(live) {
		t.Errorf("Seal = %d, %v: the file being written was sealed", n, err)
	}
}

// The looks at files that are gone or settled are forgotten.
func TestLooksAreForgotten(t *testing.T) {
	root, idx := t.TempDir(), newIndex(t)
	writeSegment(t, segPath(root, t0), 1)
	writeSegment(t, segPath(root, t0.Add(time.Minute)), 1)
	watched(t, idx, root)
	for _, want := range []int{2, 2, 1} { // the closed one's row says so, the newest is looked at again
		if _, err := idx.Reconcile(context.Background(), root); err != nil {
			t.Fatal(err)
		}
		if got := len(idx.watch.files); got != want {
			t.Fatalf("%d looks remembered, want %d", got, want)
		}
		tick(idx, 40*time.Minute)
	}
}

// appendTo writes on to a file as the engine does: it never makes it anew.
func appendTo(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// tick moves the index's clock on.
func tick(idx *Index, by time.Duration) {
	now := idx.now
	idx.now = func() time.Time { return now().Add(by) }
}

// sealTwice is two passes of the sealer, 10 seconds apart as in the hive:
// what the first finds unchanged, the second seals.
func sealTwice(ctx context.Context, idx *Index, root string, to age.Recipient) (int, error) {
	n, _ := idx.Seal(ctx, root, to)
	tick(idx, 10*time.Second)
	m, err := idx.Seal(ctx, root, to)
	return n + m, err
}

// watched is an index that has run for a while: it looked at the plain files
// under root, but for some, a WritingWindow ago.
func watched(t *testing.T, idx *Index, root string, but ...string) {
	t.Helper()
	var segs []Segment
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		_, known := idx.watch.files[path]
		if seg, ok := ParsePath(root, path); ok && !known && !slices.Contains(but, path) {
			segs = append(segs, seg)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	idx.lookAt(segs, idx.now().Add(-WritingWindow), func(Segment) bool { return false })
}

// Watched is watched for the tests outside the package.
var Watched = watched

// longAgo gives files the time of recordings closed an hour ago.
func longAgo(t *testing.T, paths ...string) {
	t.Helper()
	ago := time.Now().Add(-time.Hour)
	for _, p := range paths {
		if err := os.Chtimes(p, ago, ago); err != nil {
			t.Fatal(err)
		}
	}
}
