package archive

import (
	"errors"
	"fmt"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
)

// How long a recording is has one answer (#272), which its row, the rules of
// retention and an owner's deletion go by: the longest that playback makes of
// it. A length by the samples' durations alone, or by the decode times alone,
// would be shorter where decode times step back or jump, and a deletion of the
// time behind it would leave footage that still plays.

// maxSegment is longer than any segment: one that began this long before a
// range does not reach into it. What lies further from a segment's beginning
// is damage for every reader of it.
const maxSegment = 24 * time.Hour

// inBounds says that a fragment's runs are of tracks the recording has, and end
// within maxSegment of its beginning. Every reader asks it of a fragment
// before it takes anything of it, so that all of them stop where the length
// does.
func inBounds(runs []*trackRun, timeScale func(id int) (uint32, bool)) error {
	for _, r := range runs {
		ts, ok := timeScale(r.id)
		if !ok {
			return fmt.Errorf("%w: samples of an unknown track %d", ErrDamaged, r.id)
		}
		if r.base+r.total >= uint64(maxSegment/time.Second)*uint64(ts) {
			return fmt.Errorf("%w: samples %v into it or more", ErrDamaged, maxSegment)
		}
	}
	return nil
}

// reach adds up what plays of a segment, run by run, by track.
type reach map[int]*trackReach

// trackReach is what plays of one track, in its units.
type trackReach struct {
	track
	plays         uint64        // from the segment's beginning to the end of the last sample
	last, lastDur uint64        // decode time and duration of the last sample
	least         time.Duration // a millisecond, the unit of a row, more than when the latest sample is due
}

// newReach is for the tracks a moov names.
func newReach(moov []byte) (reach, error) {
	r := reach{}
	for b := range boxes(moov) {
		if b.typ != "trak" {
			continue
		}
		if t, _ := trakInfo(b.payload); t.timescale > 0 {
			t.defaultDur = trexDefaultDuration(moov, t.id)
			r[int(t.id)] = &trackReach{track: t}
		}
	}
	if len(r) == 0 {
		return nil, errors.New("archive: no timescale in moov")
	}
	return r, nil
}

func (r reach) timeScale(id int) (uint32, bool) {
	if t := r[id]; t != nil {
		return t.timescale, true
	}
	return 0, false
}

// add adds a fragment's runs. ErrDamaged: playback refuses them.
func (r reach) add(runs []*trackRun) error {
	if err := inBounds(runs, r.timeScale); err != nil {
		return err
	}
	for _, run := range runs {
		r[run.id].add(run)
	}
	return nil
}

// add adds a run as the muxer writes it: each sample lasts until the next one
// is due, and no time when that is earlier. So what follows a step back plays
// right behind what comes before it, and a jump ahead is waited for.
func (t *trackReach) add(run *trackRun) {
	if run.samples == 0 {
		return
	}
	total, last := run.total, run.last
	if total == 0 { // nor does the fragment say how long its samples are
		last = uint64(t.defaultDur)
		total = last * uint64(run.samples) //nolint:gosec // at most maxFragmentSamples
	}
	t.plays -= t.lastDur
	if run.base > t.last {
		t.plays += run.base - t.last
	}
	t.plays = min(t.plays+total, uint64(maxSegment/time.Second)*uint64(t.timescale))
	t.last, t.lastDur = run.base+total-last, last
	t.least = max(t.least, fromTrackUnits(int64(run.lastDTS()), t.timescale)+time.Millisecond) //nolint:gosec // within maxSegment
}

// duration is how long the segment plays: until the last of its tracks ends.
// The pictures are the last as a rule, as the engine ends a segment at one;
// sound that goes on after them is heard and exported, however short it is.
func (r reach) duration() (d time.Duration) {
	for _, t := range r {
		d = max(d, t.duration())
	}
	return d
}

// duration is where the track ends: behind its latest sample, also when that
// lasts for no time.
func (t *trackReach) duration() time.Duration {
	return max(fromTrackUnits(int64(t.plays), t.timescale), t.least) //nolint:gosec // at most maxSegment
}

// runsIn is what a moof tells of fragments that were read whole.
func runsIn(parts fmp4.Parts) []*trackRun {
	var out []*trackRun
	for _, p := range parts {
		for _, t := range p.Tracks {
			run := &trackRun{id: t.ID, base: t.BaseTime, total: ticks(t), samples: len(t.Samples)}
			if n := len(t.Samples); n > 0 {
				run.last = uint64(t.Samples[n-1].Duration)
			}
			out = append(out, run)
		}
	}
	return out
}

// ticks is how long a run of samples is, in its track's units.
func ticks(t *fmp4.PartTrack) (n uint64) {
	for _, s := range t.Samples {
		n += uint64(s.Duration)
	}
	return n
}

// lengthByHeaders is how long a segment plays by its headers alone, up to the
// first one that is damaged (ErrDamaged). It is never shorter than its row:
// damage that only the samples show is not seen here.
func lengthByHeaders(f SegmentFile) (time.Duration, error) {
	moov, off, err := readMoov(f)
	if err != nil {
		return 0, err
	}
	r, err := newReach(moov)
	if err != nil {
		return 0, err
	}
	for err == nil {
		var runs []*trackRun
		if runs, off, err = nextMoof(f, off); err == nil {
			err = r.add(runs)
		}
	}
	if errors.Is(err, errTruncated) {
		err = nil
	}
	return r.duration(), err
}
