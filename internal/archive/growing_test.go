package archive

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
)

// The recording being written (#299): every pass of the index reads what was
// added since the last one, and the row is the one of the whole file.

// growth is a recording that one index follows while it is written, and
// another one that reads the file whole, as every pass did until #299.
type growth struct {
	idx, whole *Index
	root, path string
	read       atomic.Int64                  // bytes that idx has asked the disk for
	disk       func(SegmentFile) SegmentFile // what idx reads the file through; nil: as it is
	during     func(read int64)              // runs before every read of idx; nil: nothing
	said, want told
}

// told is what a log was told: the messages and their errors.
type told struct {
	mu   sync.Mutex
	what []string
}

func (l *told) Enabled(context.Context, slog.Level) bool { return true }
func (l *told) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *told) WithGroup(string) slog.Handler            { return l }
func (l *told) Handle(_ context.Context, r slog.Record) error {
	line := r.Message
	r.Attrs(func(a slog.Attr) bool {
		if a.Key != "stack" {
			line += " " + a.String()
		}
		return true
	})
	l.mu.Lock()
	defer l.mu.Unlock()
	l.what = append(l.what, line)
	return nil
}

// take is what was told since the last take.
func (l *told) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	defer func() { l.what = nil }()
	return l.what
}

func newGrowth(t testing.TB) *growth {
	g := &growth{root: t.TempDir()}
	g.path = filepath.Join(g.root, "cam_1", "main", formatFileTime(t0)+".mp4")
	g.idx = newIndex(t, WithLogger(slog.New(&g.said)), WithOpener(func(seg Segment) (SegmentFile, error) {
		f, err := OpenPlain(seg)
		if err != nil {
			return nil, err
		}
		if g.disk != nil {
			f = g.disk(f)
		}
		return heard{f, g}, nil
	}))
	g.whole = newIndex(t, WithLogger(slog.New(&g.want)))
	return g
}

// heard is a file whose reads its growth counts.
type heard struct {
	SegmentFile
	g *growth
}

func (f heard) ReadAt(p []byte, off int64) (int, error) {
	if f.g.during != nil {
		f.g.during(f.g.read.Load())
	}
	f.g.read.Add(int64(len(p)))
	return f.SegmentFile.ReadAt(p, off)
}

// pass is a pass of the index, and how many bytes it read.
func (g *growth) pass(t testing.TB) int64 {
	t.Helper()
	g.read.Store(0)
	if _, err := g.idx.Reconcile(context.Background(), g.root); err != nil {
		t.Fatal(err)
	}
	return g.read.Load()
}

// row is the recording's row.
func (g *growth) row(t testing.TB) Segment {
	t.Helper()
	all, err := g.idx.All(context.Background())
	if err != nil || len(all) != 1 {
		t.Fatalf("rows %+v, %v; want one", all, err)
	}
	return all[0]
}

// asWhole makes a pass and compares the row, and what the log was told, with
// a reading of the whole file.
func (g *growth) asWhole(t testing.TB, what string) (row Segment, read int64) {
	t.Helper()
	read = g.pass(t)
	row = g.row(t)
	want, _ := ParsePath(g.root, g.path)
	if err := g.whole.fill(&want); err != nil {
		g.whole.log.Warn("segment unreadable", "path", g.path, "err", err)
	}
	want.Complete = row.Complete
	want = fromRow(toRow(want))
	want.Duration = want.Duration.Truncate(time.Millisecond) // the unit of a row
	if !reflect.DeepEqual(row, want) {
		t.Errorf("%s: the row says %v, %d bytes, analysis %d, %+v; the whole file %v, %d, %d, %+v", what,
			row.Duration, row.Bytes, row.Analysis, row.Activity, want.Duration, want.Bytes, want.Analysis, want.Activity)
	}
	if got, want := g.said.take(), g.want.take(); !slices.Equal(got, want) {
		t.Errorf("%s: told %q; the whole file %q", what, got, want)
	}
	return row, read
}

// atMost is what a pass may read of a recording that grew by added bytes:
// those, the fragment that was there in part before, once more the chunk with
// the headers of each fragment and of what follows the last; and what the
// recording is known by, its header and the last fragment that was read.
func atMost(added, fragment, header int64) int64 {
	return added + fragment + (added/fragment+3)*chunkBytes + header + fragment
}

// A pass over a recording that grows reads what was added, not the file,
// wherever the writing of it stopped.
func TestAPassReadsWhatWasAdded(t *testing.T) {
	const seconds, payload = 40, 100_000
	data := buildSegment(t, segmentSpec{seconds: seconds, gop: 1, sound: true, payload: payload})
	moofs, mdats := layout(t, data)
	fragment, header := int64(moofs[1]-moofs[0]), int64(moofs[0])
	steps := map[string][]int{}
	for k := 1; k < seconds; k++ {
		for what, at := range map[string]int{
			"fragment by fragment": moofs[k], "into the header of a moof": moofs[k] + 5, "into a moof": moofs[k] + 70,
			"into the header of an mdat": mdats[k] + 3, "into an mdat": mdats[k] + payload,
		} {
			steps[what] = append(steps[what], at)
		}
	}
	for at := 77_777; at < len(data); at += 77_777 {
		steps["by an odd number of bytes"] = append(steps["by an odd number of bytes"], at)
	}
	for what, cuts := range steps {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			g, from := newGrowth(t), 0
			for _, to := range append(cuts, len(data)) {
				appendTo(t, g.path, data[from:to])
				_, read := g.asWhole(t, fmt.Sprintf("%d bytes", to))
				if most := atMost(int64(to-from), fragment, header); read > most {
					t.Fatalf("%d bytes read of a recording of %d that grew by %d; want %d at most", read, to, to-from, most)
				}
				from = to
			}
			if row := g.row(t); row.Duration != seconds*time.Second {
				t.Errorf("the row says %v in the end", row.Duration)
			}
			if read := g.pass(t); read != 0 {
				t.Errorf("%d bytes read of a recording that did not grow", read)
			}
		})
	}
}

// growable are recordings, good, odd and damaged, for an index to follow.
func growable(t *testing.T) map[string][]byte {
	t.Helper()
	all := map[string][]byte{}
	for name, data := range recorded(t) {
		all[filepath.Base(name)] = data
	}
	for name, m := range map[string]map[string][]byte{"odd": oddities(t), "broken": broken(t)} {
		for what, data := range m {
			all[name+", "+what] = data
		}
	}
	all["of many chunks"] = buildSegment(t, segmentSpec{seconds: 25, gop: 1, sound: true, payload: 50_000})
	all["without sound"] = buildSegment(t, segmentSpec{seconds: 25, gop: 1, payload: 5000})

	// A picture due when the last ten seconds of the wave are over counts in
	// them, until another one makes ten seconds more.
	ten := buildSegment(t, segmentSpec{seconds: 10, gop: 1, payload: 5000})
	all["a picture on the border"] = with(t, ten, run(900_000, 1, 0, make([]byte, 50_000)), run(900_000, 1, 90000, make([]byte, 9000)), run(990_000, 1, 90000, make([]byte, 7000)))

	good := buildSegment(t, segmentSpec{seconds: 12, gop: 1, sound: true, payload: 1000})
	moofs, mdats := layout(t, good)
	all["boxes nobody knows"] = insert(good, moofs[6], bytes.Repeat([]byte{0, 0, 0, 8, 'f', 'r', 'e', 'e'}, 20_000))
	all["a large box nobody knows"] = insert(good, moofs[6], append(large("free", 150_016), make([]byte, 150_000)...))
	for what, at := range map[string]int{"free": moofs[6], "pictures": mdats[6], "headers": moofs[6]} {
		data := bytes.Clone(good)
		if what == "free" {
			data = insert(good, at, append([]byte{0, 0, 0, 0}, "free"...))
		}
		put32(data, at, 0) // a box of size 0 goes on to the end of the file
		all[what+" to the end of the file"] = data
	}
	return all
}

// Whatever a recording holds and wherever its writing stopped, the row after
// each pass is the one of the whole file: its length, its wave, whether it was
// read, and what the log says of it.
func TestTheRowOfAGrowingRecordingIsTheOneOfTheWholeFile(t *testing.T) {
	for name, data := range growable(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var cuts []int
			f := memFile{bytes.NewReader(data)}
			for off := int64(0); off < f.Size() && len(cuts) < 400; {
				b, err := boxAt(f, off)
				if err != nil {
					break // the rest of a damaged one is cut by the lengths below
				}
				for _, at := range []int64{0, 5, 12, b.size / 2, b.size - 1} {
					cuts = append(cuts, int(off+at))
				}
				off += b.size
			}
			for k := range 40 {
				cuts = append(cuts, len(data)*k/40)
			}
			for at := range data { // the fragments that no walk finds, behind a damage or in another box
				if len(cuts) < 600 && bytes.HasPrefix(data[at:], []byte("moof")) {
					cuts = append(cuts, at-4)
				}
			}
			slices.Sort(cuts)
			cuts = slices.Compact(cuts)
			for start, every := range []int{1, 3, 7} { // the same places in larger steps
				if testing.Short() && every < 7 {
					continue
				}
				g, from := newGrowth(t), 0
				for k := start; k < len(cuts); k += every {
					if to := cuts[k]; to > from {
						appendTo(t, g.path, data[from:to])
						g.asWhole(t, fmt.Sprintf("%d bytes of %d, from %d", to, len(data), from))
						from = to
					}
				}
				appendTo(t, g.path, data[from:])
				g.asWhole(t, "in the end")
			}
		})
	}
}

// square is n samples of sound of amplitude a, big-endian.
func square(n int, a int16) []byte {
	out := make([]byte, 0, 2*n)
	for range n / 2 {
		out = binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(out, uint16(a)), uint16(-a))
	}
	return out
}

// loud is a segment with sound of amplitude a in every second, each larger than
// two chunks.
func loud(t *testing.T, seconds int, a int16) []byte {
	t.Helper()
	data := buildSegment(t, segmentSpec{seconds: 1, gop: 1, sound: true})
	moofs, _ := layout(t, data)
	data = data[:moofs[0]]
	for s := range seconds {
		tracks := segmentSpec{gop: 1, sound: true, payload: 60_000}.tracksAt(s)
		for _, smp := range tracks[1].Samples {
			smp.Payload = square(4000, a)
		}
		data = with(t, data, fmp4.Part{Tracks: tracks})
	}
	return data
}

// replace puts data in the place of a file, as another file.
func replace(t *testing.T, path string, data []byte) {
	t.Helper()
	writeFile(t, path+".new", data)
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

// rewrite writes data over a file, which stays the same file, some time after
// it was last written.
func rewrite(t *testing.T, path string, data []byte) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, data)
	if err := os.Chtimes(path, st.ModTime().Add(time.Second), st.ModTime().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
}

// What was read of a recording counts only while it is there: the row after
// each of these is the one of the file as it is then.
func TestARecordingThatIsNotTheOneReadIsReadAgain(t *testing.T) {
	quietly, loudly := loud(t, 30, 100), loud(t, 30, 9000)
	if len(quietly) != len(loudly) {
		t.Fatal("the two differ in size")
	}
	moofs, _ := layout(t, quietly)
	half, more := moofs[12], moofs[20]
	mixed := func(from, to int) []byte { // the loud one from from to to
		return slices.Concat(quietly[:moofs[from]], loudly[moofs[from]:moofs[to]], quietly[moofs[to]:])
	}
	for name, change := range map[string]func(t *testing.T, g *growth){
		"shorter, then longer with other sound": func(t *testing.T, g *growth) {
			rewrite(t, g.path, quietly[:moofs[5]])
			g.asWhole(t, "shorter")
			rewrite(t, g.path, loudly[:more])
		},
		"cut inside its last fragment": func(t *testing.T, g *growth) { rewrite(t, g.path, quietly[:half-10]) },
		"cut to nothing":               func(t *testing.T, g *growth) { rewrite(t, g.path, nil) },
		"replaced by a longer one": func(t *testing.T, g *growth) {
			replace(t, g.path, loudly[:more])
		},
		"replaced by a copy that differs in the middle": func(t *testing.T, g *growth) {
			replace(t, g.path, mixed(3, 6)[:more])
		},
		"removed and made again": func(t *testing.T, g *growth) {
			if err := os.Remove(g.path); err != nil {
				t.Fatal(err)
			}
			writeFile(t, g.path, loudly[:more])
		},
		"removed, seen gone, and made again": func(t *testing.T, g *growth) {
			writeSegment(t, filepath.Join(g.root, "cam_2", "main", filepath.Base(g.path)), 1) // else the archive is gone
			if err := os.Remove(g.path); err != nil {
				t.Fatal(err)
			}
			g.pass(t)
			writeFile(t, g.path, loudly[:more])
			if err := os.RemoveAll(filepath.Join(g.root, "cam_2")); err != nil {
				t.Fatal(err)
			}
		},
		"written over by a longer one":                        func(t *testing.T, g *growth) { rewrite(t, g.path, loudly[:more]) },
		"its last whole fragment is another one, and it grew": func(t *testing.T, g *growth) { rewrite(t, g.path, mixed(11, 12)[:more]) },
		"written over at the same size, seen by a pass, and grew": func(t *testing.T, g *growth) {
			was := g.row(t)
			rewrite(t, g.path, mixed(3, 6)[:half])
			if read := g.pass(t); read != 0 || !reflect.DeepEqual(g.row(t), was) {
				t.Errorf("a file of the size of its row was read again: %d bytes", read) // the rule of ADR-0009
			}
			appendTo(t, g.path, quietly[half:more])
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGrowth(t)
			appendTo(t, g.path, quietly[:moofs[8]])
			g.asWhole(t, "eight seconds")
			appendTo(t, g.path, quietly[moofs[8]:half])
			g.asWhole(t, "twelve seconds")
			change(t, g)
			row, _ := g.asWhole(t, "changed")
			size := row.Bytes
			tail := loudly[min(int(size), len(loudly)):]
			appendTo(t, g.path, tail)
			if _, read := g.asWhole(t, "grown after it"); size == int64(more) && read > atMost(int64(len(tail)), int64(moofs[1]-moofs[0]), int64(moofs[0])) {
				t.Errorf("%d bytes read of %d added", read, len(tail))
			}
		})
	}
}

// A recording that is sealed between two passes has the row of the seal, and
// nothing is remembered of the plain file.
func TestARecordingSealedBetweenTwoPasses(t *testing.T) {
	ctx, key := context.Background(), newKey(t)
	root, now := t.TempDir(), t0.Add(time.Hour)
	keys := &lockable{key: key}
	idx := newIndex(t, WithOpener(keys.open), WithClock(func() time.Time { return now }))
	path := segPath(root, t0)
	data := loud(t, 20, 3000)
	moofs, _ := layout(t, data)
	appendTo(t, path, data[:moofs[10]])
	if _, err := idx.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	appendTo(t, path, data[moofs[10]:])
	appendTo(t, segPath(root, t0.Add(20*time.Second)), data)
	for range 3 {
		now = now.Add(WritingWindow)
		if _, err := idx.Seal(ctx, root, key.Recipient()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := idx.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	want := Segment{Path: path + SealedExt}
	if err := idx.fill(&want); err != nil {
		t.Fatal(err)
	}
	row := rowsOf(t, idx)[0]
	if !row.Sealed() || row.Duration != 20*time.Second || row.Bytes != want.Bytes || !row.Complete || !reflect.DeepEqual(row.Activity, fromRow(toRow(want)).Activity) {
		t.Errorf("%+v, %+v; want %+v, %+v", row, row.Activity, want, want.Activity)
	}
}

// A disk that fails in what was added leaves the row unread, as before; what
// was read stays read, and the next pass goes on where the reading failed.
func TestADiskThatFailsInWhatWasAdded(t *testing.T) {
	data := loud(t, 30, 3000)
	moofs, _ := layout(t, data)
	g := newGrowth(t)
	appendTo(t, g.path, data[:moofs[10]])
	g.asWhole(t, "ten seconds")
	appendTo(t, g.path, data[moofs[10]:moofs[20]])
	if moofs[1]-moofs[0] < 2*chunkBytes+100 {
		t.Fatalf("a fragment has %d bytes: no failure is behind the chunk with its headers", moofs[1]-moofs[0])
	}
	for _, at := range []int{moofs[15] + 3000, moofs[15] + 20, moofs[15], moofs[16] - 100} {
		g.disk = func(f SegmentFile) SegmentFile { return failsAt{f, int64(at)} }
		g.pass(t)
		if row := g.row(t); row.Duration != 0 || row.Analysis != 0 || row.Activity != nil || row.Bytes != int64(moofs[20]) {
			t.Fatalf("the disk failed at byte %d: %+v; want a row that says nothing was read", at, row)
		}
		if said := g.said.take(); len(said) != 1 || !strings.Contains(said[0], "input/output error") {
			t.Errorf("told %q", said)
		}
	}
	g.disk = nil
	row, read := g.asWhole(t, "the disk reads again")
	if row.Duration != 20*time.Second {
		t.Errorf("the row says %v", row.Duration)
	}
	if most := atMost(int64(moofs[20]-moofs[15]), int64(moofs[1]-moofs[0]), int64(moofs[0])); read > most {
		t.Errorf("%d bytes read; want %d at most", read, most)
	}
	appendTo(t, g.path, data[moofs[20]:])
	g.asWhole(t, "in the end")

	// Where the disk fails in what the recording is known by, nothing is
	// known, and nothing is forgotten.
	for _, at := range []int{20, moofs[9] + 3000, moofs[10] - 100} {
		g = newGrowth(t)
		appendTo(t, g.path, data[:moofs[10]])
		g.asWhole(t, "ten seconds")
		appendTo(t, g.path, data[moofs[10]:moofs[20]])
		g.disk = func(f SegmentFile) SegmentFile { return failsAt{f, int64(at)} }
		g.pass(t)
		if row := g.row(t); row.Analysis != 0 || row.Duration != 0 {
			t.Fatalf("the disk failed at byte %d: %+v", at, row)
		}
		g.said.take()
		g.disk = nil
		if _, read := g.asWhole(t, "the disk reads again"); read > atMost(int64(moofs[20]-moofs[10]), int64(moofs[1]-moofs[0]), int64(moofs[0])) {
			t.Errorf("the disk failed at byte %d: %d bytes read", at, read)
		}
	}
}

// A recording that turns out damaged in what was added has the row of the
// whole file, is not read again while it stays as it is, and costs a pass no
// more than its last fragments when it grows on.
func TestDamageInWhatWasAdded(t *testing.T) {
	for name, d := range damages() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			data := buildSegment(t, segmentSpec{seconds: 30, gop: 1, sound: true, payload: 20_000})
			moofs, mdats := layout(t, data)
			fragment, header := int64(moofs[1]-moofs[0]), int64(moofs[0])
			bad := d.do(t, data, moofs[20], mdats[20])
			g := newGrowth(t)
			appendTo(t, g.path, bad[:moofs[15]])
			g.asWhole(t, "before it")
			appendTo(t, g.path, bad[moofs[15]:len(bad)-60_000])
			row, _ := g.asWhole(t, "with it")
			if row.Duration < 15*time.Second {
				t.Errorf("the row says %v", row.Duration)
			}
			for range 3 {
				if read := g.pass(t); read != 0 {
					t.Errorf("read again: %d bytes", read)
				}
			}
			for k := 60_000; k > 0; k -= 20_000 {
				appendTo(t, g.path, bad[len(bad)-k:len(bad)-k+20_000])
				// The headers up to the damage are read for the length.
				if _, read := g.asWhole(t, "grown behind it"); d.broken && read > atMost(20_000, fragment, header)+int64(len(moofs)*1024) {
					t.Errorf("%d bytes read of %d", read, len(bad))
				}
			}
		})
	}
}

// A bug of ours met in what was added leaves nothing half counted.
func TestAPanicInWhatWasAddedIsForgotten(t *testing.T) {
	data := loud(t, 30, 3000)
	moofs, _ := layout(t, data)
	g := newGrowth(t)
	appendTo(t, g.path, data[:moofs[10]])
	g.asWhole(t, "ten seconds")
	appendTo(t, g.path, data[moofs[10]:moofs[20]])
	g.disk = func(f SegmentFile) SegmentFile { return faulty{f, int64(moofs[15])} }
	g.pass(t)
	if row := g.row(t); row.Analysis != 0 {
		t.Errorf("%+v; want a row that waits for the next run of the hive", row)
	}
	g.disk = nil
	g.said.take()
	appendTo(t, g.path, data[moofs[20]:])
	if row, _ := g.asWhole(t, "in the end"); row.Duration != 30*time.Second {
		t.Errorf("the row says %v", row.Duration)
	}
}

// A file that changes while a pass reads it: whatever it became, the pass
// ends, and the next one has the row of the file as it is.
func TestAFileThatChangesDuringAPass(t *testing.T) {
	data, other := loud(t, 30, 3000), loud(t, 30, 200)
	moofs, _ := layout(t, data)
	key := newKey(t)
	for name, change := range map[string]func(t *testing.T, g *growth){
		"cut short": func(t *testing.T, g *growth) {
			if err := os.Truncate(g.path, int64(moofs[3])); err != nil {
				t.Error(err)
			}
		},
		"written on": func(t *testing.T, g *growth) { appendTo(t, g.path, data[moofs[20]:]) },
		"replaced":   func(t *testing.T, g *growth) { replace(t, g.path, other[:moofs[25]]) },
		"removed":    func(t *testing.T, g *growth) { _ = os.Remove(g.path) },
		"sealed": func(t *testing.T, g *growth) {
			if _, err := SealFile(g.path, key.Recipient()); err != nil {
				t.Error(err)
			}
		},
	} {
		for _, first := range []bool{false, true} { // the pass that finds the recording, or one that goes on with it
			t.Run(fmt.Sprintf("%s, first pass %v", name, first), func(t *testing.T) {
				t.Parallel()
				g := newGrowth(t)
				open := g.idx.open
				g.idx.open = func(seg Segment) (SegmentFile, error) {
					if seg.Sealed() {
						return OpenSealed(seg.Path, key)
					}
					return open(seg)
				}
				g.whole.open = (&lockable{key: key}).open
				writeSegment(t, filepath.Join(g.root, "cam_2", "main", filepath.Base(g.path)), 1)
				if !first {
					appendTo(t, g.path, data[:moofs[10]])
					g.pass(t)
				}
				appendTo(t, g.path, data[min(moofs[10], int(size(g.path))):moofs[20]])
				var once sync.Once
				g.during = func(read int64) {
					if read > 30_000 { // inside what was added
						once.Do(func() { change(t, g) })
					}
				}
				g.pass(t)
				g.during = nil
				g.pass(t)
				rows := rowsOf(t, g.idx)
				rows = slices.DeleteFunc(rows, func(s Segment) bool { return s.Camera != "cam_1" })
				path := g.path
				if exists(path + SealedExt) {
					path += SealedExt
				}
				want, _ := ParsePath(g.root, path)
				if err := g.whole.fill(&want); errors.Is(err, fs.ErrNotExist) {
					if len(rows) != 0 {
						t.Errorf("%+v; want no row", rows)
					}
					return
				} else if err != nil {
					t.Fatal(err)
				}
				if len(rows) != 1 || rows[0].Path != path || rows[0].Bytes != want.Bytes || rows[0].Duration != want.Duration || !reflect.DeepEqual(rows[0].Activity, fromRow(toRow(want)).Activity) {
					t.Errorf("%+v; want %+v", rows, want)
				}
			})
		}
	}
}

// size is that of a file, 0 when there is none.
func size(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

// clock is a clock that a test moves while others read it.
type clock struct{ ahead atomic.Int64 }

func (c *clock) now() time.Time       { return t0.Add(24*time.Hour + time.Duration(c.ahead.Load())) }
func (c *clock) tick(d time.Duration) { c.ahead.Add(int64(d)) }

// While a pass reads a large recording, nobody waits for it: neither filing
// nor sealing nor a deletion nor retention's look at the archive. What they did
// meanwhile stands when the pass goes on with what it listed before.
func TestNobodyWaitsForAPass(t *testing.T) {
	ctx, key, c := context.Background(), newKey(t), &clock{}
	keys := &lockable{key: key}
	live := t0.Add(9 * time.Hour)
	entered, release := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	idx := newIndex(t, WithClock(c.now), WithOpener(func(seg Segment) (SegmentFile, error) {
		f, err := keys.open(seg)
		if err != nil || !seg.Start.Equal(live) {
			return f, err
		}
		return whenRead{f, func() {
			if armed.CompareAndSwap(true, false) {
				close(entered)
				<-release
			}
		}}, nil
	}))
	root := t.TempDir()
	at := func(camera string, start time.Time) string {
		return filepath.Join(root, camera, "main", formatFileTime(start)+".mp4")
	}
	for hour := range 4 {
		writeSegment(t, at("cam_a", t0.Add(time.Duration(hour)*time.Hour)), 1)
	}
	writeSegment(t, at("cam_a", live), 1)
	pass := func() {
		t.Helper()
		if _, err := idx.Reconcile(ctx, root); err != nil {
			t.Fatal(err)
		}
		c.tick(WritingWindow)
	}
	pass()
	pass()
	for hour := range 3 { // the pass lists these, and reads them behind the large one
		writeSegment(t, at("cam_b", t0.Add(time.Duration(hour)*time.Hour)), 1)
	}
	watched(t, idx, root)
	recordingAt(t, at("cam_a", live), 600, 1_000_000, true) // 1.2 GB that are not on the disk
	armed.Store(true)
	done := make(chan error, 1)
	go func() { _, err := idx.Reconcile(ctx, root); done <- err }()
	<-entered

	remove := func(camera string, start time.Time) {
		seg := Segment{Camera: camera, Stream: "main", Start: start, Path: at(camera, start)}
		if _, err := idx.RemoveFile(seg, os.Remove); err != nil {
			t.Error(err)
		}
		if err := idx.Delete(ctx, camera, "main", start); err != nil {
			t.Error(err)
		}
	}
	within(t, "File", func() {
		if n, err := idx.File(ctx); n != 4 || err != nil {
			t.Errorf("%d filed, %v; want 4", n, err)
		}
	})
	within(t, "a deletion", func() { remove("cam_a", t0); remove("cam_b", t0) })
	within(t, "Holding", func() {
		if held, err := idx.Holding(ctx, root, "cam_a", t0, live.Add(time.Hour)); len(held) != 4 || err != nil {
			t.Errorf("%d held, %v; want 4", len(held), err)
		}
	})
	within(t, "Seal", func() {
		if n, err := idx.Seal(ctx, root, key.Recipient()); n != 5 || err != nil {
			t.Errorf("%d sealed, %v; want 5", n, err)
		}
	})
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	rows := rowsOf(t, idx)
	got := make([]string, 0, len(rows))
	for _, r := range rows {
		rel, _ := filepath.Rel(root, r.Path)
		got = append(got, fmt.Sprintf("%s %v %v", filepath.ToSlash(rel), r.Duration, r.Complete))
		if !exists(r.Path) || r.Analysis != AnalysisVersion {
			t.Errorf("%+v, there %v", r, exists(r.Path))
		}
	}
	want := make([]string, 0, 6)
	for hour := range 3 {
		want = append(want, fmt.Sprintf("cam_a/main/2026-11-09/%s.mp4.age 1s true", formatFileTime(t0.Add(time.Duration(hour+1)*time.Hour))))
	}
	want = append(want, fmt.Sprintf("cam_a/main/%s.mp4 10m0s false", formatFileTime(live)))
	for hour := range 2 {
		want = append(want, fmt.Sprintf("cam_b/main/%s.mp4.age 1s true", formatFileTime(t0.Add(time.Duration(hour+1)*time.Hour))))
	}
	if !slices.Equal(got, want) {
		t.Errorf("rows\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// whenRead tells of every read of a segment.
type whenRead struct {
	SegmentFile
	told func()
}

func (f whenRead) ReadAt(p []byte, off int64) (int, error) {
	f.told()
	return f.SegmentFile.ReadAt(p, off)
}

// A pass does not wait for a segment that is being sealed either.
func TestAPassDoesNotWaitForASeal(t *testing.T) {
	ctx, c := context.Background(), &clock{}
	idx := newIndex(t, WithClock(c.now))
	root := t.TempDir()
	writeSegment(t, segPath(root, t0), 1)
	watched(t, idx, root)
	idx.sealedDuring = func() { // the seal is written, and not yet in its place
		within(t, "a pass", func() {
			if _, err := idx.Reconcile(ctx, root); err != nil {
				t.Error(err)
			}
		})
	}
	if n, err := idx.Seal(ctx, root, newKey(t).Recipient()); n != 1 || err != nil {
		t.Fatalf("%d sealed, %v", n, err)
	}
	if row := rowsOf(t, idx)[0]; !row.Sealed() || row.Duration != time.Second {
		t.Errorf("%+v; want the sealed one", row)
	}
}

// Three cameras record while passes, the sealer, filing and deletions run at
// once: in the end every row is the one of its file, and nothing is left over.
func TestAllAtOnce(t *testing.T) {
	const cameras, recordings, seconds = 3, 8, 12
	ctx, key, c := context.Background(), newKey(t), &clock{}
	keys := &lockable{key: key}
	idx := newIndex(t, WithOpener(keys.open), WithClock(c.now))
	root := t.TempDir()
	data := loud(t, seconds, 700)
	moofs, _ := layout(t, data)
	ends := append(moofs[1:], len(data))
	start := func(n int) time.Time { return t0.Add(time.Duration(n*seconds) * time.Second) }
	var writers, others sync.WaitGroup
	for cam := range cameras {
		writers.Go(func() {
			for n := range recordings {
				path, from := filepath.Join(root, fmt.Sprintf("cam_%d", cam), "main", formatFileTime(start(n))+".mp4"), 0
				for _, to := range ends {
					appendTo(t, path, data[from:to])
					from = to
					c.tick(time.Second / cameras)
					time.Sleep(2 * time.Millisecond)
				}
			}
		})
	}
	stop := make(chan struct{})
	for _, do := range []func() error{
		func() error { _, err := idx.Refresh(ctx, root); return err },
		func() error { _, err := idx.Reconcile(ctx, root); return err },
		func() error { _, err := idx.File(ctx); return err },
		func() error { _, err := idx.Seal(ctx, root, key.Recipient()); return err },
		func() error { // the oldest that is closed
			all, err := idx.All(ctx)
			if err != nil || len(all) < 2*cameras || !all[0].Complete || idx.Writing(all[0]) {
				return err
			}
			if _, err := idx.RemoveFile(all[0], os.Remove); err != nil {
				return err
			}
			return idx.Delete(ctx, all[0].Camera, all[0].Stream, all[0].Start)
		},
	} {
		others.Go(func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(3 * time.Millisecond):
				}
				if err := do(); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, ErrRootMissing) {
					t.Error(err)
				}
			}
		})
	}
	writers.Wait()
	close(stop)
	others.Wait()
	for range 3 {
		if _, err := idx.Reconcile(ctx, root); err != nil {
			t.Fatal(err)
		}
		if _, err := idx.Seal(ctx, root, key.Recipient()); err != nil {
			t.Fatal(err)
		}
		if _, err := idx.File(ctx); err != nil {
			t.Fatal(err)
		}
		c.tick(WritingWindow)
	}
	files := map[string]bool{}
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, _ error) error {
		files[path] = !d.IsDir()
		return nil
	})
	rows := rowsOf(t, idx)
	for _, r := range rows {
		if !files[r.Path] || r.Duration != seconds*time.Second || r.Analysis != AnalysisVersion || !r.Sealed() || r.Bytes != size(r.Path) || len(r.Activity.VideoKbps) != 2 {
			t.Errorf("%+v, %+v", r, r.Activity)
		}
		delete(files, r.Path)
	}
	for path, file := range files {
		if file {
			t.Errorf("%s has no row", path)
		}
	}
	if len(rows) < cameras {
		t.Errorf("%d rows", len(rows))
	}
}

// A hive that starts again reads the recording being written whole, once.
func TestAfterARestartARecordingIsReadWholeOnce(t *testing.T) {
	data := loud(t, 60, 500)
	moofs, _ := layout(t, data)
	g := newGrowth(t)
	appendTo(t, g.path, data[:moofs[40]])
	g.asWhole(t, "forty seconds")
	again := newGrowth(t)
	again.root, again.path, again.idx.repo = g.root, g.path, g.idx.repo
	appendTo(t, g.path, data[moofs[40]:moofs[50]])
	if _, read := again.asWhole(t, "after the start"); read < int64(moofs[50]) {
		t.Errorf("%d bytes read of %d", read, moofs[50])
	}
	appendTo(t, g.path, data[moofs[50]:])
	if _, read := again.asWhole(t, "a minute later"); read > atMost(int64(len(data)-moofs[50]), int64(moofs[1]-moofs[0]), int64(moofs[0])) {
		t.Errorf("%d bytes read of %d", read, len(data))
	}
}

// What the index remembers is of the recordings being written: it goes when
// they are closed, deleted, or gone with their camera, however many there were.
func TestWhatIsRememberedGoesWithTheRecording(t *testing.T) {
	ctx, c, own := context.Background(), &clock{}, newKey(t)
	idx := newIndex(t, WithClock(c.now), WithOpener((&lockable{key: own}).open))
	root, data := t.TempDir(), buildSegment(t, segmentSpec{seconds: 4, gop: 1, sound: true})
	moofs, _ := layout(t, data)
	path := func(camera, n int) string {
		return filepath.Join(root, fmt.Sprintf("cam_%d", camera), "main", formatFileTime(t0.Add(time.Duration(n)*4*time.Second))+".mp4")
	}
	pass := func(most int) {
		t.Helper()
		if _, err := idx.Reconcile(ctx, root); err != nil {
			t.Fatal(err)
		}
		if n := len(idx.growing); n > most {
			t.Fatalf("%d recordings are remembered; want %d at most", n, most)
		}
		c.tick(time.Minute)
	}
	const cameras, before, recordings = 3, 50, 30
	for camera := range cameras { // an archive without an index: any file could still be written
		for n := range before {
			appendTo(t, path(camera, n), data[:moofs[1]])
		}
	}
	pass(cameras)
	for n := before; n < before+recordings; n++ {
		for camera := range cameras {
			appendTo(t, path(camera, n), data[:moofs[2]])
		}
		pass(cameras + cameras) // the ones before them are not known to be closed yet
		for camera := range cameras {
			appendTo(t, path(camera, n), data[moofs[2]:])
		}
		pass(cameras)
		if len(idx.growing) != cameras {
			t.Fatalf("%d recordings are remembered; want the %d being written", len(idx.growing), cameras)
		}
	}
	// Closed ones that have no row yet are read, and not remembered: a plain
	// one, and one that is sealed, each the newest of its stream.
	for _, sealed := range []bool{false, true} {
		done := filepath.Join(root, fmt.Sprintf("closed_%v", sealed), "main", formatFileTime(t0)+".mp4")
		appendTo(t, done, data)
		if sealed {
			if _, err := SealFile(done, own.Recipient()); err != nil {
				t.Fatal(err)
			}
		} else {
			watched(t, idx, root)
		}
		pass(cameras)
		if so := idx.growing[key(fmt.Sprintf("closed_%v", sealed), "main", t0)]; so != nil {
			t.Errorf("sealed %v: remembered up to %d", sealed, so.next)
		}
	}
	for camera := range cameras {
		appendTo(t, path(camera, before+recordings), data[:moofs[2]])
	}
	pass(cameras)
	last := before + recordings
	if _, err := idx.RemoveFile(Segment{Camera: "cam_0", Stream: "main", Start: t0.Add(time.Duration(last) * 4 * time.Second), Path: path(0, last)}, os.Remove); err != nil {
		t.Fatal(err)
	}
	pass(cameras - 1)
	if err := os.RemoveAll(filepath.Join(root, "cam_1")); err != nil {
		t.Fatal(err)
	}
	pass(cameras - 2)
	pass(0) // the last one is closed now, and still the newest of its stream
	for _, r := range rowsOf(t, idx) {
		if n := r.Start.Sub(t0) / (4 * time.Second); r.Camera == "cam_2" && (r.Analysis != AnalysisVersion || n < before && r.Duration != time.Second || n == before && r.Duration != 4*time.Second) {
			t.Errorf("%+v", r)
		}
	}
}

// A file that a pass reads is not moved meanwhile, as Windows would refuse it:
// the sealer and filing leave it, without an error, and take it the next time.
func TestAFileThatIsReadStaysWhereItIs(t *testing.T) {
	ctx, key, c := context.Background(), newKey(t), &clock{}
	keys := &lockable{key: key}
	path := func(root string) string { return segPath(root, t0) }
	for _, sealed := range []bool{false, true} {
		root := t.TempDir()
		var during func()
		idx := newIndex(t, WithClock(c.now), WithOpener(func(seg Segment) (SegmentFile, error) {
			f, err := keys.open(seg)
			if err == nil && during != nil && seg.Path == path(root) {
				now := during
				during = nil
				now()
			}
			return f, err
		}))
		move := func() int {
			t.Helper()
			n, err := idx.File(ctx)
			if sealed {
				n, err = idx.Seal(ctx, root, key.Recipient())
			}
			if err != nil {
				t.Errorf("sealed %v: %v", sealed, err)
			}
			return n
		}
		writeSegment(t, path(root), 2)
		writeSegment(t, segPath(root, t0.Add(time.Hour)), 2)
		watched(t, idx, root)
		for _, seg := range []time.Time{t0, t0.Add(time.Hour)} { // rows of an earlier reading
			if err := idx.Upsert(ctx, Segment{Camera: "cam_1", Stream: "main", Start: seg, Path: segPath(root, seg), Bytes: 1, Complete: true}); err != nil {
				t.Fatal(err)
			}
		}
		during = func() {
			if sealed {
				writeSegment(t, segPath(root, t0.Add(time.Hour)), 3) // not closed any more
			}
			if n := move(); n != 0 || !exists(path(root)) {
				t.Errorf("sealed %v: %d moved, there still: %v", sealed, n, exists(path(root)))
			}
		}
		if _, err := idx.Reconcile(ctx, root); err != nil {
			t.Fatal(err)
		}
		if tmps, _ := filepath.Glob(filepath.Join(root, "cam_1", "main", ".*")); len(tmps) != 0 {
			t.Errorf("left over: %v", tmps)
		}
		if n := move(); n != 1 || exists(path(root)) || len(idx.inUse) != 0 {
			t.Errorf("sealed %v: %d moved afterwards, there still: %v; in use %v", sealed, n, exists(path(root)), idx.inUse)
		}
	}
}

// A read that does not come back keeps its recording from the sealer and from
// filing. The log says so once it has lasted too long, and once more when the
// recording is sealed or filed after all.
func TestARecordingThatStaysInUseIsTold(t *testing.T) {
	ctx, key := context.Background(), newKey(t)
	for _, want := range []string{"sealed", "filed", "deleted"} {
		t.Run(want, func(t *testing.T) {
			root, c, keys := t.TempDir(), &clock{}, &lockable{key: key}
			path, later := segPath(root, t0), segPath(root, t0.Add(time.Hour))
			entered, release := make(chan struct{}), make(chan struct{})
			var stands atomic.Bool
			var said bytes.Buffer // written by the pass only while the test waits for it
			idx := newIndex(t, WithClock(c.now), WithLogger(slog.New(slog.NewTextHandler(&said, nil))), WithOpener(func(seg Segment) (SegmentFile, error) {
				f, err := keys.open(seg)
				if err != nil || seg.Path != path {
					return f, err
				}
				return whenRead{f, func() {
					if stands.CompareAndSwap(false, true) {
						close(entered)
						<-release
					}
				}}, nil
			}))
			writeSegment(t, path, 2)
			writeSegment(t, later, 2)
			watched(t, idx, root)
			for _, seg := range []time.Time{t0, t0.Add(time.Hour)} { // rows of an earlier reading; the newest is never filed
				if err := idx.Upsert(ctx, Segment{Camera: "cam_1", Stream: "main", Start: seg, Path: segPath(root, seg), Bytes: 1, Complete: true}); err != nil {
					t.Fatal(err)
				}
			}
			move := func() (lines []string) {
				t.Helper()
				said.Reset()
				var err error
				if want == "filed" {
					_, err = idx.File(ctx)
				} else {
					_, err = idx.Seal(ctx, root, key.Recipient())
				}
				if err != nil {
					t.Error(err)
				}
				for line := range strings.Lines(said.String()) {
					if strings.Contains(line, path) {
						lines = append(lines, line)
					}
				}
				return lines
			}
			done := make(chan error, 1)
			go func() { _, err := idx.Reconcile(ctx, root); done <- err }()
			<-entered
			for _, at := range []time.Duration{0, time.Minute, inUseTooLong - time.Second, inUseTooLong, inUseTooLong + time.Minute, 5 * time.Hour} {
				c.tick(at - time.Duration(c.ahead.Load()))
				lines := move()
				switch {
				case at != inUseTooLong && len(lines) != 0:
					t.Errorf("after %v: %q", at, lines)
				case at == inUseTooLong && (len(lines) != 1 || !strings.Contains(lines[0], "level=WARN") || !strings.Contains(lines[0], "for="+inUseTooLong.String())):
					t.Errorf("after %v: %q; want one warning with the time", at, lines)
				}
				if !exists(path) {
					t.Fatalf("after %v: moved while it is read", at)
				}
			}
			if want == "deleted" {
				if _, err := idx.RemoveFile(Segment{Camera: "cam_1", Stream: "main", Start: t0, Path: path}, os.Remove); err != nil {
					t.Fatal(err)
				}
			}
			close(release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			lines := move()
			if want == "deleted" {
				if len(lines) != 0 || len(idx.stuck) != 0 {
					t.Errorf("deleted, and told %q; remembered %v", lines, idx.stuck)
				}
				return
			}
			if len(lines) != 1 || !strings.Contains(lines[0], want+" after all") || exists(path) {
				t.Errorf("read to its end: %q; want one line that it is %s", lines, want)
			}
			if lines := move(); len(lines) != 0 || len(idx.stuck) != 0 {
				t.Errorf("told again: %q; remembered %v", lines, idx.stuck)
			}
		})
	}
}

// toldRecipient is a recipient that says when something is encrypted to it.
type toldRecipient struct {
	age.Recipient
	told func()
}

func (r toldRecipient) Wrap(fileKey []byte) ([]*age.Stanza, error) {
	r.told()
	return r.Recipient.Wrap(fileKey)
}

// Nor does filing move a file that the sealer encrypts.
func TestAFileThatIsSealedStaysWhereItIs(t *testing.T) {
	ctx, root, idx := context.Background(), t.TempDir(), newIndex(t)
	path := segPath(root, t0)
	for _, seg := range []time.Time{t0, t0.Add(time.Hour)} { // the newest one is never filed
		writeSegment(t, segPath(root, seg), 2)
		if err := idx.Upsert(ctx, Segment{Camera: "cam_1", Stream: "main", Start: seg, Path: segPath(root, seg), Bytes: 1, Complete: true}); err != nil {
			t.Fatal(err)
		}
	}
	watched(t, idx, root)
	seals := 0
	to := toldRecipient{newKey(t).Recipient(), func() {
		if seals++; seals > 1 {
			return
		}
		if n, err := idx.File(ctx); n != 0 || err != nil || !exists(path) {
			t.Errorf("%d moved, %v; there still: %v", n, err, exists(path))
		}
	}}
	if n, err := idx.Seal(ctx, root, to); n != 2 || err != nil || seals != 2 {
		t.Errorf("%d sealed, %v; encrypted %d", n, err, seals)
	}
}

// While a recording grows, nothing of it is served for a time behind the end
// that its row says (#272).
func TestNobodyServesMoreOfAGrowingRecording(t *testing.T) {
	for name, data := range oddities(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g, from := newGrowth(t), 0
			camera := filepath.Join(g.root, "cam_a", "main")
			g.path = filepath.Join(camera, filepath.Base(g.path))
			r := NewReader(g.root, OpenPlain)
			for _, to := range []int{len(data) / 3, len(data) / 2, len(data) * 3 / 4, len(data)} {
				appendTo(t, g.path, data[from:to])
				from = to
				row, _ := g.asWhole(t, fmt.Sprintf("%d bytes", to))
				for p := row.Duration; p < 16*time.Second; p += 500 * time.Millisecond {
					if all, pictures, wav := samplesIn(t, r, t0.Add(p), 500*time.Millisecond); all+pictures+wav > 0 {
						t.Errorf("%d of %d bytes: the row says %v, and %d, %d, %d are served from %v", to, len(data), row.Duration, all, pictures, wav, p)
					}
				}
			}
		})
	}
}

// closeRecording ends a recording as the engine does: it writes how long it is into its
// header, in the place of a zero.
func closeRecording(t *testing.T, path string, ms uint32) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, 4096)
	n, _ := f.ReadAt(head, 0)
	if _, err := f.WriteAt(binary.BigEndian.AppendUint32(nil, ms), int64(inside(head[:n], 0, "mvhd")+24)); err != nil {
		t.Fatal(err)
	}
}

// The engine writes the length of a recording into its header when it closes
// it: that is no reason to read it again.
func TestTheEndOfARecordingIsReadOn(t *testing.T) {
	data := loud(t, 40, 900)
	moofs, _ := layout(t, data)
	fragment, header := int64(moofs[1]-moofs[0]), int64(moofs[0])
	g := newGrowth(t)
	appendTo(t, g.path, data[:moofs[36]])
	g.asWhole(t, "thirty-six seconds")
	appendTo(t, g.path, data[moofs[36]:])
	closeRecording(t, g.path, 40_000)
	if row, read := g.asWhole(t, "closed"); row.Duration != 40*time.Second || read > atMost(int64(len(data)-moofs[36]), fragment, header) {
		t.Errorf("%v after %d bytes of %d", row.Duration, read, len(data))
	}
}

// The recordings that the engine writes now are read on, pass after pass, to
// their end and over it.
func TestTheRecordingOfACameraIsReadOn(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	root, cameras := recordCameras(ctx, t)
	idx, whole := newIndex(t), newIndex(t)
	first := map[segKey]*reading{}
	closed := map[string]int{} // recordings by camera, the one being written not counted
	passes := 0
	for again := true; again && ctx.Err() == nil; passes++ {
		again = len(closed) < len(cameras) // one more pass, over their ends
		if _, err := idx.Reconcile(ctx, root); err != nil && !errors.Is(err, ErrRootMissing) {
			t.Fatal(err)
		}
		for k, so := range idx.growing {
			if first[k] == nil {
				first[k] = so
			}
			if first[k] != so {
				t.Errorf("pass %d read a recording of %s again from its beginning, %d bytes", passes, k.camera, so.next)
			}
		}
		time.Sleep(time.Second)
		for _, c := range cameras {
			if files, _ := filepath.Glob(filepath.Join(root, c, "main", "*.mp4")); len(files) > 1 {
				closed[c] = len(files) - 1
			}
		}
	}
	if passes < 8 || len(first) < 2*len(cameras) {
		t.Errorf("%d passes, %d recordings read on: the test shows nothing", passes, len(first))
	}
	seen := map[string]bool{}
	for _, row := range rowsOf(t, idx) {
		if seen[row.Camera] {
			continue // being written
		}
		seen[row.Camera] = true
		want := Segment{Path: row.Path}
		if err := whole.fill(&want); err != nil {
			t.Fatal(err)
		}
		if want = fromRow(toRow(want)); row.Bytes != want.Bytes || row.Duration != want.Duration.Truncate(time.Millisecond) || !reflect.DeepEqual(row.Activity, want.Activity) {
			t.Errorf("%+v, %+v; want %+v, %+v", row, row.Activity, want, want.Activity)
		}
		f, err := os.ReadFile(row.Path)
		if err != nil {
			t.Fatal(err)
		}
		if put := be32(f[inside(f, 0, "mvhd")+24:]); put == 0 {
			t.Errorf("%s has no length in its header: what TestTheEndOfARecordingIsReadOn imitates does not happen", row.Path)
		}
	}
}

// A file that cannot be opened for a moment is read on when it can be.
func TestAFileThatDoesNotOpenIsReadOnLater(t *testing.T) {
	data := loud(t, 30, 900)
	moofs, _ := layout(t, data)
	g := newGrowth(t)
	appendTo(t, g.path, data[:moofs[20]])
	g.asWhole(t, "twenty seconds")
	appendTo(t, g.path, data[moofs[20]:])
	open := g.idx.open
	g.idx.open = func(Segment) (SegmentFile, error) { return nil, errors.New("too many open files") }
	g.pass(t)
	g.said.take()
	g.idx.open = open
	if _, read := g.asWhole(t, "later"); read > atMost(int64(len(data)-moofs[20]), int64(moofs[1]-moofs[0]), int64(moofs[0])) {
		t.Errorf("%d bytes read of %d", read, len(data))
	}
}

// A file that is replaced between the look at it and its opening is another
// one, also when it begins and ends as the one that was read.
func TestAFileReplacedAsItIsOpened(t *testing.T) {
	quietly, loudly := loud(t, 30, 100), loud(t, 30, 9000)
	moofs, _ := layout(t, quietly)
	g := newGrowth(t)
	appendTo(t, g.path, quietly[:moofs[10]])
	g.asWhole(t, "ten seconds")
	appendTo(t, g.path, quietly[moofs[10]:moofs[20]])
	open := g.idx.open
	g.idx.open = func(seg Segment) (SegmentFile, error) {
		g.idx.open = open
		replace(t, g.path, slices.Concat(quietly[:moofs[3]], loudly[moofs[3]:moofs[6]], quietly[moofs[6]:moofs[20]]))
		return open(seg)
	}
	g.asWhole(t, "replaced")
	appendTo(t, g.path, quietly[moofs[20]:])
	g.asWhole(t, "in the end")
}

// Boxes that are no fragments, behind the last one there is, are not walked
// again by every pass.
func TestSmallBoxesAreWalkedOnce(t *testing.T) {
	g := newGrowth(t)
	appendTo(t, g.path, buildSegment(t, segmentSpec{seconds: 2, gop: 1}))
	for range 10 {
		more := bytes.Repeat([]byte{0, 0, 0, 8, 'f', 'r', 'e', 'e'}, 50_000)
		appendTo(t, g.path, more)
		if _, read := g.asWhole(t, "grown"); read > atMost(int64(len(more)), int64(len(more)), 0) {
			t.Fatalf("%d bytes read of %d that were added", read, len(more))
		}
	}
}

// The clock was set back: the recording being written is not the newest of its
// stream by name, and is read on all the same.
func TestARecordingNamedBehindIsReadOn(t *testing.T) {
	data := loud(t, 40, 900)
	moofs, _ := layout(t, data)
	g := newGrowth(t)
	ahead := segPath(g.root, t0.Add(time.Hour))
	writeSegment(t, ahead, 1)
	for k := range 4 {
		appendTo(t, g.path, data[moofs[k*10]*min(k, 1):append(moofs, len(data))[k*10+10]])
		read := g.pass(t)
		if k > 1 && read > atMost(int64(moofs[10]-moofs[0]), int64(moofs[1]-moofs[0]), int64(moofs[0])) {
			t.Errorf("pass %d read %d bytes", k, read)
		}
	}
	if row := rowsOf(t, g.idx)[0]; row.Duration != 40*time.Second {
		t.Errorf("the row says %v", row.Duration)
	}
}

// What a panic left half counted is not gone on with.
func TestAReadingThatFailedInABugIsForgotten(t *testing.T) {
	data := loud(t, 30, 900)
	moofs, _ := layout(t, data)
	g := newGrowth(t)
	appendTo(t, g.path, data[:moofs[10]])
	g.asWhole(t, "ten seconds")
	for _, so := range g.idx.growing {
		so.wave.audio.timescale = 0 // the pictures are counted, then a division by zero
	}
	appendTo(t, g.path, data[moofs[10]:moofs[20]])
	g.pass(t)
	if said := g.said.take(); len(said) != 1 || !strings.Contains(said[0], "divide by zero") {
		t.Fatalf("told %q", said)
	}
	appendTo(t, g.path, data[moofs[20]:])
	if row, _ := g.asWhole(t, "in the end"); row.Duration != 30*time.Second {
		t.Errorf("the row says %v", row.Duration)
	}
}

// A recording that is replaced while the pass reads another one is known for
// a new one, also when it begins and ends as the old one.
func TestAFileReplacedBeforeItsTurn(t *testing.T) {
	quietly, loudly := loud(t, 30, 100), loud(t, 30, 9000)
	moofs, _ := layout(t, quietly)
	g := newGrowth(t)
	others := []string{ // read before it and behind it
		filepath.Join(g.root, "cam_0", "main", filepath.Base(g.path)),
		filepath.Join(g.root, "cam_2", "main", filepath.Base(g.path)),
	}
	grow := func(from, to int) {
		for _, path := range append(others, g.path) {
			appendTo(t, path, quietly[from:to])
		}
	}
	grow(0, moofs[10])
	g.pass(t)
	grow(moofs[10], moofs[20])
	open, replaced := g.idx.open, false
	g.idx.open = func(seg Segment) (SegmentFile, error) {
		if !replaced && seg.Path != g.path {
			replaced = true
			replace(t, g.path, slices.Concat(quietly[:moofs[3]], loudly[moofs[3]:moofs[6]], quietly[moofs[6]:moofs[20]]))
		}
		return open(seg)
	}
	g.pass(t)
	want, _ := ParsePath(g.root, g.path)
	if err := g.whole.fill(&want); err != nil {
		t.Fatal(err)
	}
	for _, row := range rowsOf(t, g.idx) {
		if row.Camera == want.Camera && !reflect.DeepEqual(row.Activity, want.Activity) {
			t.Errorf("the row has the wave %+v; the file %+v", row.Activity, want.Activity)
		}
	}
}
