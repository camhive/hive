package archive

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"runtime"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
)

// What a damaged or crafted recording makes the hive allocate (#272): the
// recordings here are a few kilobytes, so whatever their headers claim, no
// reading of them may take more than smallRead.
const smallRead = 16 << 20

// allocated is how many bytes fn allocates, freed or not.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func wantSmall(t *testing.T, fn func()) {
	t.Helper()
	if n := allocated(fn); n > smallRead {
		t.Errorf("%d MiB allocated for a recording of a few KiB", n>>20)
	}
}

// layout is where the fragments of a segment lie.
func layout(t *testing.T, data []byte) (moofs, mdats []int) {
	t.Helper()
	f := memFile{bytes.NewReader(data)}
	for off := int64(0); off < f.Size(); {
		b, err := boxAt(f, off)
		if err != nil {
			t.Fatal(err)
		}
		switch b.typ {
		case "moof":
			moofs = append(moofs, int(off))
		case "mdat":
			mdats = append(mdats, int(off))
		}
		off += b.size
	}
	return moofs, mdats
}

func put32(data []byte, off int, v uint32) { binary.BigEndian.PutUint32(data[off:], v) }

// inside is the offset of the first box of type typ from off on.
func inside(data []byte, off int, typ string) int {
	return off + bytes.Index(data[off:], []byte(typ)) - 4
}

// insert puts more into data at off, inside the boxes that begin at parents.
func insert(data []byte, off int, more []byte, parents ...int) []byte {
	out := append(append(bytes.Clone(data[:off]), more...), data[off:]...)
	for _, p := range parents {
		put32(out, p, binary.BigEndian.Uint32(out[p:])+uint32(len(more)))
	}
	return out
}

// large is a box header with a 64-bit size.
func large(typ string, size uint64) []byte {
	return binary.BigEndian.AppendUint64(append([]byte{0, 0, 0, 1}, typ...), size)
}

// play reads a stream as the player does, and as its sound button does.
func play(r io.Reader) ([]byte, error) {
	var out bytes.Buffer
	err := CopyPlayable(&out, r)
	return out.Bytes(), err
}

// A box header at the end of a stream claims what the stream does not hold:
// the whole boxes before it are played, and the claim costs nothing.
func TestAClaimedBoxSizeCostsNothing(t *testing.T) {
	const seconds = 3
	good := buildSegment(t, segmentSpec{seconds: seconds, gop: 1, sound: true})
	for name, c := range map[string]struct {
		tail   []byte
		broken bool // told, not only ended
	}{
		"2 GiB":                          {tail: append([]byte{0x80, 0, 0, 0}, "moof"...), broken: true},
		"2 GiB of pictures":              {tail: append([]byte{0x80, 0, 0, 0}, "mdat"...), broken: true},
		"2 GiB, 64-bit":                  {tail: append(large("moof", 1<<31), 1, 2, 3), broken: true},
		"beyond any file, 64-bit":        {tail: large("moof", 1<<62), broken: true},
		"negative, 64-bit":               {tail: large("moof", 1<<63), broken: true},
		"less than its header, 64-bit":   {tail: large("moof", 12)},
		"less than its header":           {tail: append([]byte{0, 0, 0, 4}, "moof"...)},
		"cut inside its header":          {tail: []byte{0, 0, 1}},
		"cut inside its header, 64-bit":  {tail: large("moof", 40)[:11]},
		"cut inside the box":             {tail: append([]byte{0, 0, 1, 0}, "moof..."...)},
		"to the end, which is not there": {tail: append([]byte{0, 0, 0, 0}, "moof"...)},
	} {
		t.Run(name, func(t *testing.T) {
			in := append(bytes.Clone(good), c.tail...)
			var got, wav []byte
			var err, soundErr error
			wantSmall(t, func() { got, err = play(bytes.NewReader(in)) })
			wantSmall(t, func() { wav, soundErr = AudioWAV(bytes.NewReader(in)) })
			if d, derr := FMP4Duration(got); derr != nil || d != seconds*time.Second {
				t.Errorf("%v played, %v; want the %d s before the damage", d, derr, seconds)
			}
			if (err != nil) != c.broken || (soundErr != nil) != c.broken {
				t.Errorf("play: %v, sound: %v; want an error: %v", err, soundErr, c.broken)
			}
			if !c.broken && len(wav) != 44+seconds*64 {
				t.Errorf("%d bytes of sound", len(wav))
			}
		})
	}
}

// zeros is a stream of n zero bytes, and how much of it was read.
type zeros struct{ n, read int64 }

func (z *zeros) Read(p []byte) (int, error) {
	n := min(int64(len(p)), z.n-z.read)
	if n == 0 {
		return 0, io.EOF
	}
	clear(p[:n])
	z.read += n
	return int(n), nil
}

// Size 0 means "to the end": of a long stream only as much is held as the
// box may have.
func TestABoxToTheEndOfALongStreamIsNotHeld(t *testing.T) {
	const long = 256 << 20
	rest := &zeros{n: long}
	in := io.MultiReader(bytes.NewReader(append([]byte{0, 0, 0, 0}, "ftyp"...)), rest)
	wantSmall(t, func() {
		if _, err := AudioWAV(in); err == nil {
			t.Error("no error")
		}
	})
	if rest.read > smallRead {
		t.Errorf("read %d MiB of a header", rest.read>>20)
	}
}

// damaged is one thing done to a recording of ten seconds, in its sixth.
type damaged struct {
	do     func(t *testing.T, data []byte, moof, mdat int) []byte
	broken bool // told by an error, not only ended there
	plays  int  // seconds, 5 if not said
}

// runClaims makes the first run of a fragment claim 20 million samples
// without a byte for any of them.
func runClaims(_ *testing.T, data []byte, moof, _ int) []byte {
	trun := inside(data, moof, "trun")
	put32(data, trun+8, 0x000001) // a data offset, and nothing per sample
	put32(data, trun+12, 20e6)
	return data
}

func damages() map[string]damaged {
	size := func(box string, v uint32) func(*testing.T, []byte, int, int) []byte {
		return func(_ *testing.T, data []byte, moof, _ int) []byte {
			put32(data, inside(data, moof, box), v)
			return data
		}
	}
	cutAt := func(n int) func(*testing.T, []byte, int, int) []byte {
		return func(_ *testing.T, data []byte, _, mdat int) []byte { return data[:mdat+n] }
	}
	return map[string]damaged{
		"pictures of 2 GiB":         {do: size("mdat", 1<<31)},
		"pictures of 4 GiB":         {do: size("mdat", 1<<32-1)},
		"a header of 2 GiB":         {do: size("moof", 1<<31)},
		"pictures of 4 bytes":       {do: size("mdat", 4)},
		"pictures to the end":       {do: size("mdat", 0), plays: 6},
		"cut inside a header":       {do: cutAt(5)},
		"cut inside the pictures":   {do: cutAt(12)},
		"a run beyond its track":    {do: size("trun", 1<<20), broken: true},
		"a track beyond its header": {do: size("traf", 1<<20), broken: true},
		"a run of 2 bytes":          {do: size("trun", 2), broken: true},
		"more samples than it has": {broken: true, do: func(_ *testing.T, data []byte, moof, _ int) []byte {
			put32(data, inside(data, moof, "trun")+12, 5) // of 12 bytes each, and there are two
			return data
		}},
		"a run without a count": {do: size("trun", 12), broken: true},
		"a header of 2 MiB": {broken: true, do: func(_ *testing.T, data []byte, moof, _ int) []byte {
			free := append(binary.BigEndian.AppendUint32(nil, 2<<20), "free"...)
			return insert(data, moof+8, append(free, make([]byte, 2<<20-8)...), moof)
		}},
		// The library's own bound looks for the count behind a short header.
		"20 million samples, 64-bit": {broken: true, do: func(t *testing.T, data []byte, moof, mdat int) []byte {
			data = runClaims(t, data, moof, mdat)
			trun := inside(data, moof, "trun")
			head := large("trun", uint64(binary.BigEndian.Uint32(data[trun:]))+8)
			data = insert(data, trun, head[:8], moof, inside(data, moof, "traf"))
			copy(data[trun:], head)
			return data
		}},
		"20 million samples": {do: runClaims, broken: true},
		"64-bit, beyond the file": {do: func(_ *testing.T, data []byte, _, mdat int) []byte {
			copy(data[mdat:], large("mdat", 1<<40))
			return data
		}},
		"64-bit, less than its header": {do: func(_ *testing.T, data []byte, _, mdat int) []byte {
			copy(data[mdat:], large("mdat", 12))
			return data
		}},
	}
}

// A recording damaged in its sixth second plays the five before it. What is
// there and cannot be read is told by an error; a box that runs past the end
// of the file is what every recording cut off has, and ends it.
func TestADamagedRecordingPlaysUpToTheDamage(t *testing.T) {
	for name, d := range damages() {
		t.Run(name, func(t *testing.T) {
			data := buildSegment(t, segmentSpec{seconds: 10, gop: 1, sound: true, payload: 100})
			moofs, mdats := layout(t, data)
			root := t.TempDir()
			putSegment(t, root, t0, d.do(t, data, moofs[5], mdats[5]))
			r := NewReader(root, OpenPlain)

			var got []byte
			var err error
			wantSmall(t, func() {
				body, serr := r.Span(context.Background(), "cam_1", "main", t0, time.Minute)
				if serr != nil {
					t.Fatal(serr)
				}
				defer func() { _ = body.Close() }()
				got, err = play(body)
			})
			if (err != nil) != d.broken {
				t.Errorf("error %v, want one: %v", err, d.broken)
			}
			// One sample waits for the length that the next one gives it.
			want := time.Duration(max(d.plays, 5)) * time.Second
			if l, lerr := FMP4Duration(got); lerr != nil || l < want-time.Second || l > want {
				t.Errorf("%v played, %v; want the %v before the damage", l, lerr, want)
			}
			wantSmall(t, func() { // a seek behind the damage walks over it
				if body, err := r.Span(context.Background(), "cam_1", "main", t0.Add(8*time.Second), time.Second); err == nil {
					_, _ = io.Copy(io.Discard, body)
					_ = body.Close()
				}
			})
			wantSmall(t, func() { // the detector's reading of an earlier recording
				for _, err := range r.SyncSamples(context.Background(), "cam_1", "main", t0, t0.Add(time.Minute)) {
					_ = err
				}
			})
		})
	}
}

// A damaged recording in the middle of a span is left at the damage, the
// next one follows in its own time, and the log says so. One that is whole,
// and the last one, which the engine may still write, are not told.
func TestTheLogTellsWhichRecordingDoesNotPlayToItsEnd(t *testing.T) {
	info := func(n uint64) *mtxi {
		return &mtxi{StreamID: [16]byte{1}, SegmentNumber: n, DTS: int64(n) * int64(10*time.Second)}
	}
	seg := func(n uint64) []byte { return buildSegment(t, segmentSpec{info: info(n), seconds: 10, gop: 1}) }
	for name, c := range map[string]struct {
		damaged int // which of three; -1: none
		told    bool
	}{"whole": {damaged: -1}, "the second": {damaged: 1, told: true}, "the last": {damaged: 2}} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for n := range 3 {
				data := seg(uint64(n))
				if n == c.damaged {
					_, mdats := layout(t, data)
					put32(data, mdats[5], 1<<31)
				}
				putSegment(t, root, t0.Add(time.Duration(n)*10*time.Second), data)
			}
			var log bytes.Buffer
			r := NewReader(root, OpenPlain, WithReaderLogger(slog.New(slog.NewTextHandler(&log, nil))))
			got := readAll(t, r, t0, time.Minute)
			want := 30 * time.Second // the lost seconds are a longer picture
			if c.damaged == 2 {
				want = 25 * time.Second
			}
			if d, err := FMP4Duration(got); err != nil || d != want {
				t.Errorf("%v played, %v; want %v", d, err, want)
			}
			told := bytes.Contains(log.Bytes(), []byte(formatFileTime(t0.Add(10*time.Second))))
			if told != c.told || !told && log.Len() > 0 {
				t.Errorf("log: %q", log.String())
			}
		})
	}
}

// The index reads every recording by itself, without anybody playing it.
func TestTheIndexReadsADamagedRecordingCheaply(t *testing.T) {
	for name, d := range damages() {
		t.Run(name, func(t *testing.T) {
			data := buildSegment(t, segmentSpec{seconds: 10, gop: 1, sound: true, payload: 100})
			moofs, mdats := layout(t, data)
			data = d.do(t, data, moofs[5], mdats[5])
			wantSmall(t, func() {
				_, _ = FMP4Duration(data)
				_, _ = ActivityOf(data)
			})
		})
	}
}

// Runs that all claim the same bytes: a few kilobytes on the disk, gigabytes
// in the answer.
func TestSamplesDoNotShareTheirBytes(t *testing.T) {
	const runs, size = 1000, 1 << 20
	pictures := make([]byte, size)
	copy(pictures, []byte{0, 0, 0, 1, 0x65})
	var part seekablebuffer.Buffer
	p := fmp4.Part{Tracks: []*fmp4.PartTrack{{ID: 1, Samples: []*fmp4.Sample{{Duration: 90, Payload: pictures}}}}}
	if err := p.Marshal(&part); err != nil {
		t.Fatal(err)
	}
	frag := part.Bytes()
	trun := inside(frag, 0, "trun")
	run := bytes.Clone(frag[trun : trun+int(binary.BigEndian.Uint32(frag[trun:]))])
	grown := insert(frag, trun, bytes.Repeat(run, runs), 0, inside(frag, 0, "traf"))
	root := t.TempDir()
	putSegment(t, root, t0, append(buildSegment(t, segmentSpec{seconds: 1, gop: 1}), grown...))
	if n := allocated(func() {
		body, err := NewReader(root, OpenPlain).Span(context.Background(), "cam_1", "main", t0, time.Minute)
		if err != nil {
			return
		}
		defer func() { _ = body.Close() }()
		if _, err := io.Copy(io.Discard, body); err == nil {
			t.Error("played without an error")
		}
	}); n > smallRead {
		t.Errorf("%d MiB allocated for a recording of 1 MiB", n>>20)
	}
}

// Boxes in boxes without end: every level costs the parser a path as long as
// it is deep.
func TestBoxesInBoxesWithoutEndAreRefused(t *testing.T) {
	nest := func(typ string, levels int) []byte {
		out := make([]byte, 0, levels*8)
		for l := levels; l > 0; l-- {
			out = append(binary.BigEndian.AppendUint32(out, uint32(l*8)), typ...)
		}
		return out
	}
	const levels = 10_000
	seg := buildSegment(t, segmentSpec{seconds: 1, gop: 1})
	moofs, _ := layout(t, seg)

	head := bytes.Clone(seg[:moofs[0]])
	head = insert(head, inside(head, 0, "mdia"), nest("mdia", levels), inside(head, 0, "moov"), inside(head, 0, "trak"))
	frag := nest("traf", levels)
	frag = append(append(binary.BigEndian.AppendUint32(nil, uint32(8+len(frag))), "moof"...), frag...)
	frag = append(frag, 0, 0, 0, 8, 'm', 'd', 'a', 't')

	for name, data := range map[string][]byte{"in the header": append(head, seg[moofs[0]:]...), "in a fragment": append(bytes.Clone(seg), frag...)} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			putSegment(t, root, t0, data)
			wantSmall(t, func() {
				body, err := NewReader(root, OpenPlain).Span(context.Background(), "cam_1", "main", t0.Add(time.Second), time.Second)
				if err == nil {
					_, err = io.Copy(io.Discard, body)
					_ = body.Close()
				}
				if err == nil {
					t.Error("read without an error")
				}
			})
			wantSmall(t, func() { _, _ = ActivityOf(data) })
		})
	}
}

// A camera of 32 Mbit/s with a keyframe every 20 seconds: a seek to just
// before the next one needs all of them, and gets them.
func TestALongGroupOfLargePicturesPlays(t *testing.T) {
	if testing.Short() {
		t.Skip("80 MB of pictures")
	}
	root := t.TempDir()
	putSegment(t, root, t0, buildSegment(t, segmentSpec{seconds: 20, gop: 20, payload: 2_000_000, sound: true}))
	body, err := NewReader(root, OpenPlain).Span(context.Background(), "cam_1", "main", t0.Add(19*time.Second), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = body.Close() }()
	got, err := play(body)
	if err != nil || len(got) < 80_000_000 {
		t.Fatalf("%d bytes played, %v; want the whole group of pictures", len(got), err)
	}
}

// The header's user data is read box by box, whatever is in it.
func TestARunInTheUserDataCostsNothing(t *testing.T) {
	seg := buildSegment(t, segmentSpec{info: &mtxi{}, seconds: 1, gop: 1})
	run := append([]byte{0, 0, 0, 20}, "trun\x00\x00\x00\x01\x01\x31\x2d\x00\x00\x00\x00\x00"...) // 20 million samples
	udta := inside(seg, 0, "udta")
	root := t.TempDir()
	putSegment(t, root, t0, insert(seg, udta+8, run, inside(seg, 0, "moov"), udta))
	wantSmall(t, func() {
		if body, err := NewReader(root, OpenPlain).Span(context.Background(), "cam_1", "main", t0, time.Second); err == nil {
			_ = body.Close()
			t.Error("no error")
		}
	})
}

// A box as large as its bound is read, one byte more is not.
func TestReadBoxTakesABoxUpToItsBound(t *testing.T) {
	const limit = 100
	for _, c := range []struct {
		size uint32 // in the header
		len  int
		ok   bool
	}{{limit, limit, true}, {limit + 1, limit + 1, false}, {0, limit, true}, {0, limit + 1, false}} {
		in := append(append(binary.BigEndian.AppendUint32(nil, c.size), "mdat"...), make([]byte, c.len-8)...)
		box, typ, err := readBox(bytes.NewReader(in), limit)
		if (err == nil) != c.ok || c.ok && (typ != "mdat" || !bytes.Equal(box, in)) {
			t.Errorf("size %d of %d bytes: %d bytes of %q, %v", c.size, c.len, len(box), typ, err)
		}
	}
}

// A box is not one when its 64-bit size leaves its own header out.
func TestReadBoxRefusesASizeBelowItsHeader(t *testing.T) {
	if box, _, err := readBox(bytes.NewReader(large("mdat", 12)), 100); err == nil {
		t.Errorf("%d bytes and no error", len(box))
	}
}

// longFile is a segment that goes on with zeros after what is in head.
type longFile struct {
	head []byte
	size int64
}

func (f longFile) Size() int64 { return f.size }
func (longFile) Close() error  { return nil }
func (f longFile) ReadAt(p []byte, off int64) (int, error) {
	clear(p)
	if off < int64(len(f.head)) {
		copy(p, f.head[off:])
	}
	return len(p), nil
}

// A fragment that the file does hold, larger than the engine records one.
func TestAFragmentOverItsBoundIsNotRead(t *testing.T) {
	seg := buildSegment(t, segmentSpec{seconds: 1, gop: 1})
	moofs, mdats := layout(t, seg)
	put32(seg, mdats[0], 1<<30)
	wantSmall(t, func() {
		if _, _, err := nextFragment(longFile{head: seg, size: 2 << 30}, int64(moofs[0])); err == nil {
			t.Error("no error")
		}
	})
}

// A recording that is whole and longer than the span has left is not told,
// also behind a damaged one.
func TestOnlyTheDamagedRecordingIsTold(t *testing.T) {
	root := t.TempDir()
	for n, seconds := range []int{10, 12, 10} { // the second runs on past the name of the third
		data := buildSegment(t, segmentSpec{seconds: seconds, gop: 1,
			info: &mtxi{StreamID: [16]byte{1}, SegmentNumber: uint64(n), DTS: int64(n) * int64(10*time.Second)}})
		if n == 0 {
			_, mdats := layout(t, data)
			put32(data, mdats[5], 1<<31)
		}
		putSegment(t, root, t0.Add(time.Duration(n)*10*time.Second), data)
	}
	var log bytes.Buffer
	readAll(t, NewReader(root, OpenPlain, WithReaderLogger(slog.New(slog.NewTextHandler(&log, nil)))), t0, 21*time.Second)
	if n := bytes.Count(log.Bytes(), []byte("\n")); n != 1 {
		t.Errorf("%d lines: %s", n, log.String())
	}
}

// A run that claims a sample more, with no byte left behind it: the library
// then says "end of file", which is not the end of the footage.
func TestAShortRunIsNotTheEndOfTheFootage(t *testing.T) {
	data := buildSegment(t, segmentSpec{seconds: 10, gop: 1})
	moofs, mdats := layout(t, data)
	put32(data, inside(data, moofs[5], "trun")+12, 3)
	put32(data, mdats[5], 8)
	root := t.TempDir()
	putSegment(t, root, t0, data)
	body, err := NewReader(root, OpenPlain).Span(context.Background(), "cam_1", "main", t0, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = body.Close() }()
	if _, err := play(body); err == nil {
		t.Error("the footage ended without a word")
	}
}
