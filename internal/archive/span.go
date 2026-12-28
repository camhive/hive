// The segment selection, joining and part walk in this file are derived from
// MediaMTX (https://github.com/bluenviron/mediamtx, v1.21.3, internal/playback),
// used under the MIT licence:
//
// Copyright (c) 2019 aler9
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.

package archive

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
)

// joinTolerance is how far apart the end of one segment and the start of
// the next may be for segments without an mtxi box to join.
const joinTolerance = time.Second

// Bounds on what one read holds in memory (#272).
const (
	// maxHeaderBytes is for a segment's header and for a moof: a few KiB each.
	maxHeaderBytes = 1 << 20
	// maxFragmentBytes is for one fragment of a segment, a second of
	// footage: the engine refuses to record one of more than 50 MB.
	maxFragmentBytes = 64 << 20
	// maxHeldBytes is how much of a segment the muxer keeps before it writes
	// what it has: a second of footage, or the pictures since the last sync
	// sample before the start of the span. 10 s of 1080p at 9 Mbit/s are 11 MB
	// of those and go out in one fragment, 10 s of 4K at 38 Mbit/s in three.
	// What is held is copied up to eight times on its way out.
	maxHeldBytes = 16 << 20
	// maxSpanFragmentBytes is for one fragment of a span: what the muxer
	// held and the fragment of the segment that made it write.
	maxSpanFragmentBytes = 2 * maxFragmentBytes
)

// pickSegments chooses, from a stream's segments sorted by start, the ones
// a span reads: from the one the start falls in (or the first, when the
// span starts before any footage) up to the last starting before the end.
func pickSegments(all []Segment, start, end time.Time) []Segment {
	var segs []Segment
	for _, s := range all {
		if !end.Before(s.Start) {
			segs = append(segs, s)
		}
	}
	if len(segs) == 0 || start.Before(segs[0].Start) {
		return segs
	}
	for i := 0; i < len(segs)-1; i++ {
		if !start.Before(segs[i].Start) && start.Before(segs[i+1].Start) {
			return segs[i:]
		}
	}
	return segs[len(segs)-1:]
}

// openedSegment is a segment opened with its header read.
type openedSegment struct {
	file SegmentFile
	init *fmp4.Init
}

func openSegment(open SegmentOpener, seg Segment) (openedSegment, error) {
	f, err := open(seg)
	if err != nil {
		return openedSegment{}, err
	}
	init, err := readSegmentInit(f)
	if err != nil {
		_ = f.Close()
		return openedSegment{}, fmt.Errorf("archive: %s: %w", seg.Path, err)
	}
	return openedSegment{file: f, init: init}, nil
}

// readSegmentInit reads the ftyp and moov boxes at the start of a segment.
// ErrNoFootage: the engine has made the file and written nothing yet.
func readSegmentInit(f SegmentFile) (*fmp4.Init, error) {
	if f.Size() == 0 {
		return nil, ErrNoFootage
	}
	ftyp, err := boxOf(f, 0, "ftyp")
	if err != nil {
		return nil, err
	}
	moov, err := boxOf(f, ftyp.size, "moov")
	if err != nil {
		return nil, err
	}
	n := ftyp.size + moov.size
	if n > maxHeaderBytes {
		return nil, fmt.Errorf("%w: header of %d bytes", ErrDamaged, n)
	}
	raw := make([]byte, n)
	if err := readAt(f, raw, 0); err != nil {
		return nil, err
	}
	return decodeInit(raw)
}

// boxOf is the box at off, which has to be there and of type typ.
func boxOf(f SegmentFile, off int64, typ string) (boxHeader, error) {
	b, err := boxAt(f, off)
	if errors.Is(err, errTruncated) || err == nil && b.typ != typ {
		return b, fmt.Errorf("%w: no %s at byte %d", ErrDamaged, typ, off)
	}
	return b, err
}

// boxHeader is a top-level box found in a segment.
type boxHeader struct {
	typ   string
	off   int64
	size  int64 // header included
	toEnd bool  // it goes on to the end of the file, wherever that is
}

// errTruncated means a box runs past the end of what can be read: the
// segment is still being written, or was cut off.
var errTruncated = errors.New("archive: truncated box")

// boxAt reads the header of the box at off, which it names also with an error.
func boxAt(f SegmentFile, off int64) (boxHeader, error) {
	var hdr [16]byte
	if off+8 > f.Size() {
		return boxHeader{off: off}, errTruncated
	}
	if err := readAt(f, hdr[:8], off); err != nil {
		return boxHeader{off: off}, err
	}
	b, least := boxHeader{typ: string(hdr[4:8]), off: off, size: int64(binary.BigEndian.Uint32(hdr[:4]))}, int64(8)
	switch b.size {
	case 0: // to the end of the file
		b.size, b.toEnd = f.Size()-off, true
	case 1: // a 64-bit size follows
		if off+16 > f.Size() {
			return boxHeader{off: off}, errTruncated
		}
		if err := readAt(f, hdr[8:16], off+8); err != nil {
			return boxHeader{off: off}, err
		}
		b.size, least = int64(binary.BigEndian.Uint64(hdr[8:16])), 16 //nolint:gosec // checked against the file size below
	}
	if b.size < least || b.size > f.Size()-off {
		return boxHeader{off: off}, errTruncated
	}
	return b, nil
}

// walkBeforeStart turns the walk of skipBeforeStart on; tests switch it off
// to compare with a read from offset 0, as the reader did before #100.
var walkBeforeStart = true

// spanWriter writes one span across the segments that hold it.
type spanWriter struct {
	ctx     context.Context
	m       *muxer
	start   time.Time
	length  time.Duration
	tracks  []*fmp4.InitTrack // of the first segment: they time every segment
	info    *mtxi             // of the first segment; nil for segments without one
	offset  time.Duration     // first segment's start relative to the span: negative inside it
	unread  int64             // bytes the last segment ends with that are no whole fragment
	prev    *fmp4.Init        // of the last segment; nil before the first
	prevEnd time.Time         // where its samples ended
}

// writeSpan writes the span [start, start+length) of segs (from
// pickSegments) to w as fragmented MP4. It stops early at the first segment
// that does not continue the one before (a gap, a new recording, other
// tracks). ErrNoFootage: no sample falls in the span. ErrDamaged: a segment
// cannot be read on; what comes before that is written. The log tells which
// one, and which one ends with less than a whole fragment although it is not
// being written any more: another follows it, or closed says so of the last.
func (r *Reader) writeSpan(ctx context.Context, w io.Writer, segs []Segment, closed bool, start time.Time, length time.Duration) error {
	sw := &spanWriter{ctx: ctx, start: start, length: length}
	reading := segs[0].Path
	return unharmed(r.log, &reading, func() error {
		for k, seg := range segs {
			reading = seg.Path
			more, err := sw.writeSegment(w, r.open, seg)
			r.tellEnd(seg.Path, err, sw.unread, closed || k+1 < len(segs))
			if errors.Is(err, ErrDamaged) && sw.m != nil {
				_ = sw.m.flush() // the last second before the damage
			}
			if err != nil {
				return err
			}
			if !more {
				break
			}
		}
		return sw.m.flush()
	})
}

// tellEnd logs a recording that does not play to its end: a damaged one, or
// one that is written to its end and leaves bytes that are no whole fragment.
func (r *Reader) tellEnd(path string, err error, unread int64, written bool) {
	switch {
	case errors.Is(err, ErrDamaged):
		r.log.Warn("a recording does not play to its end: it is damaged", "path", path, "err", err)
	case err == nil && unread > 0 && written:
		r.log.Warn("a recording does not play to its end: it was cut off or is damaged", "path", path, "unread_bytes", unread)
	}
}

// writeSegment writes what the span has of seg. more is false when seg does
// not continue the one before it.
func (sw *spanWriter) writeSegment(w io.Writer, open SegmentOpener, seg Segment) (more bool, err error) {
	sw.unread = 0
	s, err := openSegment(open, seg)
	if sw.prev != nil && errors.Is(err, ErrNoFootage) {
		return false, nil // the engine has only just made it
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = s.file.Close() }()
	startDTS := seg.Start.Sub(sw.start)
	if sw.prev == nil {
		sw.m = newMuxer(w, &fmp4.Init{Tracks: s.init.Tracks})
		sw.tracks, sw.info, sw.offset = s.init.Tracks, segmentInfo(s.init), startDTS
	} else {
		if !continues(sw.prev, sw.prevEnd, s.init, seg.Start) {
			return false, nil
		}
		startDTS = sw.startOf(s.init, seg)
	}
	elapsed, err := sw.writeParts(s.file, startDTS)
	sw.prev, sw.prevEnd = s.init, seg.Start.Add(elapsed)
	return true, err
}

// startOf is where a following segment starts relative to the span: from
// the decode times the engine recorded, or from its file name without them.
func (sw *spanWriter) startOf(init *fmp4.Init, seg Segment) time.Duration {
	if sw.info != nil {
		return time.Duration(segmentInfo(init).DTS-sw.info.DTS) + sw.offset
	}
	return seg.Start.Sub(sw.start)
}

// continues says whether cur carries on where prev ended: the next segment
// of the same recording, or (without mtxi boxes) the same tracks starting
// within joinTolerance of prev's end.
func continues(prev *fmp4.Init, prevEnd time.Time, cur *fmp4.Init, curStart time.Time) bool {
	a, b := segmentInfo(prev), segmentInfo(cur)
	switch {
	case a != nil && b != nil:
		return a.StreamID == b.StreamID && a.SegmentNumber+1 == b.SegmentNumber
	case a != nil || b != nil:
		return false
	default:
		return sameTracks(prev.Tracks, cur.Tracks) &&
			!curStart.Before(prevEnd.Add(-joinTolerance)) && !curStart.After(prevEnd.Add(joinTolerance))
	}
}

func sameTracks(a, b []*fmp4.InitTrack) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].TimeScale != b[i].TimeScale || reflect.TypeOf(a[i].Codec) != reflect.TypeOf(b[i].Codec) {
			return false
		}
	}
	return true
}

// writeParts feeds a segment's fragments to the muxer, its samples shifted
// by startDTS, until a track reaches the end of the span. It returns how
// far into the segment the samples it read reach.
func (sw *spanWriter) writeParts(f SegmentFile, startDTS time.Duration) (time.Duration, error) {
	var elapsed time.Duration
	for off := sw.skipBeforeStart(f, startDTS); sw.ctx.Err() == nil; {
		parts, next, err := nextFragment(f, off)
		if errors.Is(err, errTruncated) {
			sw.unread = f.Size() - off
			return elapsed, nil
		}
		if errors.Is(err, ErrDamaged) && startDTS+elapsed >= sw.length {
			return elapsed, nil // the span is whole: the damage is behind it
		}
		if err != nil {
			return 0, err
		}
		sw.m.begins = func(id int) (int64, bool) { return sw.firstInSpan(f, off, startDTS, id) }
		if err := sw.m.reserve(next - off); err != nil {
			return 0, err
		}
		done, e, err := sw.writeFragment(parts, startDTS)
		if err != nil {
			return 0, err
		}
		elapsed = max(elapsed, e)
		if done {
			return elapsed, nil
		}
		off = next
	}
	return 0, sw.ctx.Err()
}

// firstInSpan is the decode time, relative to the span, of a track's first
// sample in it, looked for from the fragment at off on. False: this segment
// has none.
func (sw *spanWriter) firstInSpan(f SegmentFile, off int64, startDTS time.Duration, id int) (int64, bool) {
	ts, _ := sw.timeScale(id)
	start := toTrackUnits(startDTS, ts)
	for sw.ctx.Err() == nil {
		runs, next, err := nextMoof(f, off)
		if err != nil {
			return 0, false // the full read meets the same end or error
		}
		if slices.ContainsFunc(runs, func(r *trackRun) bool { return r.id == id && r.samples > 0 && int64(r.lastDTS())+start >= 0 }) { //nolint:gosec // checkDecodeTime
			parts, _, err := nextFragment(f, off)
			if err != nil {
				return 0, false
			}
			if dts, ok := firstFrom(parts, id, start); ok {
				return dts, true
			}
		}
		off = next
	}
	return 0, false
}

// firstFrom is the decode time of a track's first sample at or after 0, all
// shifted by start.
func firstFrom(parts fmp4.Parts, id int, start int64) (int64, bool) {
	for _, p := range parts {
		for _, t := range p.Tracks {
			dts := int64(t.BaseTime) + start //nolint:gosec // checkDecodeTime
			for _, s := range t.Samples {
				if t.ID == id && dts >= 0 {
					return dts, true
				}
				dts += int64(s.Duration)
			}
		}
	}
	return 0, false
}

// nextFragment reads the next moof and the mdat after it, from off on.
// errTruncated: there is no complete one.
func nextFragment(f SegmentFile, off int64) (fmp4.Parts, int64, error) {
	r := fragmentReader{f: f}
	return r.next(off)
}

// fragmentReader reads fragments into one buffer: the samples of one are
// overwritten by the next.
type fragmentReader struct {
	f     SegmentFile
	buf   []byte
	raw   []byte // what of buf was read last; nil: it could not be read
	at    int64  // where that lies in the file
	toEnd bool   // the last fragment goes on to the end of the file, wherever that is
}

// next is nextFragment. After an error the offset is where the fragment, or
// what may become one, begins.
func (r *fragmentReader) next(off int64) (fmp4.Parts, int64, error) {
	moof, mdat, err := findFragment(r.f, off)
	if err != nil {
		return nil, moof.off, err
	}
	n := moof.size + mdat.size
	raw, err := r.read(moof.off, n)
	if err != nil {
		return nil, moof.off, err
	}
	parts, err := decodeParts(raw)
	if err != nil {
		return nil, moof.off, err
	}
	r.toEnd = mdat.toEnd
	return parts, moof.off + n, nil
}

// read reads n bytes at off, at most maxFragmentBytes, into the buffer.
func (r *fragmentReader) read(off, n int64) ([]byte, error) {
	if n > int64(len(r.buf)) {
		// Twice as large at least, so that growing leaves little behind.
		r.buf = make([]byte, max(n, min(2*int64(len(r.buf)), maxFragmentBytes)))
	}
	r.raw = nil
	if err := readAt(r.f, r.buf[:n], off); err != nil {
		return nil, err
	}
	r.raw, r.at = r.buf[:n], off
	return r.raw, nil
}

// skipBeforeStart walks the fragments whose samples all lie before the
// span's start reading only their moofs (issue #100), and returns where
// reading samples resumes: for every track, the fragment of its last sync
// sample before the start. The muxer keeps the samples from that sample on
// so the player can decode the first frame, and drops everything earlier,
// so what it writes does not change. How far the segment reaches is taken
// from the fragments read: each track skipped has a later sample in the
// fragment reading resumes at or after it.
//
// A fragment that the full read refuses ends the walk (nextMoof refuses the
// same), and the full read meets it there: nothing plays behind it, as the
// row of the recording ends there too (#272).
func (sw *spanWriter) skipBeforeStart(f SegmentFile, startDTS time.Duration) int64 {
	if !walkBeforeStart {
		return 0
	}
	keep := map[int]int64{} // track ID -> offset of the fragment its kept samples start in
	off := int64(0)
	for sw.ctx.Err() == nil {
		runs, next, err := nextMoof(f, off)
		if err != nil || inBounds(runs, sw.timeScale) != nil {
			break // the full read starts here and meets the same end or error
		}
		if !sw.beforeStart(runs, startDTS) {
			break
		}
		for _, r := range runs {
			if _, seen := keep[r.id]; r.sync || !seen {
				keep[r.id] = off
			}
		}
		off = next
	}
	for _, k := range keep {
		off = min(off, k)
	}
	return off
}

// beforeStart says whether every sample of a fragment lies before the
// span's start.
func (sw *spanWriter) beforeStart(runs []*trackRun, startDTS time.Duration) bool {
	for _, r := range runs {
		ts, _ := sw.timeScale(r.id)
		if r.samples > 0 && int64(r.lastDTS())+toTrackUnits(startDTS, ts) >= 0 { //nolint:gosec // checkDecodeTime
			return false
		}
	}
	return true
}

// writeFragment feeds one fragment's tracks to the muxer. done: a track
// reached the end of the span, so nothing after this fragment is needed.
func (sw *spanWriter) writeFragment(parts fmp4.Parts, startDTS time.Duration) (done bool, elapsed time.Duration, err error) {
	if err := inBounds(runsIn(parts), sw.timeScale); err != nil {
		return false, 0, err // none of it is in the row
	}
	for _, p := range parts {
		for _, pt := range p.Tracks {
			end, e, err := sw.writeTrack(pt, startDTS)
			if err != nil {
				return false, 0, err
			}
			done, elapsed = done || end, max(elapsed, e)
		}
	}
	return done, elapsed, nil
}

// writeTrack feeds one track's run of samples, stopping at the span's end.
func (sw *spanWriter) writeTrack(pt *fmp4.PartTrack, startDTS time.Duration) (end bool, elapsed time.Duration, err error) {
	ts, _ := sw.timeScale(pt.ID)
	sw.m.setTrack(pt.ID)
	startUnits, lengthUnits := toTrackUnits(startDTS, ts), toTrackUnits(sw.length, ts)
	dts := int64(pt.BaseTime) + startUnits //nolint:gosec // checkDecodeTime
	for _, s := range pt.Samples {
		if dts >= lengthUnits {
			end = true
			break
		}
		if err := sw.m.writeSample(dts, s); err != nil {
			return false, 0, err
		}
		dts += int64(s.Duration)
	}
	sw.m.endRun(dts)
	return end, fromTrackUnits(dts-startUnits, ts), nil
}

func (sw *spanWriter) timeScale(id int) (uint32, bool) { return timeScale(sw.tracks, id) }

func timeScale(tracks []*fmp4.InitTrack, id int) (uint32, bool) {
	for _, t := range tracks {
		if t.ID == id {
			return t.TimeScale, true
		}
	}
	return 0, false
}
