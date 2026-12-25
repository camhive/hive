package archive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
)

// syncSamples reads the sync samples of cam_1's main stream: their times
// relative to t0, and the errors met.
func syncSamples(t *testing.T, r *Reader, from, to time.Duration) (at []time.Duration, errs []error) {
	t.Helper()
	for s, err := range r.SyncSamples(t.Context(), "cam_1", "main", t0.Add(from), t0.Add(to)) {
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if c, ok := s.Codec.(*codecs.H264); !ok || len(c.SPS) == 0 || len(s.Payload) != 6 || s.Payload[4] != 0x65 {
			t.Errorf("sample at %v: %T of %d bytes", s.At, s.Codec, len(s.Payload))
		}
		at = append(at, s.At.Sub(t0))
	}
	return at, errs
}

func seconds(s ...int) (out []time.Duration) {
	for _, n := range s {
		out = append(out, time.Duration(n)*time.Second)
	}
	return out
}

func TestSyncSamplesOfASpan(t *testing.T) {
	root := t.TempDir()
	putSegment(t, root, t0, buildSegment(t, segmentSpec{seconds: 10, gop: 2, sound: true}))
	putSegment(t, root, t0.Add(10*time.Second), buildSegment(t, segmentSpec{seconds: 10, gop: 5}))
	r := NewReader(root, OpenPlain)
	for _, c := range []struct {
		from, to time.Duration
		want     []time.Duration
	}{
		{0, 20 * time.Second, seconds(0, 2, 4, 6, 8, 10, 15)},
		{4 * time.Second, 15 * time.Second, seconds(4, 6, 8, 10)}, // from counts, to does not
		{4*time.Second + 1, 15*time.Second + 1, seconds(6, 8, 10, 15)},
		{16 * time.Second, time.Minute, nil},
		{-time.Hour, 0, nil},
	} {
		if got, errs := syncSamples(t, r, c.from, c.to); !slices.Equal(got, c.want) || errs != nil {
			t.Errorf("%v to %v: %v, %v, want %v", c.from, c.to, got, errs, c.want)
		}
	}
	for range r.SyncSamples(t.Context(), "cam_2", "main", t0, t0.Add(time.Hour)) {
		t.Error("a sample of a camera without footage")
	}
}

func TestSyncSamplesOfASegmentBeingWrittenEndWhereItIsWhole(t *testing.T) {
	root := t.TempDir()
	whole := buildSegment(t, segmentSpec{seconds: 6, gop: 1})
	putSegment(t, root, t0, whole[:len(whole)-3])
	if got, errs := syncSamples(t, NewReader(root, OpenPlain), 0, time.Hour); !slices.Equal(got, seconds(0, 1, 2, 3, 4)) || errs != nil {
		t.Errorf("%v, %v", got, errs)
	}
}

// One segment that cannot be read is told, and the ones after it are read:
// the caller decides whether to go on.
func TestSyncSamplesTellOfAnUnreadableSegment(t *testing.T) {
	refuse := errors.New("refused")
	for name, c := range map[string]struct {
		first error
		want  error
	}{"locked": {ErrLocked, ErrLocked}, "broken": {refuse, refuse}, "deleted by retention meanwhile": {os.ErrNotExist, nil}} {
		root := t.TempDir()
		putSegment(t, root, t0, segmentBytes(t, nil, 2))
		putSegment(t, root, t0.Add(2*time.Second), segmentBytes(t, nil, 2))
		r := NewReader(root, func(seg Segment) (SegmentFile, error) {
			if seg.Start.Equal(t0) {
				return nil, fmt.Errorf("open: %w", c.first)
			}
			return OpenPlain(seg)
		})
		got, errs := syncSamples(t, r, 0, time.Hour)
		if !slices.Equal(got, seconds(2, 3)) || !errors.Is(errors.Join(errs...), c.want) || (c.want != nil) != (len(errs) == 1) {
			t.Errorf("%s: %v, %v", name, got, errs)
		}
		for _, err := range r.SyncSamples(t.Context(), "cam_1", "main", t0, t0.Add(time.Hour)) {
			if err != nil {
				break // must not go on
			}
		}
	}
	root := t.TempDir()
	putSegment(t, root, t0, []byte("no mp4 at all"))
	if got, errs := syncSamples(t, NewReader(root, OpenPlain), 0, time.Hour); len(got) != 0 || len(errs) != 1 {
		t.Errorf("no MP4: %v, %v", got, errs)
	}
}

func TestSyncSamplesEndWithTheContext(t *testing.T) {
	root := t.TempDir()
	putSegment(t, root, t0, segmentBytes(t, nil, 5))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n := 0
	for _, err := range NewReader(root, OpenPlain).SyncSamples(ctx, "cam_1", "main", t0, t0.Add(time.Hour)) {
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			break
		}
		n++
		cancel()
	}
	if n != 1 {
		t.Errorf("%d samples after the end", n)
	}
}

// As cameras with a microphone are recorded: the sound may come first, and
// each of its samples is a sync sample. The video's one lies late in the
// fragment.
func TestSyncSamplesAreOfTheVideoAlone(t *testing.T) {
	video := func(nal byte) []byte { return []byte{0, 0, 0, 2, nal, 1} }
	init := fmp4.Init{Tracks: []*fmp4.InitTrack{
		{ID: 1, TimeScale: 8000, Codec: &codecs.LPCM{BitDepth: 16, SampleRate: 8000, ChannelCount: 1}},
		{ID: 2, TimeScale: 90000, Codec: &codecs.H264{SPS: joinSPS, PPS: []byte{0x08}}},
	}}
	var buf seekablebuffer.Buffer
	if err := init.Marshal(&buf); err != nil {
		t.Fatal(err)
	}
	part := fmp4.Part{Tracks: []*fmp4.PartTrack{
		{ID: 1, Samples: []*fmp4.Sample{{Duration: 4000, Payload: make([]byte, 6)}, {Duration: 4000, Payload: make([]byte, 6)}}},
		{ID: 2, Samples: []*fmp4.Sample{
			{Duration: 45000, IsNonSyncSample: true, Payload: video(0x41)},
			{Duration: 45000, Payload: video(0x65)},
		}},
	}}
	if err := part.Marshal(&buf); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	putSegment(t, root, t0, buf.Bytes())
	half := []time.Duration{500 * time.Millisecond}
	if got, errs := syncSamples(t, NewReader(root, OpenPlain), 0, time.Hour); !slices.Equal(got, half) || errs != nil {
		t.Errorf("%v, %v", got, errs)
	}
	if got, errs := syncSamples(t, NewReader(root, OpenPlain), half[0], time.Hour); !slices.Equal(got, half) || errs != nil {
		t.Errorf("from the last sample's time on: %v, %v", got, errs)
	}
}

// Finding the few sync samples of a long group of pictures must not cost
// what reading all of it does.
func TestSyncSamplesReadNoFragmentWithoutOne(t *testing.T) {
	root := t.TempDir()
	data := buildSegment(t, segmentSpec{seconds: 40, gop: 20, payload: 100_000})
	putSegment(t, root, t0, data)
	var files countingOpener
	n := 0
	for _, err := range NewReader(root, files.Open).SyncSamples(t.Context(), "cam_1", "main", t0, t0.Add(time.Hour)) {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if read := files.read.Load(); n != 2 || read > int64(len(data))/10 || files.open.Load() != 0 {
		t.Errorf("%d samples from %d of %d bytes, %d files open", n, read, len(data), files.open.Load())
	}
}
