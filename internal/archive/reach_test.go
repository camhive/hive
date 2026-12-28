package archive

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
)

// moved is a recording of ten seconds, picture and sound, with the decode
// times of each second as at says; sound false leaves a second's sound out.
func moved(t *testing.T, at func(second int, base uint64, sound bool) uint64) []byte {
	t.Helper()
	var buf seekablebuffer.Buffer
	spec := segmentSpec{gop: 1, sound: true, payload: 100}
	for s := range 10 {
		tracks := spec.tracksAt(s)
		tracks[0].BaseTime = at(s, tracks[0].BaseTime, false)
		tracks[1].BaseTime = at(s, tracks[1].BaseTime, true)
		if err := (fmp4.Part{Tracks: tracks}).Marshal(&buf); err != nil {
			t.Fatal(err)
		}
	}
	return append(buildSegment(t, segmentSpec{gop: 1, sound: true}), buf.Bytes()...)
}

// Whatever its decode times do, a recording has one length, and nothing of it
// plays after that: a deletion of any time that plays takes the file, with its
// row and without (#281), and one of a time behind its end does not.
func TestADeletionTakesWhateverPlays(t *testing.T) {
	video := func(from int, by int64) func(int, uint64, bool) uint64 {
		return func(s int, base uint64, sound bool) uint64 {
			if s < from || sound {
				return base
			}
			return uint64(int64(base) + by)
		}
	}
	both := func(from int, seconds float64) func(int, uint64, bool) uint64 {
		return func(s int, base uint64, sound bool) uint64 {
			if s < from {
				return base
			}
			return uint64(int64(base) + int64(seconds*map[bool]float64{true: 8000, false: 90000}[sound]))
		}
	}
	sec := time.Second
	for name, tc := range map[string]struct {
		at    func(int, uint64, bool) uint64
		row   time.Duration
		after []time.Duration // more places to look at than the first 25 seconds
	}{
		"as recorded":                     {video(0, 0), 10 * sec, nil},
		"a tick back":                     {video(5, -1), 10 * sec, nil},
		"a second back":                   {video(5, -90000), 10 * sec, nil},
		"two seconds back":                {video(5, -180000), 10 * sec, nil},
		"4.4 seconds back":                {video(5, -400000), 10 * sec, nil},
		"two seconds back, the sound too": {both(5, -2), 9500 * time.Millisecond, nil},
		"three seconds ahead":             {both(5, 3), 13 * sec, nil},
		"six hours ahead":                 {both(5, 6*3600), 6*time.Hour + 10*sec, []time.Duration{time.Hour, 6*time.Hour + 7*sec}},
		"a day ahead":                     {both(5, 25*3600), 5 * sec, []time.Duration{25*time.Hour + 7*sec}},
		"the sound goes on alone": {func(s int, base uint64, sound bool) uint64 {
			return min(base, map[bool]uint64{true: base, false: 4 * 90000}[sound])
		}, 10 * sec, nil},
		"the sound goes on alone for longer": {func(s int, base uint64, sound bool) uint64 { return base * map[bool]uint64{true: 2, false: 1}[sound] }, 19 * sec, nil},
		"to and fro":                         {func(s int, base uint64, _ bool) uint64 { return base * uint64(s%2) }, 28 * sec, nil},
	} {
		t.Run(name, func(t *testing.T) {
			data := moved(t, tc.at)
			indexedOnly, never := newHeld(t), newHeld(t)
			for _, h := range []*heldAt{indexedOnly, never} {
				h.put(t, "", t0, t0.Add(30*time.Minute), data)
				h.closed(t)
			}
			if _, err := indexedOnly.idx.Reconcile(context.Background(), indexedOnly.root); err != nil {
				t.Fatal(err)
			}
			row := rowsOf(t, indexedOnly.idx)[0]
			if d := row.Duration - tc.row; d.Abs() > time.Millisecond {
				t.Errorf("the row says %v; want %v", row.Duration, tc.row)
			}
			r := NewReader(indexedOnly.root, OpenPlain)
			for s := range time.Duration(25) {
				tc.after = append(tc.after, s*sec)
			}
			for _, from := range tc.after {
				for _, length := range []time.Duration{sec, 30 * sec} {
					played, heard := playsFor(t, r, t0.Add(from), length)
					if from+max(played, heard) > row.Duration+time.Millisecond && heard > 0 {
						t.Errorf("from %v: %v of picture, %v of all play, after the end of the row, %v", from, played, heard, row.Duration)
					}
					for with, h := range map[string]*heldAt{"a row": indexedOnly, "no row": never} {
						held := h.in(t, t0.Add(from), t0.Add(from+length))
						if want := from < row.Duration; (len(held) == 1) != want || played > 0 && !want {
							t.Errorf("with %s, a deletion from %v for %v takes %+v; %v of it play", with, from, length, held, played)
						}
					}
				}
			}
		})
	}
}

// playsFor is how long the pictures of a span are, and all of it, whatever
// ends it.
func playsFor(t *testing.T, r *Reader, start time.Time, length time.Duration) (pictures, all time.Duration) {
	t.Helper()
	body, err := r.Span(context.Background(), "cam_a", "main", start, length)
	if errors.Is(err, ErrNoFootage) || errors.Is(err, ErrDamaged) {
		return 0, 0
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = body.Close() }()
	var whole bytes.Buffer
	if _, err := whole.ReadFrom(body); err != nil && !errors.Is(err, ErrDamaged) {
		t.Fatal(err)
	}
	video, err := play(bytes.NewReader(whole.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if pictures, err = FMP4Duration(video); err == nil {
		all, err = FMP4Duration(whole.Bytes())
	}
	if err != nil {
		t.Fatal(err)
	}
	return pictures, max(pictures, all)
}

// By its headers a recording is never shorter than by its samples, whatever
// is damaged in it: a file without a row is held at least as far as it plays.
func TestTheHeadersNeverSayLessThanTheRow(t *testing.T) {
	for name, d := range damages() {
		data := buildSegment(t, segmentSpec{seconds: 10, gop: 1, sound: true, payload: 100})
		moofs, mdats := layout(t, data)
		data = d.do(t, data, moofs[5], mdats[5])
		if row, heads := indexed(t, data).Duration, time.Duration(0); row > 0 {
			if heads, _ = FMP4Duration(data); heads < row {
				t.Errorf("%s: the headers say %v, the row %v", name, heads, row)
			}
		}
	}
}

// What no engine writes, and what the length is all the same.
func TestTheLengthOfOddRuns(t *testing.T) {
	good := buildSegment(t, segmentSpec{seconds: 10, gop: 1})
	pic := []byte{0, 0, 0, 1, 0x41}
	stranger := run(900000, 1, 90000, pic)
	stranger.Tracks[0].ID = 7
	long := run(0, 23, 3600*90000, pic) // 23 hours, and each one steps back
	const day = 24 * 3600 * 90000
	for name, tc := range map[string]struct {
		data   []byte
		want   time.Duration
		broken bool
	}{
		"a track the header does not name": {with(t, good, stranger), 10 * time.Second, true},
		"no samples, an hour on":           {with(t, good, run(3600*90000, 0, 0, nil), run(900000, 1, 90000, pic)), 11 * time.Second, false},
		"longer than a day by steps back":  {with(t, good, long, long, long), maxSegment, false},
		"a last picture of 2^32-1 ticks":   {with(t, good, run(900000, 1, 1<<32-1, pic)), 13*time.Hour + 15*time.Minute + 31858833333*time.Nanosecond, false},
		"up to the last second of a day":   {with(t, good, run(day-180000, 1, 90000, pic)), maxSegment - time.Second, false},
		"up to its last tick":              {with(t, good, run(day-90001, 1, 90000, pic)), maxSegment - 11111, false},
		"a whole day":                      {with(t, good, run(day-90000, 1, 90000, pic)), 10 * time.Second, true},
	} {
		if d, err := FMP4Duration(tc.data); (d-tc.want).Abs() > 1 || errors.Is(err, ErrDamaged) != tc.broken {
			t.Errorf("%s: %v, %v; want %v", name, d, err, tc.want)
		}
	}
}

// What steps back behind the first picture has no step of its own in the
// profile: it counts in the first one, and nothing is made for it.
func TestTheProfileOfARecordingThatStepsBehindItsBeginning(t *testing.T) {
	data := moved(t, func(s int, base uint64, sound bool) uint64 {
		if s == 0 {
			return base + 20*map[bool]uint64{true: 8000, false: 90000}[sound]
		}
		return base
	})
	var a Activity
	var err error
	wantSmall(t, func() { a, err = ActivityOf(data) })
	if err != nil || len(a.VideoKbps) != 1 || len(a.SoundDB) != 1 {
		t.Fatalf("%+v, %v; want one step", a, err)
	}
	if want, _ := ActivityOf(moved(t, func(_ int, base uint64, _ bool) uint64 { return base })); a.VideoKbps[0] <= want.VideoKbps[0] {
		t.Errorf("%v kbit/s of ten seconds in one; without the step %v", a.VideoKbps, want.VideoKbps)
	}
}
