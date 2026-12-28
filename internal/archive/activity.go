package archive

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
)

// ActivityStepS is the width of one activity bucket in seconds.
const ActivityStepS = 10

// SilenceDB is the sound level of a silent bucket, and the floor of the scale.
const SilenceDB = -90

// Activity is a segment's profile for the timeline (ADR-0015): per
// ActivityStepS seconds from the segment's first video frame, the video's
// bit rate (a still scene compresses, movement does not) and, when the
// segment has LPCM audio, its loudness. Both are hints, not detections.
type Activity struct {
	StepS     int   `json:"step_s"`
	VideoKbps []int `json:"video_kbps"`
	SoundDB   []int `json:"sound_db,omitempty"` // dBFS, SilenceDB for silence; nil without audio
}

// ActivityOf profiles a fragmented MP4 segment up to its last whole
// fragment, so a file still being written yields what is already there. Of a
// damaged one it gives what comes before the damage, and ErrDamaged.
func ActivityOf(data []byte) (Activity, error) {
	m, err := measure(memory{bytes.NewReader(data)})
	if m.activity == nil {
		return Activity{}, cmp.Or(err, errors.New("archive: no video track"))
	}
	return *m.activity, err
}

// memory is a segment held in memory.
type memory struct{ *bytes.Reader }

// Close implements SegmentFile.
func (memory) Close() error { return nil }

// measured is what the index keeps of a segment's footage.
type measured struct {
	duration time.Duration
	activity *Activity // nil without video
}

// measure reads a whole segment for its row (readOn).
func measure(f SegmentFile) (measured, error) {
	_, m, err := readOn(f, nil)
	return m, err
}

// readMoov reads the moov box at the start of a segment, and where the
// fragments begin. It leaves the box unparsed: what the index needs of it is
// there also when the media library refuses the rest.
func readMoov(f SegmentFile) (moov []byte, end int64, err error) {
	ftyp, err := boxAt(f, 0)
	if errors.Is(err, errTruncated) || err == nil && ftyp.typ != "ftyp" {
		return nil, 0, errors.New("archive: not an MP4 file")
	}
	if err != nil {
		return nil, 0, err
	}
	b, err := findBox(f, 0, "moov")
	if errors.Is(err, errTruncated) {
		return nil, 0, errors.New("archive: no moov")
	}
	if err != nil {
		return nil, 0, err
	}
	if b.size > maxHeaderBytes {
		return nil, 0, fmt.Errorf("%w: header of %d bytes", ErrDamaged, b.size)
	}
	raw := make([]byte, b.size)
	if err := readAt(f, raw, b.off); err != nil {
		return nil, 0, err
	}
	return raw[8:], b.off + b.size, nil
}

// mediaTrack is what profiling needs of a track.
type mediaTrack struct {
	id        int
	timescale uint32
	little    bool // LPCM byte order
	channels  int  // LPCM channels
}

// pickTracks returns the first video track and the first 16-bit LPCM
// ("ipcm") audio track of a moov, and whether it has any sound track. It
// reads the boxes itself: the engine's segments carry user data general MP4
// readers refuse.
func pickTracks(moov []byte) (video, audio *mediaTrack, sound bool) {
	for b := range boxes(moov) {
		if b.typ != "trak" {
			continue
		}
		t, handler := trakInfo(b.payload)
		mt := &mediaTrack{id: int(t.id), timescale: t.timescale}
		switch {
		case handler == "vide" && video == nil && mt.timescale > 0:
			video = mt
		case handler == "soun":
			sound = true
			if little, channels, ok := pcm16(b.payload); ok && audio == nil && mt.timescale > 0 {
				mt.little, mt.channels = little, channels
				audio = mt
			}
		}
	}
	return video, audio, sound
}

// pcm16 reads a sound trak's sample entry: ok for 16-bit LPCM ("ipcm" with
// its pcmC box), whether the samples are little-endian, and the channels.
func pcm16(trak []byte) (little bool, channels int, ok bool) {
	children, channels, ok := ipcmEntry(trak)
	if !ok {
		return false, 0, false
	}
	pcmC, found := find(children, "pcmC")
	// pcmC: version/flags(4) format_flags(1) PCM_sample_size(1)
	if !found || len(pcmC) < 6 || pcmC[5] != 16 || channels == 0 {
		return false, 0, false
	}
	return pcmC[4]&1 != 0, channels, true
}

// ipcmEntry finds a trak's first sample entry if it is "ipcm" and returns
// its child boxes and channel count.
func ipcmEntry(trak []byte) (children []byte, channels int, ok bool) {
	stsd, found := descend(trak, "mdia", "minf", "stbl", "stsd")
	// stsd: version/flags(4) entry_count(4), then the first entry: size(4)
	// type(4) and a 28-byte AudioSampleEntry before its child boxes.
	if !found || len(stsd) < 8+8+28 || string(stsd[12:16]) != "ipcm" {
		return nil, 0, false
	}
	size := int(binary.BigEndian.Uint32(stsd[8:12]))
	if size < 8+28 || 8+size > len(stsd) {
		return nil, 0, false
	}
	channels = int(binary.BigEndian.Uint16(stsd[32:34])) // AudioSampleEntry: 16 reserved bytes, then channelcount
	return stsd[8+8+28 : 8+size], channels, true
}

// descend follows a path of child boxes.
func descend(payload []byte, path ...string) ([]byte, bool) {
	for _, typ := range path {
		next, ok := find(payload, typ)
		if !ok {
			return nil, false
		}
		payload = next
	}
	return payload, true
}

// profile collects a segment's Activity, fragment by fragment.
type profile struct {
	video, audio   runClock
	bytes          []float64 // of video, per bucket
	squares, count []float64 // of sound: the samples' squares and how many, per bucket
}

// newProfile is the profile of the tracks a moov names; nil without video.
func newProfile(moov []byte) *profile {
	video, audio, _ := pickTracks(moov)
	if video == nil {
		return nil
	}
	return &profile{video: runClock{mediaTrack: video}, audio: runClock{mediaTrack: audio}}
}

// add counts one fragment in, which reach has let pass; a nil profile counts
// nothing.
func (p *profile) add(parts fmp4.Parts) {
	if p == nil {
		return
	}
	p.video.each(parts, func(k int, payload []byte) {
		p.bytes = widen(p.bytes, k)
		p.bytes[k] += float64(len(payload))
	})
	p.audio.each(parts, func(k int, payload []byte) {
		p.squares, p.count = widen(p.squares, k), widen(p.count, k)
		for i := 0; i+1 < len(payload); i += 2 {
			v := sample16(payload[i:], p.audio.little)
			p.squares[k] += v * v
			p.count[k]++
		}
	})
}

// widen makes room for bucket k, which lies within maxSegment.
func widen(s []float64, k int) []float64 {
	for len(s) <= k {
		s = append(s, 0)
	}
	return s
}

// activity is the profile so far; nil for a nil one.
func (p *profile) activity() *Activity {
	if p == nil {
		return nil
	}
	a := &Activity{StepS: ActivityStepS, VideoKbps: videoKbps(p.bytes, p.video.seconds())}
	if p.audio.mediaTrack != nil {
		a.SoundDB = make([]int, len(a.VideoKbps))
		p.squares, p.count = widen(p.squares, len(a.SoundDB)), widen(p.count, len(a.SoundDB))
		for k := range a.SoundDB {
			a.SoundDB[k] = level(p.squares[k], p.count[k])
		}
	}
	return a
}

// runClock times one track's samples from the first of them.
type runClock struct {
	*mediaTrack        // nil: the segment has no such track
	started     bool   // the first run was seen
	first, end  uint64 // decode times of the first sample, and of the latest end of a run
}

// each gives visit the track's samples in a fragment, each with the bucket
// it begins in; what steps back behind the first one counts in its bucket.
func (c *runClock) each(parts fmp4.Parts, visit func(bucket int, payload []byte)) {
	for _, p := range parts {
		for _, t := range p.Tracks {
			if c.mediaTrack != nil && t.ID == c.id {
				c.run(t, visit)
			}
		}
	}
}

func (c *runClock) run(t *fmp4.PartTrack, visit func(bucket int, payload []byte)) {
	at := t.BaseTime
	if !c.started {
		c.started, c.first, c.end = true, at, at
	}
	for _, s := range t.Samples {
		visit(int((max(at, c.first)-c.first)/(ActivityStepS*uint64(c.timescale))), s.Payload) //nolint:gosec // within maxSegment
		at += uint64(s.Duration)
	}
	c.end = max(c.end, at)
}

// seconds is where the track ends, from the first sample.
func (c *runClock) seconds() float64 { return float64(c.end-c.first) / float64(c.timescale) }

// videoKbps is the bit rate per bucket of video that ends at end; the last
// bucket is averaged over the part of it the segment covers, and has what
// begins at the end too.
func videoKbps(byteSum []float64, end float64) []int {
	n := int(math.Ceil(end / ActivityStepS))
	if n <= 0 {
		return nil
	}
	out := make([]int, n)
	byteSum = widen(slices.Clone(byteSum), n-1) // a copy: the profile may go on
	for _, b := range byteSum[n:] {
		byteSum[n-1] += b
	}
	for k := range out {
		span := min(float64(ActivityStepS), end-float64(k*ActivityStepS))
		out[k] = int(math.Round(byteSum[k] * 8 / 1000 / span))
	}
	return out
}

// sample16 reads one signed 16-bit PCM sample.
func sample16(b []byte, little bool) float64 {
	u := binary.BigEndian.Uint16(b)
	if little {
		u = binary.LittleEndian.Uint16(b)
	}
	return float64(int16(u)) //nolint:gosec // two's complement: the bits are a signed sample
}

// level turns a sum of squared 16-bit samples into dBFS, floored at SilenceDB.
func level(sumSq, count float64) int {
	if count == 0 || sumSq == 0 {
		return SilenceDB
	}
	db := 20 * math.Log10(math.Sqrt(sumSq/count)/32768)
	return max(SilenceDB, int(math.Round(db)))
}
