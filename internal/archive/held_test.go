package archive

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"filippo.io/age"
)

// What a deletion finds (#281): recordings by their files, with the footage
// they hold, whether the index knows them or not.

// heldAt puts files of a camera's main stream on the disk, last written at
// their given end, and asks an index whose clock is at t0+1h.
type heldAt struct {
	idx  *Index
	root string
	keys *lockable
	now  time.Time
}

func newHeld(t *testing.T) *heldAt {
	h := &heldAt{root: t.TempDir(), keys: &lockable{key: newKey(t)}, now: t0.Add(time.Hour)}
	h.idx = newIndex(t, WithOpener(h.keys.open), WithClock(func() time.Time { return h.now }))
	return h
}

func (h *heldAt) stream() string { return filepath.Join(h.root, "cam_a", "main") }

// put writes data as the segment that began at start, last written at end.
func (h *heldAt) put(t *testing.T, dir string, start, end time.Time, data []byte) string {
	t.Helper()
	path := filepath.Join(h.stream(), dir, formatFileTime(start)+".mp4")
	writeFile(t, path, data)
	if err := os.Chtimes(path, end, end); err != nil {
		t.Fatal(err)
	}
	return path
}

// seal seals the file at path without the index knowing.
func (h *heldAt) seal(t *testing.T, path string, at time.Time) string {
	t.Helper()
	out, err := SealFile(path, h.keys.key.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(out, at, at); err != nil {
		t.Fatal(err)
	}
	return out
}

func (h *heldAt) in(t *testing.T, from, to time.Time) []Held {
	t.Helper()
	held, err := h.idx.Holding(context.Background(), h.root, "cam_a", from, to)
	if err != nil {
		t.Fatal(err)
	}
	return held
}

// closed lets the index see every file twice, so that it knows them closed;
// it reads none.
func (h *heldAt) closed(t *testing.T) {
	t.Helper()
	h.in(t, time.Time{}, h.now)
	h.now = h.now.Add(WritingWindow)
}

// A recording without a row that began before the range is taken only when
// its footage reaches into it, not when only its last write does.
func TestARecordingWithoutARowIsTakenByItsFootage(t *testing.T) {
	h := newHeld(t)
	h.put(t, "", t0, t0.Add(25*time.Second), segmentBytes(t, nil, 20))
	h.closed(t)
	for name, tc := range map[string]struct {
		from, to time.Duration
		want     int
	}{
		"reaches into it":            {19 * time.Second, time.Minute, 1},
		"ended before it":            {21 * time.Second, time.Minute, 0},
		"begins with it":             {0, time.Second, 1},
		"begins at its end":          {-time.Minute, 0, 0},
		"begins in it":               {-time.Minute, time.Second, 1},
		"another day":                {-49 * time.Hour, -48 * time.Hour, 0},
		"long after, the day around": {23 * time.Hour, 24 * time.Hour, 0},
	} {
		held := h.in(t, t0.Add(tc.from), t0.Add(tc.to))
		if len(held) != tc.want {
			t.Errorf("%s: %+v; want %d", name, held, tc.want)
		}
		if tc.from > 0 && len(held) == 1 && (held[0].Duration != 20*time.Second || held[0].Writing) {
			t.Errorf("%s: %+v; want 20 s, closed", name, held[0])
		}
	}
}

// Sealed files without a row (the index was lost): one that can be read is
// taken by its footage; while the archive is locked it may reach to where
// the next one begins, and the last one to its last write.
func TestASealedRecordingWithoutARow(t *testing.T) {
	h := newHeld(t)
	first, second := t0, t0.Add(30*time.Second)
	h.seal(t, h.put(t, "2026-11-09", first, first, segmentBytes(t, nil, 20)), t0.Add(10*time.Minute))
	h.seal(t, h.put(t, "", second, second, segmentBytes(t, nil, 20)), t0.Add(10*time.Minute))
	for name, tc := range map[string]struct {
		locked   bool
		from, to time.Duration
		want     []time.Time
	}{
		"both":                        {true, 0, time.Minute, []time.Time{first, second}},
		"unlocked, after the first":   {false, 21 * time.Second, 25 * time.Second, nil},
		"unlocked, into the first":    {false, 19 * time.Second, 25 * time.Second, []time.Time{first}},
		"locked, before the second":   {true, 21 * time.Second, 25 * time.Second, []time.Time{first}},
		"locked, from the second on":  {true, 30 * time.Second, 31 * time.Second, []time.Time{second}},
		"locked, before the seal":     {true, 9 * time.Minute, 10 * time.Minute, []time.Time{second}},
		"locked, long after the seal": {true, 11 * time.Minute, 12 * time.Minute, nil},
	} {
		h.keys.locked = tc.locked
		held := h.in(t, t0.Add(tc.from), t0.Add(tc.to))
		if len(held) != len(tc.want) {
			t.Errorf("%s: %+v; want %v", name, held, tc.want)
			continue
		}
		for k, want := range tc.want {
			if !held[k].Start.Equal(want) || held[k].Writing {
				t.Errorf("%s: %+v; want %v, closed", name, held[k], want)
			}
		}
	}
}

// A row is believed as long as its file is as it was read: one that was
// written on since is not over where the row says.
func TestARowEndsWhereItsFileWasRead(t *testing.T) {
	ctx, h := context.Background(), newHeld(t)
	h.now = t0.Add(20 * time.Second)
	path := h.put(t, "", t0, h.now, segmentBytes(t, nil, 20))
	if _, err := h.idx.Reconcile(ctx, h.root); err != nil {
		t.Fatal(err)
	}
	h.now = t0.Add(50 * time.Second)
	if held := h.in(t, t0.Add(40*time.Second), h.now); len(held) != 0 {
		t.Fatalf("%+v; the camera went off after 20 s", held)
	}
	h.put(t, "", t0, h.now, segmentBytes(t, nil, 50))
	held := h.in(t, t0.Add(40*time.Second), h.now)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(held) != 1 || !held[0].Writing || held[0].Duration != 50*time.Second || held[0].Bytes != st.Size() {
		t.Fatalf("%+v; want the file being written, up to now, %d bytes", held, st.Size())
	}
	h.closed(t) // and no pass has read it since
	if held := h.in(t, t0.Add(40*time.Second), t0.Add(45*time.Second)); len(held) != 1 || held[0].Writing || held[0].Duration != 50*time.Second {
		t.Fatalf("%+v; want the closed file, 50 s", held)
	}
	filed := filepath.Join(h.stream(), "2026-11-09", filepath.Base(path)) // which its row does not say yet
	if err := errors.Join(os.Mkdir(filepath.Dir(filed), 0o750), os.Rename(path, filed)); err != nil {
		t.Fatal(err)
	}
	h.closed(t) // a file is watched anew in another place
	if held := h.in(t, t0.Add(51*time.Second), t0.Add(55*time.Second)); len(held) != 0 {
		t.Fatalf("%+v; its footage ends after 50 s", held)
	}
	if held := h.in(t, t0, t0.Add(time.Second)); len(held) != 1 || held[0].Path != filed {
		t.Fatalf("%+v; want %s", held, filed)
	}
}

// A row says complete, and its file, not filed yet, is written on all the
// same: a later file was ahead of the clock (#278).
func TestACompleteRowOfAFileWrittenOn(t *testing.T) {
	ctx, h := context.Background(), newHeld(t)
	h.now = t0.Add(20 * time.Second)
	h.put(t, "", t0, h.now, segmentBytes(t, nil, 20))
	h.put(t, "", t0.Add(24*time.Hour), h.now, segmentBytes(t, nil, 5))
	for range 2 {
		if _, err := h.idx.Reconcile(ctx, h.root); err != nil {
			t.Fatal(err)
		}
		h.now = h.now.Add(WritingWindow)
	}
	if r := rowsOf(t, h.idx); len(r) != 2 || !r[0].Complete {
		t.Fatalf("rows %+v; want the first complete", r)
	}
	h.put(t, "", t0, h.now, segmentBytes(t, nil, 50))
	if held := h.in(t, t0, h.now); len(held) != 1 || !held[0].Writing {
		t.Fatalf("%+v; want the file being written", held)
	}
}

// Nothing is filed or sealed, and so missed, while the files are listed; and
// one that went after the listing is none.
func TestHoldingListsUnderPlace(t *testing.T) {
	h := newHeld(t)
	path := h.put(t, "", t0, t0, segmentBytes(t, nil, 20))
	h.idx.place.Lock()
	got := make(chan int)
	go func() {
		held, _ := h.idx.Holding(context.Background(), h.root, "cam_a", time.Time{}, h.now)
		got <- len(held)
	}()
	select {
	case <-got:
		t.Error("listed while a file was being moved")
	case <-time.After(100 * time.Millisecond):
		h.idx.place.Unlock()
		if n := <-got; n != 1 {
			t.Errorf("%d files; want one", n)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if held, ok := h.idx.hold(Segment{Camera: "cam_a", Stream: "main", Start: t0, Path: path}, nil, time.Time{}, t0); ok {
		t.Errorf("%+v; want none, the file is gone", held)
	}
}

// Where the modification time stands still while a file is open (#268), a file
// that may be written reaches as far as what it holds, also before the first
// index pass after a start; and what it holds is behind what is recorded, so
// its last write counts when that is later.
func TestAFileBeingWrittenReachesAsFarAsItCan(t *testing.T) {
	for name, tc := range map[string]struct {
		holds, written, from int // seconds after its beginning
		want                 bool
	}{
		"the time stands still, it holds more": {holds: 50, written: 0, from: 45, want: true},
		"idle since before the range":          {holds: 20, written: 20, from: 45, want: false},
		"written later than what it holds":     {holds: 20, written: 50, from: 45, want: true},
	} {
		h := newHeld(t)
		h.now = t0.Add(55 * time.Second)
		h.put(t, "", t0, t0.Add(time.Duration(tc.written)*time.Second), segmentBytes(t, nil, tc.holds))
		held := h.in(t, t0.Add(time.Duration(tc.from)*time.Second), h.now)
		if (len(held) == 1) != tc.want || tc.want && (!held[0].Writing || held[0].Start.Add(held[0].Duration).After(h.now)) {
			t.Errorf("%s: %+v; want it %v, being written, not beyond now", name, held, tc.want)
		}
	}
}

// Footage overlaps a range that it begins in, also when it has no length.
func TestOverlaps(t *testing.T) {
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	for _, tc := range []struct {
		a, b, from, to int
		want           bool
	}{{10, 10, 10, 20, true}, {20, 20, 10, 20, false}, {0, 10, 10, 20, false}, {0, 11, 10, 20, true}, {19, 30, 10, 20, true}} {
		if Overlaps(at(tc.a), at(tc.b), at(tc.from), at(tc.to)) != tc.want {
			t.Errorf("%+v", tc)
		}
	}
}

// What cannot be listed is an error, not an archive or a camera with nothing
// in it.
func TestHoldingOfWhatCannotBeListed(t *testing.T) {
	ctx, h := context.Background(), newHeld(t)
	file := filepath.Join(h.root, "cam_file")
	writeFile(t, file, nil)
	if cams, err := h.idx.Cameras(ctx, file); err == nil {
		t.Errorf("Cameras = %v, nil", cams)
	}
	if held, err := h.idx.Holding(ctx, h.root, "cam_file", time.Time{}, h.now); err == nil {
		t.Errorf("Holding = %v, nil", held)
	}
}

// Files are found by their names wherever they were filed or sealed since,
// each once, with the clock long before them; one that is closed and turns
// out to be over before the range is spared.
func TestNamed(t *testing.T) {
	ctx, h := context.Background(), newHeld(t)
	over, into, gone := h.put(t, "", t0, t0, segmentBytes(t, nil, 20)), h.put(t, "", t0.Add(20*time.Second), t0, segmentBytes(t, nil, 20)), h.put(t, "", t0.Add(time.Minute), t0, nil)
	nameOf := func(path string) string {
		seg, _ := ParsePath(h.root, path)
		return NameOf(h.root, seg)
	}
	names := []string{nameOf(over), nameOf(into), nameOf(gone), "main/2026-11-09/" + filepath.Base(into), "../../etc/passwd", "main/notes.mp4"}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	from := t0.Add(25 * time.Second)
	named := func() []Held {
		held, err := h.idx.Named(ctx, h.root, "cam_a", names, from)
		if err != nil {
			t.Fatal(err)
		}
		return held
	}
	h.now = t0.AddDate(-3, 0, 0)
	if held := named(); len(held) != 2 || !held[0].Writing || !held[1].Writing || !held[0].First.Equal(h.now) {
		t.Fatalf("%+v; want both, not known to be closed", held)
	}
	first := h.now
	h.now = h.now.Add(WritingWindow)
	if held := named(); len(held) != 1 || held[0].Path != into || held[0].Writing || !held[0].First.Equal(first) {
		t.Fatalf("%+v; want %s, closed", held, into)
	}
	sealed := h.seal(t, into, t0)
	filed := filepath.Join(h.stream(), "2026-11-09", filepath.Base(sealed))
	if err := errors.Join(os.Mkdir(filepath.Dir(filed), 0o750), os.Rename(sealed, filed)); err != nil {
		t.Fatal(err)
	}
	held := named()
	if len(held) != 1 || held[0].Path != filed || held[0].Writing {
		t.Fatalf("%+v; want %s", held, filed)
	}
	if n := NameOf(h.root, held[0].Segment); n != "main/2026-11-09/"+filepath.Base(into) {
		t.Errorf("name = %s", n)
	}
	from = time.Time{}
	if held := named(); len(held) != 2 {
		t.Errorf("from the beginning: %+v; want both", held)
	}
}

// Neither a row whose file is gone nor a foreign file is a recording; a file
// somebody put into the directory of a day far from its own is one.
func TestHoldingGoesByTheFiles(t *testing.T) {
	ctx, h := context.Background(), newHeld(t)
	gone := h.put(t, "2026-11-09", t0, t0, segmentBytes(t, nil, 20))
	h.put(t, "2026-01-01", t0.Add(time.Minute), t0, segmentBytes(t, nil, 20))
	writeFile(t, filepath.Join(h.stream(), "2026-11-09", "notes.mp4"), []byte("no recording"))
	writeFile(t, filepath.Join(h.root, "cam_a", "readme"), nil)
	if _, err := h.idx.Reconcile(ctx, h.root); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if held := h.in(t, t0, t0.Add(10*time.Minute)); len(held) != 1 || !held[0].Start.Equal(t0.Add(time.Minute)) {
		t.Fatalf("%+v; want only the one in the wrong day", held)
	}
	if held, err := h.idx.Holding(ctx, h.root, "cam_none", time.Time{}, h.now); err != nil || len(held) != 0 {
		t.Fatalf("a camera without a directory: %+v, %v", held, err)
	}
}

// A file without a row that a deletion removes while it is being sealed takes
// the seal with it.
func TestARecordingWithoutARowDeletedWhileItIsSealed(t *testing.T) {
	ctx, h := context.Background(), newHeld(t)
	h.put(t, "", t0, t0.Add(20*time.Second), segmentBytes(t, nil, 20))
	h.closed(t)
	h.idx.sealedDuring = func() {
		held := h.in(t, t0, t0.Add(time.Second))
		if len(held) != 1 {
			t.Fatalf("while it is sealed: %+v", held)
		}
		if _, err := h.idx.RemoveFile(held[0].Segment, os.Remove); err != nil {
			t.Fatal(err)
		}
	}
	var to age.Recipient = h.keys.key.Recipient()
	if n, err := h.idx.Seal(ctx, h.root, to); err != nil || n != 0 {
		t.Fatalf("Seal = %d, %v", n, err)
	}
	if left, _ := os.ReadDir(h.stream()); len(left) != 0 || len(rowsOf(t, h.idx)) != 0 {
		t.Fatalf("left %v, rows %v", left, rowsOf(t, h.idx))
	}
}

// The headers are all that a deletion reads for the length of a recording,
// also of one cut short, and they tell what its row does.
func TestTheHeadersHaveTheWholeLength(t *testing.T) {
	data := buildSegment(t, segmentSpec{seconds: 30, gop: 1, payload: 4 << 10})
	for _, n := range []int{len(data), len(data) * 2 / 3} {
		f := &countingFile{SegmentFile: memFile{bytes.NewReader(data[:n])}}
		got, err := lengthByHeaders(f)
		if row := indexed(t, data[:n]); err != nil || got != row.Duration || got < 19*time.Second {
			t.Errorf("length by the headers %v, %v; the row says %v", got, err, row.Duration)
		}
		if f.n > int64(n/10) {
			t.Errorf("read %d bytes of %d", f.n, n)
		}
	}
}

// countingFile counts the bytes read of a segment.
type countingFile struct {
	SegmentFile
	n int64
}

func (f *countingFile) ReadAt(p []byte, off int64) (int, error) {
	f.n += int64(len(p))
	return f.SegmentFile.ReadAt(p, off)
}

// What an owner's deletion costs before it removes anything: an hour and the
// whole archive of 30 days (8 640 segments).
func BenchmarkHolding(b *testing.B) {
	idx, root := benchArchive(b)
	at := t0.AddDate(0, 0, 15)
	for name, from := range map[string]time.Time{"hour": at.Add(-time.Hour), "all": {}} {
		to := at
		if from.IsZero() {
			to = t0.AddDate(0, 1, 0)
		}
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				if held, err := idx.Holding(context.Background(), root, "cam_a", from, to); err != nil || len(held) == 0 {
					b.Fatal(len(held), err)
				}
			}
		})
	}
}
