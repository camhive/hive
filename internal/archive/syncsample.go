package archive

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
)

// SyncSample is one recorded picture that decodes on its own.
type SyncSample struct {
	At      time.Time
	Codec   codecs.Codec // with the recording's parameter sets
	Payload []byte       // as recorded: NAL units with their lengths before them
}

// SyncSamples gives the sync samples of a stream's video from from until
// before to, oldest first; other samples are not kept, and a fragment
// without a sync sample is not read. A segment that cannot be read is an
// error (ErrLocked: it is sealed), after which the next one follows if the
// caller goes on. A segment that retention deleted meanwhile is no error.
func (r *Reader) SyncSamples(ctx context.Context, camera, stream string, from, to time.Time) iter.Seq2[SyncSample, error] {
	return func(yield func(SyncSample, error) bool) {
		all, err := r.segments(camera, stream, from, to)
		if err != nil {
			if !errors.Is(err, ErrNoFootage) {
				yield(SyncSample{}, err)
			}
			return
		}
		take := func(s SyncSample) bool {
			return s.At.Before(from) || !s.At.Before(to) || yield(s, nil)
		}
		for _, seg := range pickSegments(all, from, to) {
			more, err := r.syncSamples(ctx, seg, from, take)
			if !more || (err != nil && !errors.Is(err, fs.ErrNotExist) && !yield(SyncSample{}, err)) {
				return
			}
		}
	}
}

// syncSamples gives take the sync samples of one segment, those of
// fragments that end before from left out, until it refuses one.
func (r *Reader) syncSamples(ctx context.Context, seg Segment, from time.Time, take func(SyncSample) bool) (more bool, err error) {
	var s openedSegment
	err = unharmed(r.log, &seg.Path, func() (err error) {
		s, err = openSegment(r.open, seg)
		return err
	})
	if err != nil {
		return true, err
	}
	defer func() { _ = s.file.Close() }()
	video := videoTrack(s.init)
	if video == nil {
		return true, fmt.Errorf("archive: %s: no video", seg.Path)
	}
	for off := int64(0); ctx.Err() == nil; {
		var samples []SyncSample
		err := unharmed(r.log, &seg.Path, func() (err error) {
			samples, off, err = nextSync(s, off, video, seg.Start, from)
			return err
		})
		if errors.Is(err, errTruncated) {
			return true, nil
		}
		if err != nil {
			return true, fmt.Errorf("archive: %s: %w", seg.Path, err)
		}
		for _, sample := range samples {
			if !take(sample) {
				return false, nil
			}
		}
	}
	return true, ctx.Err()
}

// nextSync gives the sync samples of the next fragment from off on, and
// where the one after it is looked for. errTruncated: there is no whole one.
func nextSync(s openedSegment, off int64, video *fmp4.InitTrack, start, from time.Time) ([]SyncSample, int64, error) {
	runs, next, err := nextMoof(s.file, off)
	if err == nil {
		err = inBounds(runs, func(id int) (uint32, bool) { return timeScale(s.init.Tracks, id) })
	}
	if err != nil || !holdsSync(runs, video, from.Sub(start)) {
		return nil, next, err
	}
	parts, next, err := nextFragment(s.file, off)
	return syncOf(parts, video, start), next, err
}

func videoTrack(init *fmp4.Init) *fmp4.InitTrack {
	for _, t := range init.Tracks {
		if t.Codec.IsVideo() {
			return t
		}
	}
	return nil
}

// holdsSync says whether a fragment has a sync sample of the video track
// that may lie at from (relative to the segment) or after it.
func holdsSync(runs []*trackRun, video *fmp4.InitTrack, from time.Duration) bool {
	for _, r := range runs {
		if r.id == video.ID && r.sync && int64(r.lastDTS()) >= toTrackUnits(from, video.TimeScale) { //nolint:gosec // checkDecodeTime
			return true
		}
	}
	return false
}

// syncOf gives the sync samples of the video track in a fragment.
func syncOf(parts fmp4.Parts, video *fmp4.InitTrack, start time.Time) (out []SyncSample) {
	for _, p := range parts {
		for _, t := range p.Tracks {
			if t.ID == video.ID {
				out = append(out, syncOfRun(t, video, start)...)
			}
		}
	}
	return out
}

func syncOfRun(t *fmp4.PartTrack, video *fmp4.InitTrack, start time.Time) (out []SyncSample) {
	dts := int64(t.BaseTime) //nolint:gosec // checkDecodeTime
	for _, s := range t.Samples {
		if !s.IsNonSyncSample {
			out = append(out, SyncSample{At: start.Add(fromTrackUnits(dts, video.TimeScale)), Codec: video.Codec, Payload: s.Payload})
		}
		dts += int64(s.Duration)
	}
	return out
}
