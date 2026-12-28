package archive

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"

	"github.com/camhive/hive/internal/store"
	"github.com/camhive/hive/internal/video"
)

// What a recording claims about its times and its samples (#272), read as
// the index, the player, the sound button and an export read it.

// mebibyte is the unit of the bounds below.
const mebibyte = 1 << 20

// peak is how much of the heap is in use at most while fn runs, over what is
// in use before.
func peak(fn func()) uint64 {
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	before, most := m.HeapAlloc, m.HeapAlloc
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
				runtime.ReadMemStats(&m)
				most = max(most, m.HeapAlloc)
			}
		}
	}()
	fn()
	close(stop)
	<-done
	return most - before
}

// with is data and then the fragments of parts.
func with(t testing.TB, data []byte, parts ...fmp4.Part) []byte {
	t.Helper()
	var buf seekablebuffer.Buffer
	for _, p := range parts {
		if err := p.Marshal(&buf); err != nil {
			t.Fatal(err)
		}
	}
	return append(bytes.Clone(data), buf.Bytes()...)
}

// run is a fragment of n video samples of dur ticks each, from base on; none
// is a sync sample.
func run(base uint64, n int, dur uint32, payload []byte) fmp4.Part {
	pt := &fmp4.PartTrack{ID: 1, BaseTime: base}
	for range n {
		pt.Samples = append(pt.Samples, &fmp4.Sample{Duration: dur, IsNonSyncSample: true, Payload: payload})
	}
	return fmp4.Part{Tracks: []*fmp4.PartTrack{pt}}
}

// indexed is the row the index makes of a segment.
func indexed(t *testing.T, data []byte) Segment {
	t.Helper()
	root := t.TempDir()
	putSegment(t, root, t0, data)
	i := newIndex(t)
	if _, err := i.Reconcile(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	all, err := i.All(context.Background())
	if err != nil || len(all) != 1 {
		t.Fatalf("%+v, %v; want one row", all, err)
	}
	return all[0]
}

// runsOf is a fragment of n runs of per samples each, of one byte and no
// time, that begins at the tenth second.
func runsOf(t *testing.T, n, per int) []byte {
	frag := with(t, nil, run(900000, 1, 1, []byte{1}))
	trun, traf := inside(frag, 0, "trun"), inside(frag, 0, "traf")
	data := make([]byte, 0, 12+4*per)
	data = binary.BigEndian.AppendUint32(data, 0x201)
	data = binary.BigEndian.AppendUint32(data, uint32(per))
	one := func(off int) []byte {
		b := binary.BigEndian.AppendUint32(bytes.Clone(data), uint32(off))
		b = append(b, bytes.Repeat([]byte{0, 0, 0, 1}, per)...)
		return append(append(binary.BigEndian.AppendUint32(nil, uint32(8+len(b))), "trun"...), b...)
	}
	head := bytes.Clone(frag[:trun])
	body := trun + n*len(one(0)) + 8
	for k := range n {
		head = append(head, one(body+k*per)...)
	}
	put32(head, 0, uint32(len(head)))
	put32(head, traf, uint32(len(head)-traf))
	mdat := append(binary.BigEndian.AppendUint32(nil, 8+uint32(n*per)), "mdat"...)
	return append(append(head, mdat...), make([]byte, n*per)...)
}

// broken are recordings of ten seconds with a fragment behind them that no
// recording has.
func broken(t *testing.T) map[string][]byte {
	good := buildSegment(t, segmentSpec{seconds: 10, gop: 1, sound: true})
	pic := []byte{0, 0, 0, 1, 0x41}
	return map[string][]byte{
		"a decode time far ahead":           with(t, good, run(1<<52, 1, 90000, pic)),
		"a negative decode time":            with(t, good, run(1<<63|5, 1, 90000, pic)),
		"a picture of thirteen hours, once": with(t, good, run(900000, 2, math.MaxUint32, pic)),
		"many pictures of thirteen hours":   with(t, good, run(900000, 1000, math.MaxUint32, pic)),
		"more pictures than a second has":   with(t, good, run(900000, maxFragmentSamples+1, 1, pic)),
		"more runs than tracks":             append(bytes.Clone(good), runsOf(t, maxRuns+1, 1)...),
		"runs that are too much together":   append(bytes.Clone(good), runsOf(t, 2, maxFragmentSamples/2+1)...),
	}
}

// The index reads every recording by itself. What follows the damage is not
// in the row, and what it claims costs nothing.
func TestTheRowOfARecordingThatLiesEndsAtTheLie(t *testing.T) {
	for name, data := range broken(t) {
		t.Run(name, func(t *testing.T) {
			var row Segment
			wantSmall(t, func() { row = indexed(t, data) })
			if row.Duration != 10*time.Second || row.Activity == nil || len(row.Activity.VideoKbps) != 1 {
				t.Errorf("row of %v with %+v; want the 10 s before the lie, in one step", row.Duration, row.Activity)
			}
			if d, err := FMP4Duration(data); d != row.Duration || !errors.Is(err, ErrDamaged) {
				t.Errorf("the headers alone say %v, %v", d, err)
			}
		})
	}
}

// As much of a recording as a fragment may have is no damage.
func TestAFullFragmentIsRead(t *testing.T) {
	good := buildSegment(t, segmentSpec{seconds: 10, gop: 1})
	row := indexed(t, with(t, good, run(900000, maxFragmentSamples, 90, []byte{0, 0, 0, 1, 0x41})))
	if want := 10*time.Second + fromTrackUnits(90*maxFragmentSamples, 90000); row.Duration != want.Truncate(time.Millisecond) {
		t.Errorf("row of %v; want %v", row.Duration, want)
	}
}

// What the timeline shows of a damaged recording is what the player plays.
func TestTheRowOfADamagedRecordingIsWhatPlays(t *testing.T) {
	for name, d := range damages() {
		t.Run(name, func(t *testing.T) {
			data := buildSegment(t, segmentSpec{seconds: 10, gop: 1, sound: true, payload: 100})
			moofs, mdats := layout(t, data)
			data = d.do(t, data, moofs[5], mdats[5])
			root := t.TempDir()
			putSegment(t, root, t0, data)
			body, err := NewReader(root, OpenPlain).Span(context.Background(), "cam_1", "main", t0, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = body.Close() }()
			got, err := play(body)
			if d.broken != errors.Is(err, ErrDamaged) {
				t.Errorf("played with %v; damaged: %v", err, d.broken)
			}
			played, err := FMP4Duration(got)
			if err != nil {
				t.Fatal(err)
			}
			if row := indexed(t, data); row.Duration != played || played != time.Duration(max(d.plays, 5))*time.Second {
				t.Errorf("row of %v, and %v play", row.Duration, played)
			}
		})
	}
}

// A damaged recording is read once, not at every pass of the index.
func TestADamagedRecordingIsReadOnce(t *testing.T) {
	root := t.TempDir()
	putSegment(t, root, t0, runClaims(t, buildSegment(t, segmentSpec{seconds: 1, gop: 1}), 0, 0))
	var log bytes.Buffer
	i := newIndex(t, WithLogger(slog.New(slog.NewTextHandler(&log, nil))))
	for range 3 {
		if _, err := i.Reconcile(context.Background(), root); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(log.String(), "damaged"); n == 0 || strings.Count(log.String(), "\n") != 1 {
		t.Errorf("log: %q; want one line that tells it", log.String())
	}
}

// A file without a row is asked for its length by a deletion: it is never
// longer than a recording can be, and never ends before it begins.
func TestADeletionIsNotLedByAClaim(t *testing.T) {
	for name, tc := range map[string]struct {
		data     []byte
		from, to time.Duration
		want     int
	}{
		"far ahead, a day after":    {broken(t)["many pictures of thirteen hours"], 20 * time.Second, time.Minute, 0},
		"far ahead, its own second": {broken(t)["many pictures of thirteen hours"], 9 * time.Second, time.Minute, 1},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeld(t)
			h.put(t, "", t0, t0.Add(30*time.Minute), tc.data)
			h.closed(t)
			if held := h.in(t, t0.Add(tc.from), t0.Add(tc.to)); len(held) != tc.want {
				t.Errorf("%+v; want %d", held, tc.want)
			}
		})
	}
}

// longGOP is a recording of which only the first picture is a sync sample.
// Its fragments are made as they are read, so that it is neither on the disk
// nor in memory.
type longGOP struct {
	head, frag []byte
	seconds    int64
}

func newLongGOP(t *testing.T, seconds, payload int) *longGOP {
	spec := segmentSpec{seconds: 1, gop: 1, payload: payload, sound: true}
	one := buildSegment(t, spec)
	return &longGOP{head: one, frag: with(t, nil, fmp4.Part{Tracks: segmentSpec{gop: 2, payload: payload, sound: true}.tracksAt(1)}), seconds: int64(seconds) - 1}
}

func (f *longGOP) Size() int64  { return int64(len(f.head)) + f.seconds*int64(len(f.frag)) }
func (f *longGOP) Close() error { return nil }
func (f *longGOP) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) && off < f.Size() {
		var c int
		if off < int64(len(f.head)) {
			c = copy(p[n:], f.head[off:])
		} else {
			k, at := (off-int64(len(f.head)))/int64(len(f.frag)), (off-int64(len(f.head)))%int64(len(f.frag))
			const moofMost = 1024 // the decode times lie in here
			if at < moofMost {
				moof := bytes.Clone(f.frag[:moofMost])
				first := bytes.Index(moof, []byte("tfdt")) + 8
				second := first + bytes.Index(moof[first:], []byte("tfdt")) + 8
				binary.BigEndian.PutUint64(moof[first:], uint64(k+1)*90000)
				binary.BigEndian.PutUint64(moof[second:], uint64(k+1)*8000)
				c = copy(p[n:], moof[at:])
			} else {
				c = copy(p[n:], f.frag[at:])
			}
		}
		n, off = n+c, off+int64(c)
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// opened gives f for the only segment of an archive.
func opened(t *testing.T, f SegmentFile) *Reader {
	root := t.TempDir()
	putSegment(t, root, t0, []byte("made as it is read"))
	return NewReader(root, func(Segment) (SegmentFile, error) { return f, nil })
}

// A camera of 50 Mbit/s that sends a keyframe a minute: whoever looks at the
// last second of the minute needs all pictures of it, 375 MB. They come, in
// their order and all due when the span begins, and nobody holds them.
func TestALongGroupOfPicturesIsNotHeld(t *testing.T) {
	if testing.Short() {
		t.Skip("reads 1 GB")
	}
	const seconds, payload = 60, 3_125_000
	r := opened(t, newLongGOP(t, seconds, payload))
	span := func(start time.Duration) io.ReadCloser {
		body, err := r.Span(context.Background(), "cam_1", "main", t0.Add(start), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	var samples, shown int
	var end uint64
	var wav []byte
	most := peak(func() {
		body := span((seconds - 1) * time.Second)
		defer func() { _ = body.Close() }()
		var video videoCount
		if err := CopyPlayable(&video, body); err != nil {
			t.Fatal(err)
		}
		samples, shown, end = video.samples, video.shown, video.end
		sound := span((seconds - 1) * time.Second)
		defer func() { _ = sound.Close() }()
		var err error
		if wav, err = AudioWAV(sound); err != nil {
			t.Fatal(err)
		}
	})
	if samples != 2*seconds || shown != 2 || end != 90000 {
		t.Errorf("%d pictures, %d of them shown until %d; want %d, 2, 90000", samples, shown, end, 2*seconds)
	}
	if len(wav) != 44+64+64*(seconds-1) { // this camera's sound has no sync samples either
		t.Errorf("%d bytes of sound", len(wav))
	}
	t.Logf("%d MiB at most", most/mebibyte)
	if most > 160*mebibyte {
		t.Errorf("%d MiB held at once; the second has 6", most/mebibyte)
	}
}

// videoCount counts the pictures of a stream written to it, and drops them.
type videoCount struct {
	samples, shown int
	end            uint64
}

func (c *videoCount) Write(p []byte) (int, error) { // CopyPlayable writes whole fragments
	if string(p[4:8]) != "moof" {
		return len(p), nil
	}
	parts, err := decodeParts(p)
	if err != nil {
		return 0, err
	}
	for _, part := range parts {
		for _, t := range part.Tracks {
			if t.BaseTime < c.end {
				return 0, errors.New("decode times go back")
			}
			c.end = t.BaseTime
			for _, s := range t.Samples {
				c.samples++
				if c.end += uint64(s.Duration); s.Duration > 0 {
					c.shown++
				}
			}
		}
	}
	return len(p), nil
}

// A group of pictures goes out in several fragments as in one: the player
// is given the same samples at the same times.
func TestPicturesBeforeTheSpanAreTheSameInSeveralFragments(t *testing.T) {
	const seconds, payload = 20, 2_000_000 // 80 MB
	r := opened(t, newLongGOP(t, seconds, payload))
	for _, start := range []time.Duration{19 * time.Second, 18500 * time.Millisecond, 18700 * time.Millisecond} {
		body, err := r.Span(context.Background(), "cam_1", "main", t0.Add(start), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		var video videoCount
		if err := CopyPlayable(&video, body); err != nil {
			t.Error(err)
		}
		_ = body.Close()
		if video.samples < 38 || video.shown < 2 || video.end < 40000 || video.end > 90000+45000 {
			t.Errorf("from %v: %+v", start, video)
		}
	}
}

// The pictures and the sound before the span are due when the first of their
// own track in the span is, which need not be when the span begins.
func TestPicturesBeforeTheSpanAreDueWithTheFirstInIt(t *testing.T) {
	r := opened(t, newLongGOP(t, 20, 2_000_000))
	answer := readAll(t, r, t0.Add(18700*time.Millisecond), time.Second)
	moofs, _ := layout(t, answer)
	before := map[int]int{}
	for k, off := range moofs {
		end := len(answer)
		if k+1 < len(moofs) {
			end = moofs[k+1]
		}
		parts, err := decodeParts(answer[off:end])
		if err != nil {
			t.Fatal(err)
		}
		for _, pt := range parts[0].Tracks {
			for k, s := range pt.Samples {
				if s.Duration > 0 {
					break
				}
				before[pt.ID]++
				if want := map[int]uint64{1: 27000, 2: 2400}[pt.ID]; pt.BaseTime != want { // 0.3 s
					t.Errorf("track %d, sample %d due at %d; want %d", pt.ID, k, pt.BaseTime, want)
				}
			}
		}
	}
	if before[1] != 38 || before[2] != 38 { // 19 s, two a second
		t.Errorf("samples before the span: %v", before)
	}
}

// A span can begin after the last picture of a recording, with the next one
// that continues it: the long group before it is not needed, and no reason to
// say that nothing was recorded.
func TestALongGroupBeforeTheNextRecordingIsNoEnd(t *testing.T) {
	f := newLongGOP(t, 20, 2_000_000)
	r := opened(t, f)
	next := memFile{bytes.NewReader(buildSegment(t, segmentSpec{seconds: 2, gop: 1, sound: true}))}
	putSegment(t, r.root, t0.Add(20*time.Second), []byte("made as it is read"))
	r.open = func(s Segment) (SegmentFile, error) {
		if s.Start.Equal(t0) {
			return f, nil
		}
		return next, nil
	}
	if d, err := FMP4Duration(readAll(t, r, t0.Add(19700*time.Millisecond), time.Second)); err != nil || d != 1300*time.Millisecond {
		t.Errorf("%v, %v; want the first second of the next recording, which begins 0.3 s into the span", d, err)
	}
}

// What a deletion reads of a recording is its headers, whatever else lies
// between them; so does tools/sizing.
func TestTheHeadersOfARecordingAreAllItReads(t *testing.T) {
	good := buildSegment(t, segmentSpec{seconds: 4, gop: 1})
	moofs, _ := layout(t, good)
	free := append(append(binary.BigEndian.AppendUint32(nil, 2*mebibyte), "free"...), make([]byte, 2*mebibyte-8)...)
	f := &countingFile{SegmentFile: memFile{bytes.NewReader(insert(good, moofs[2], free))}}
	if d, err := lengthByHeaders(f); err != nil || d != 4*time.Second || f.n > 10_000 {
		t.Errorf("%v after %d bytes, %v", d, f.n, err)
	}
	f.n = 0
	if d, err := FMP4SampleDurations(f); err != nil || len(d) != 8 || f.n > 10_000 {
		t.Errorf("%d samples after %d bytes, %v", len(d), f.n, err)
	}
}

// Samples that are never due in the span, or never over, are not collected:
// neither those before it, through all segments of a recording, nor those in
// it that take no time.
func TestSamplesWithoutEndAreNotHeld(t *testing.T) {
	if testing.Short() {
		t.Skip("reads 300 MB")
	}
	pic := make([]byte, 5_000_000)
	head := buildSegment(t, segmentSpec{gop: 1, sound: true})
	for name, tc := range map[string]struct {
		frag   []byte
		start  time.Duration
		played bool
	}{
		"before the span":         {with(t, nil, run(0, 2, 0, pic)), time.Second, false},
		"in it, and taking none":  {with(t, nil, run(0, 2, 0, pic)), 0, true},
		"many, before the span":   {with(t, nil, run(0, 4000, 0, pic[:2000])), time.Second, false},
		"many in it, taking none": {with(t, nil, run(0, 4000, 0, pic[:2000])), 0, true},
		"tiny, and taking none":   {with(t, nil, run(0, 4000, 0, pic[:4])), 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := &longGOP{head: append(bytes.Clone(head), tc.frag...), frag: tc.frag, seconds: 30}
			r := opened(t, still{f})
			var err error
			most := peak(func() {
				var body io.ReadCloser
				if body, err = r.Span(context.Background(), "cam_1", "main", t0.Add(tc.start), 10*time.Second); err == nil {
					defer func() { _ = body.Close() }()
					err = CopyPlayable(&videoCount{}, body) // which reads each fragment, so none is over the bounds
				}
			})
			if tc.played != (err == nil) || !tc.played && !errors.Is(err, ErrNoFootage) {
				t.Errorf("read with %v", err)
			}
			t.Logf("%d MiB at most", most/mebibyte)
			if most > 160*mebibyte {
				t.Errorf("%d MiB held at once", most/mebibyte)
			}
		})
	}
}

// still is a longGOP whose decode times do not move.
type still struct{ *longGOP }

func (f still) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) && off < f.Size() {
		c := 0
		if h := int64(len(f.head)); off < h {
			c = copy(p[n:], f.head[off:])
		} else {
			c = copy(p[n:], f.frag[(off-h)%int64(len(f.frag)):])
		}
		n, off = n+c, off+int64(c)
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// faulty is a segment whose reading fails in a way nobody thought of, from
// offset at on.
type faulty struct {
	SegmentFile
	at int64
}

func (f faulty) ReadAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > f.at {
		panic("nobody thought of this")
	}
	return f.SegmentFile.ReadAt(p, off)
}

// A bug met in one recording ends the reading of that recording, says which
// one it was, and nothing else: in a goroutine of its own it would end the
// hive.
func TestAPanicInOneRecordingIsItsDamage(t *testing.T) {
	data := buildSegment(t, segmentSpec{seconds: 10, gop: 1, sound: true})
	moofs, _ := layout(t, data)
	for name, at := range map[string]int64{"in its header": 0, "in its sixth second": int64(moofs[5])} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			putSegment(t, root, t0, data)
			open := func(s Segment) (SegmentFile, error) { return faulty{memFile{bytes.NewReader(data)}, at}, nil }
			var log bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&log, nil))
			told := func(what string) {
				if !strings.Contains(log.String(), formatFileTime(t0)) || !strings.Contains(log.String(), "nobody thought of this") {
					t.Errorf("%s: log %q", what, log.String())
				}
				log.Reset()
			}
			r := NewReader(root, open, WithReaderLogger(logger))

			body, err := r.Span(context.Background(), "cam_1", "main", t0, time.Minute)
			if err == nil {
				_, err = play(body)
				_ = body.Close()
			}
			if !errors.Is(err, ErrDamaged) {
				t.Errorf("play: %v", err)
			}
			told("play")

			err = nil
			for _, e := range r.SyncSamples(context.Background(), "cam_1", "main", t0, t0.Add(time.Minute)) {
				err = errors.Join(err, e)
			}
			if !errors.Is(err, ErrDamaged) {
				t.Errorf("pictures: %v", err)
			}
			told("pictures")

			i := newIndex(t, WithOpener(open), WithLogger(logger))
			if rep, err := i.Reconcile(context.Background(), root); err != nil || rep.Added != 1 {
				t.Errorf("index: %+v, %v", rep, err)
			}
			if n := strings.Count(log.String(), "level=ERROR"); n != 1 {
				t.Errorf("index: told %d times", n)
			}
			told("index")
			if d := i.lengthOf(logger, Segment{Path: filepath.Join(root, "cam_1", "main", formatFileTime(t0)+".mp4")}); d != 0 {
				t.Errorf("length: %v", d)
			}
			told("length")
		})
	}
}

// It may be a bug of this version: the next run of the hive reads the
// recording again, and until then it is told once and is as long as its
// headers say, so that a deletion takes it.
func TestARecordingThatFailedInABugIsReadAgainByTheNextRun(t *testing.T) {
	data := buildSegment(t, segmentSpec{seconds: 10, gop: 1, sound: true, payload: 5000})
	root := t.TempDir()
	putSegment(t, root, t0, data)
	bug, reads := true, 0
	open := WithOpener(func(seg Segment) (SegmentFile, error) {
		reads++
		data, err := os.ReadFile(seg.Path)
		f := SegmentFile(memFile{bytes.NewReader(data)})
		if bug {
			f = whole{f}
		}
		return f, err
	})
	var log bytes.Buffer
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	var i *Index
	pass := func() Segment {
		if _, err := i.Reconcile(context.Background(), root); err != nil {
			t.Fatal(err)
		}
		return rowsOf(t, i)[0]
	}
	start := func() { i = NewIndex(st, open, WithLogger(slog.New(slog.NewTextHandler(&log, nil)))) }
	start()
	pass()
	pass()
	if row := pass(); row.Duration != 10*time.Second || row.Activity != nil || reads != 2 { // the whole, and its headers
		t.Errorf("%+v after %d reads", row, reads)
	}
	putSegment(t, root, t0, append(data, 0, 0, 0, 8, 'f', 'r', 'e', 'e')) // it is still being written
	if row := pass(); row.Bytes != int64(len(data)+8) || reads != 4 {
		t.Errorf("grown: %+v after %d reads", row, reads)
	}
	if s := log.String(); strings.Count(s, "level=ERROR") != 1 || strings.Count(s, "\n") != 1 || !strings.Contains(s, "goroutine") {
		t.Errorf("log %q; want one error with its stack", s)
	}
	bug = false
	if start(); pass().Activity == nil {
		t.Error("the next run did not read it")
	}
}

// whole is a segment that fails when more of it than headers is read.
type whole struct{ SegmentFile }

func (f whole) ReadAt(p []byte, off int64) (int, error) {
	if len(p) > 5000 {
		panic("nobody thought of this")
	}
	return f.SegmentFile.ReadAt(p, off)
}

// The code that takes the pictures is not the recording's: its panic is
// its own.
func TestAPanicOfTheReadersUserIsNotCaught(t *testing.T) {
	root := t.TempDir()
	putSegment(t, root, t0, buildSegment(t, segmentSpec{seconds: 1, gop: 1}))
	defer func() {
		if recover() == nil {
			t.Error("caught")
		}
	}()
	for range NewReader(root, OpenPlain).SyncSamples(context.Background(), "cam_1", "main", t0, t0.Add(time.Minute)) {
		panic("the user's")
	}
}

// The bounds of checkBoxes, at them and one over.
func TestBoxesAreCheckedAgainstTheirBounds(t *testing.T) {
	frag := with(t, nil, run(0, 2, 45000, []byte{0, 0, 0, 1, 0x41})) // a run of 36 bytes: 12 and two samples
	claims := func(n uint32) []byte {
		out := bytes.Clone(frag)
		put32(out, inside(out, 0, "trun")+12, n)
		return out
	}
	within := func(typ string, levels int) []byte { // the innermost lies levels deep
		var out []byte
		for range levels {
			out = append(append(binary.BigEndian.AppendUint32(nil, uint32(8+len(out))), typ...), out...)
		}
		return out
	}
	many := func(n int) []byte { return bytes.Repeat(within("free", 1), n) }
	at := func(v uint64) []byte { return with(t, nil, run(v, 1, 1, []byte{1})) }
	for name, tc := range map[string]struct{ last, over []byte }{
		"samples of a run": {claims(9), claims(10)},
		"nesting":          {within("traf", maxNesting), within("traf", maxNesting+1)},
		"boxes":            {many(maxBoxes), many(maxBoxes + 1)},
		"runs":             {runsOf(t, maxRuns, 1), runsOf(t, maxRuns+1, 1)},
		"samples together": {runsOf(t, 2, maxFragmentSamples/2), runsOf(t, 2, maxFragmentSamples/2+1)},
		"decode time":      {at(maxDecodeTime - 1), at(maxDecodeTime)},
	} {
		if err := checkBoxes(tc.last); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if err := checkBoxes(tc.over); !errors.Is(err, ErrDamaged) {
			t.Errorf("%s: one over the bound: %v", name, err)
		}
	}
	if err := checkBoxes(slices.Clip(frag[:len(frag)-1])); !errors.Is(err, ErrDamaged) {
		t.Errorf("a box beyond the bytes there are: %v", err)
	}
}

// A fragment with nothing wrong but that its header is stuffed with empty
// boxes: each costs the hive far more than its eight bytes, and no other
// bound counts them.
func TestAHeaderOfNothingButBoxesIsRefused(t *testing.T) {
	stuffed := func(n int) []byte {
		frag := with(t, nil, run(0, 2, 45000, []byte{0, 0, 0, 1, 0x41}))
		size := binary.BigEndian.Uint32(frag)
		trun := inside(frag, 0, "trun")
		put32(frag, trun+16, binary.BigEndian.Uint32(frag[trun+16:])+uint32(8*n)) // where its samples begin
		put32(frag, 0, size+uint32(8*n))
		return slices.Concat(frag[:size], bytes.Repeat([]byte{0, 0, 0, 8, 'f', 'r', 'e', 'e'}, n), frag[size:])
	}
	if _, err := decodeParts(stuffed(100)); err != nil {
		t.Errorf("a hundred: %v", err)
	}
	if _, err := decodeParts(stuffed(1000)); !errors.Is(err, ErrDamaged) {
		t.Errorf("a thousand: %v", err)
	}
}

// The longest fragment the engine is told to write is within the bound, of
// any camera there is: 120 pictures a second and sound in packets of 1 ms.
// Who raises video.RecordPart has to raise maxFragmentSamples.
func TestAFragmentOfTheEngineIsWithinTheBound(t *testing.T) {
	part := video.RecordPart.Seconds()
	pictures, sound := run(0, int(120*part), 750, []byte{0, 0, 0, 1, 0x41}), run(0, int(1000*part), 8, []byte{1, 2})
	sound.Tracks[0].ID = 2
	pictures.Tracks = append(pictures.Tracks, sound.Tracks...)
	frag := with(t, nil, pictures)
	if parts, err := decodeParts(frag); err != nil || len(parts) != 1 {
		t.Errorf("%v of recording are refused: %v", video.RecordPart, err)
	}
}

// A sample that begins in the middle of the one before it shares its bytes,
// however few they are together.
func TestSamplesThatOverlapAreRefused(t *testing.T) {
	p := run(0, 1, 1, []byte{1, 2, 3, 4})
	p.Tracks = append(p.Tracks, &fmp4.PartTrack{ID: 2, Samples: []*fmp4.Sample{{Duration: 1, Payload: []byte{5, 6, 7, 8}}}})
	frag := with(t, nil, p)
	if _, err := decodeParts(frag); err != nil {
		t.Fatal(err)
	}
	second := inside(frag, inside(frag, 0, "trun")+8, "trun")
	put32(frag, second+16, binary.BigEndian.Uint32(frag[second+16:])-1)
	if _, err := decodeParts(frag); !errors.Is(err, ErrDamaged) {
		t.Errorf("read with %v", err)
	}
}

// What reaches the sound button and the player is checked there too.
func TestTheReadersOfAStreamCheckIt(t *testing.T) {
	good := buildSegment(t, segmentSpec{seconds: 3, gop: 1, sound: true})
	moofs, mdats := layout(t, good)
	free := func(n int) []byte {
		return append(append(binary.BigEndian.AppendUint32(nil, uint32(n)), "free"...), make([]byte, n-8)...)
	}
	if _, err := AudioWAV(bytes.NewReader(insert(good, moofs[1]+8, free(2*mebibyte), moofs[1]))); err == nil {
		t.Error("a moof of 2 MiB was read for its sound")
	}
	ftyp := int(binary.BigEndian.Uint32(good))
	if row := indexed(t, insert(good, ftyp+8, free(2*mebibyte), ftyp)); row.Duration != 0 {
		t.Errorf("the row of a recording with a header of 2 MiB, which does not play: %+v", row)
	}
	short := with(t, nil, run(0, 1, 1, []byte{1}))
	put32(short, inside(short, 0, "tfhd"), 8) // the rest of it is a box of its own
	binary.BigEndian.PutUint64(short[inside(short, 0, "tfhd")+8:], 8<<32|0x66726565)
	if _, _, err := nextMoof(memFile{bytes.NewReader(short)}, 0); !errors.Is(err, ErrDamaged) {
		t.Errorf("a run of no track was read with %v", err)
	}
	if _, err := AudioWAV(bytes.NewReader(insert(good, ftyp, append(free(600<<10), free(600<<10)...)))); err == nil {
		t.Error("a header of 1.2 MiB was read")
	}
	claims := damages()["20 million samples, 64-bit"].do(t, bytes.Clone(good), moofs[1], mdats[1])
	wantSmall(t, func() {
		if _, err := play(bytes.NewReader(claims)); err != nil {
			t.Error(err)
		}
	})
	wantSmall(t, func() {
		if _, err := FMP4SampleDurations(memFile{bytes.NewReader(claims)}); !errors.Is(err, ErrDamaged) {
			t.Errorf("tools/sizing read it with %v", err)
		}
	})
	for what, data := range map[string][]byte{
		"a moof of 2 MiB":                insert(good, moofs[1]+8, free(2*mebibyte), moofs[1]),
		"something else for the samples": oddities(t)["something else for the samples"],
	} {
		if samples, err := FMP4SampleDurations(memFile{bytes.NewReader(data)}); !errors.Is(err, ErrDamaged) {
			t.Errorf("%s: %d samples, %v", what, len(samples), err)
		}
	}
}

// A minute of sound has a few megabytes, whatever a recording says it is.
func TestSoundWithoutEndIsRefused(t *testing.T) {
	good := buildSegment(t, segmentSpec{gop: 1, sound: true})
	frag := with(t, nil, fmp4.Part{Tracks: []*fmp4.PartTrack{{ID: 2, Samples: []*fmp4.Sample{{Payload: make([]byte, 8*mebibyte)}}}}})
	in := append(make([]io.Reader, 0, 10), bytes.NewReader(good))
	for range 9 {
		in = append(in, bytes.NewReader(frag))
	}
	if wav, err := AudioWAV(io.MultiReader(in...)); !errors.Is(err, ErrDamaged) {
		t.Errorf("%d bytes, %v", len(wav), err)
	}
	if wav, err := AudioWAV(io.MultiReader(bytes.NewReader(good), bytes.NewReader(frag))); err != nil {
		t.Errorf("%d bytes, %v", len(wav), err)
	}
}

// Boxes of eight bytes in a sealed recording: they are read from a chunk
// that is decrypted once.
func TestSmallBoxesInASealedRecordingAreCheap(t *testing.T) {
	id := newKey(t)
	data := buildSegment(t, segmentSpec{seconds: 2, gop: 1})
	moofs, _ := layout(t, data)
	data = insert(data, moofs[1], bytes.Repeat([]byte{0, 0, 0, 8, 'f', 'r', 'e', 'e'}, 100_000))
	path := filepath.Join(t.TempDir(), "a.mp4")
	writeFile(t, path, data)
	sealed, err := SealFile(path, id.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	f, err := OpenSealed(sealed, id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if n := allocated(func() {
		if b, err := findBox(f, int64(moofs[1]), "moof"); err != nil {
			t.Error(b, err)
		}
	}); n > 8*mebibyte {
		t.Errorf("%d MiB allocated to walk 800 KB", n/mebibyte)
	}

	// The same bytes as in clear, however they are asked for.
	for _, r := range [][2]int64{{0, 8}, {chunkBytes - 4, 8}, {chunkBytes, 8}, {chunkBytes - 8, 8}, {5, 3 * chunkBytes}, {int64(len(data)) - 8, 8},
		{int64(len(data)) - 4, 8}, {int64(len(data)), 8}, {int64(len(data)) + 1, 8}, {-1, 8}} {
		want, got := make([]byte, r[1]), make([]byte, r[1])
		n, werr := -1, error(nil)
		if r[0] >= 0 {
			n, werr = bytes.NewReader(data).ReadAt(want, r[0])
		}
		m, gerr := f.ReadAt(got, r[0])
		if r[0] >= 0 && r[0] <= int64(len(data)) && (m != n || !bytes.Equal(got, want)) || (m < len(got)) != (gerr != nil) || r[0] < 0 && gerr == nil {
			t.Errorf("%d bytes at %d: %d, %v; want %d, %v", r[1], r[0], m, gerr, n, werr)
		}
	}
}

// A sealed recording can be damaged too: what does not decrypt is damage,
// and what comes before it plays; the row goes on as far as the headers can
// be read, as a seek does. A key that does not fit is none.
func TestADamagedSealIsDamage(t *testing.T) {
	id := newKey(t)
	data := buildSegment(t, segmentSpec{seconds: 10, gop: 1, payload: 20_000})
	path := filepath.Join(t.TempDir(), "a.mp4")
	writeFile(t, path, data)
	path, err := SealFile(path, id.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	seal, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	flip := func(at int) []byte {
		out := bytes.Clone(seal)
		out[at] ^= 1
		return out
	}
	for name, tc := range map[string]struct {
		seal  []byte
		key   *age.X25519Identity
		plays time.Duration
		row   time.Duration
		err   error
	}{
		"whole":               {seal, id, 10 * time.Second, 10 * time.Second, nil},
		"a chunk":             {flip(len(seal) / 2), id, 4 * time.Second, 5 * time.Second, ErrDamaged},
		"cut off":             {seal[:len(seal)-100], id, 0, 0, ErrDamaged},
		"cut in its header":   {seal[:50], id, 0, 0, ErrDamaged},
		"sealed to other key": {seal, newKey(t), 0, 0, nil},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			putSegment(t, root, t0, tc.seal)
			open := func(s Segment) (SegmentFile, error) { return OpenSealed(s.Path, tc.key) }
			body, err := NewReader(root, open).Span(context.Background(), "cam_1", "main", t0, time.Minute)
			var got []byte
			if err == nil {
				got, err = play(body)
				_ = body.Close()
			}
			if errors.Is(err, ErrDamaged) != (tc.err != nil) || (err == nil) != (tc.plays == 10*time.Second) {
				t.Errorf("play: %v; want %v", err, tc.err)
			}
			if d, _ := FMP4Duration(got); d != tc.plays {
				t.Errorf("%v played; want %v", d, tc.plays)
			}
			i := newIndex(t, WithOpener(open))
			if _, err := i.Reconcile(context.Background(), root); err != nil {
				t.Fatal(err)
			}
			if all, err := i.All(context.Background()); err != nil || len(all) != 1 || all[0].Duration != tc.row {
				t.Errorf("rows %+v, %v; want %v", all, err, tc.row)
			}
		})
	}
}

// A disk that fails for a moment is not the recording's damage: its row
// has no length until the whole file can be read.
func TestADiskThatFailsGivesNoShortRow(t *testing.T) {
	root := t.TempDir()
	putSegment(t, root, t0, buildSegment(t, segmentSpec{seconds: 10, gop: 1}))
	fails := true
	i := newIndex(t, WithOpener(func(s Segment) (SegmentFile, error) {
		f, err := OpenPlain(s)
		if fails {
			f = cutDisk{f}
		}
		return f, err
	}))
	for _, want := range []time.Duration{0, 10 * time.Second} {
		_, _ = i.Reconcile(context.Background(), root)
		all, err := i.All(context.Background())
		if err != nil || len(all) != 1 || all[0].Duration != want || (all[0].Analysis == AnalysisVersion) != (want > 0) {
			t.Errorf("rows %+v, %v; want %v", all, err, want)
		}
		fails = false
	}
}

// The same for a sealed recording: only what does not decrypt is damage. A
// closed file stands for a disk that does not answer.
func TestADiskThatFailsUnderASealIsNoDamage(t *testing.T) {
	id := newKey(t)
	path := filepath.Join(t.TempDir(), "a.mp4")
	writeFile(t, path, buildSegment(t, segmentSpec{seconds: 2, gop: 1, payload: 50_000})) // four chunks
	path, err := SealFile(path, id.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	f, err := OpenSealed(path, id)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err := f.ReadAt(make([]byte, 8), 0); err == nil || errors.Is(err, ErrDamaged) {
		t.Errorf("read with %v", err)
	}
}

// cutDisk reads the first half of what it is asked for.
type cutDisk struct{ SegmentFile }

func (f cutDisk) ReadAt(p []byte, off int64) (int, error) {
	n, _ := f.SegmentFile.ReadAt(p[:len(p)/2], off)
	return n, &os.PathError{Op: "read", Path: "a.mp4", Err: errors.New("input/output error")}
}

// Damage right behind the span is not the span's: the app asks for what the
// row says there is, and plays on behind the damage when that has ended.
func TestDamageBehindTheSpanDoesNotBreakIt(t *testing.T) {
	data := buildSegment(t, segmentSpec{seconds: 10, gop: 1, sound: true})
	moofs, _ := layout(t, data)
	root := t.TempDir()
	putSegment(t, root, t0, runClaims(t, data, moofs[5], 0))
	for length, broken := range map[time.Duration]bool{4 * time.Second: false, 5 * time.Second: false, 6 * time.Second: true} {
		body, err := NewReader(root, OpenPlain).Span(context.Background(), "cam_1", "main", t0, length)
		if err != nil {
			t.Fatal(err)
		}
		got, err := play(body)
		_ = body.Close()
		if d, _ := FMP4Duration(got); (err != nil) != broken || d != min(length, 5*time.Second) {
			t.Errorf("%v asked for: %v, %v", length, d, err)
		}
	}
}

// The end of the last recording is told too, once another one follows it,
// also one after the span. The newest, which the engine may still write, is
// not, unless it is sealed.
func TestTheLastRecordingOfASpanIsToldToo(t *testing.T) {
	cut := buildSegment(t, segmentSpec{seconds: 10, gop: 1})
	cut = cut[:len(cut)-3]
	for name, tc := range map[string]struct {
		later, sealed, told bool
	}{"the newest": {}, "one follows later": {later: true, told: true}, "sealed": {sealed: true, told: true}} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			putSegment(t, root, t0, cut)
			open := OpenPlain
			if tc.later {
				putSegment(t, root, t0.Add(time.Hour), cut)
			}
			if tc.sealed {
				id := newKey(t)
				if _, err := SealFile(filepath.Join(root, "cam_1", "main", formatFileTime(t0)+".mp4"), id.Recipient()); err != nil {
					t.Fatal(err)
				}
				open = func(s Segment) (SegmentFile, error) { return OpenSealed(s.Path, id) }
			}
			var log bytes.Buffer
			readAll(t, NewReader(root, open, WithReaderLogger(slog.New(slog.NewTextHandler(&log, nil)))), t0, time.Minute)
			if strings.Contains(log.String(), formatFileTime(t0)) != tc.told {
				t.Errorf("log: %q", log.String())
			}
		})
	}
}

// The engine makes a file before it writes to it: that is no damage, and a
// span that reaches it ends there.
func TestAFileJustBegunIsNoDamage(t *testing.T) {
	root := t.TempDir()
	putSegment(t, root, t0, buildSegment(t, segmentSpec{seconds: 10, gop: 1}))
	putSegment(t, root, t0.Add(10*time.Second), nil)
	r := NewReader(root, OpenPlain)
	if d, err := FMP4Duration(readAll(t, r, t0, time.Minute)); err != nil || d != 10*time.Second {
		t.Errorf("%v, %v", d, err)
	}
	if _, err := r.Span(context.Background(), "cam_1", "main", t0.Add(11*time.Second), time.Second); !errors.Is(err, ErrNoFootage) {
		t.Errorf("a span in it: %v", err)
	}
}

// A picture of an event whose reading fails in the hive is a picture that
// cannot be read, and no more.
func TestAPanicInAThumbnailIsItsDamage(t *testing.T) {
	root := t.TempDir()
	seg := Segment{Camera: "cam_1", Stream: "main", Start: t0, Path: filepath.Join(root, "cam_1", "main", formatFileTime(t0)+".mp4")}
	writeFile(t, thumbnailPath(seg, 7), []byte{0xff, 0xd8, 0xff})
	open := func(s Segment) (SegmentFile, error) {
		return faulty{memFile{bytes.NewReader([]byte{0xff, 0xd8, 0xff})}, 0}, nil
	}
	if _, err := NewReader(root, open).Thumbnail("cam_1", "main", t0, 7); !errors.Is(err, ErrDamaged) {
		t.Errorf("read with %v", err)
	}
}
