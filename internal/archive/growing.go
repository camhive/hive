package archive

import (
	"errors"
	"hash/maphash"
	"io/fs"
	"os"
	"time"
)

// The recording being written grows by a second of footage a second, and the
// index looks at it once a minute (#299). It remembers how far it has read the
// file and what that gave, and reads on from there; the row is the one that
// reading the whole file gives. What it remembers lives in memory: a hive that
// starts reads each such recording whole once.

// reading is a recording read up to a place, and what that gave.
type reading struct {
	length reach
	wave   *profile // nil without video
	next   int64    // where the next fragment is looked for
	header mark     // of the moov, and
	last   mark     // of the last fragment read: the recording is known by them
	// toEnd: the last fragment goes on to the end of the file, so it is
	// another one when the file has grown.
	toEnd bool
	file  fs.FileInfo // the file as it was looked at before it was read
}

// mark is a piece of a file as it was read; one of size 0 is in every file.
type mark struct {
	off, size int64
	sum       uint64
}

// markSeed makes the sums ones that nobody can aim at.
var markSeed = maphash.MakeSeed()

func sumOf(raw []byte) uint64 { return maphash.Bytes(markSeed, raw) }

// sumOfHeader sums the boxes in a moov up, but for the one with the length of
// the recording: the engine writes that when it closes the file, and no row
// goes by it.
func sumOfHeader(moov []byte) uint64 {
	var h maphash.Hash
	h.SetSeed(markSeed)
	for b := range boxes(moov) {
		if b.typ != "mvhd" {
			_, _ = h.Write(b.raw) // never fails
		}
	}
	return h.Sum64()
}

// readOn reads a recording for its row as playback reads it, one fragment at a
// time: both end at the same place, with the last whole fragment or, with
// ErrDamaged, before the first one that cannot be read. It goes on where so
// ended, if f still begins with what was read then; nil: from the beginning.
// The reading it returns is so, further on, or another one; after an error it
// ends before what could not be read.
func readOn(f SegmentFile, so *reading) (*reading, measured, error) {
	r := &fragmentReader{f: f}
	if so != nil {
		same, err := so.begins(r)
		if err != nil {
			return so, measured{}, err
		}
		if !same {
			so = nil
		}
	}
	if so == nil {
		var err error
		if so, err = beginReading(f); err != nil {
			return nil, measured{}, err
		}
	}
	err := so.on(r)
	m := measured{duration: so.length.duration(), activity: so.wave.activity()}
	so.sumUp(r)
	return so, m, err
}

// beginReading reads the header of a recording.
func beginReading(f SegmentFile) (*reading, error) {
	moov, off, err := readMoov(f)
	if err != nil {
		return nil, err
	}
	l, err := newReach(moov)
	if err != nil {
		return nil, err
	}
	size := int64(len(moov))
	return &reading{length: l, wave: newProfile(moov), next: off, header: mark{off: off - size, size: size, sum: sumOfHeader(moov)}}, nil
}

// begins says whether r's file begins with what was read, as far as its header
// and the last fragment tell.
func (g *reading) begins(r *fragmentReader) (bool, error) {
	same, err := g.header.isIn(r, sumOfHeader)
	if err != nil || !same {
		return false, err
	}
	return g.last.isIn(r, sumOf)
}

// isIn says whether r's file still has the piece.
func (m mark) isIn(r *fragmentReader, sum func([]byte) uint64) (bool, error) {
	raw, err := r.read(m.off, m.size)
	return err == nil && sum(raw) == m.sum, err
}

// on reads the fragments behind what was read, to the last whole one.
func (g *reading) on(r *fragmentReader) error {
	for {
		parts, next, err := r.next(g.next)
		if err != nil {
			g.next = next // behind boxes that are no fragments
			if errors.Is(err, errTruncated) {
				return nil
			}
			return err
		}
		if err := g.length.add(runsIn(parts)); err != nil {
			return err
		}
		g.wave.add(parts)
		g.next, g.toEnd = next, r.toEnd
		g.last = mark{off: r.at, size: int64(len(r.raw))}
	}
}

// sumUp sums the last fragment up, once and not every fragment on the way: r
// still holds it, unless what follows it was read and is damaged. If it cannot
// be read again, the next pass reads from the beginning.
func (g *reading) sumUp(r *fragmentReader) {
	raw := r.raw
	if raw == nil || r.at != g.last.off {
		raw, _ = r.read(g.last.off, g.last.size) // nil: the sum of nothing, which it will not have
	}
	g.last.sum = sumOf(raw)
}

// goesOn says whether the file st may be the one that was read, written on or
// as it was: not when it is another file, is shorter, or was written without
// growing.
func (g *reading) goesOn(st fs.FileInfo) bool {
	was := g.file.Size()
	return os.SameFile(g.file, st) && (st.Size() > was || st.Size() == was && st.ModTime().Equal(g.file.ModTime()))
}

// readFile reads a segment's file from its beginning, or on from so where that
// is a reading of it. The reading it returns is one to go on with; nil: there
// is none.
func (i *Index) readFile(seg *Segment, so *reading) (*reading, measured, error) {
	st, err := os.Stat(seg.Path)
	if err != nil {
		return nil, measured{}, err
	}
	seg.Bytes = st.Size()
	if so != nil && !so.goesOn(st) {
		so = nil
	}
	f, err := i.open(*seg)
	if err != nil {
		return so, measured{}, err
	}
	defer func() { _ = f.Close() }()
	// The file that was opened is the one that was looked at, or not the one
	// that was read. On Windows a FileInfo learns which file it is of only when
	// it is first compared, so that has to be done here for the next pass too.
	if again, err := os.Stat(seg.Path); err != nil || !os.SameFile(st, again) {
		so = nil
	}
	so, m, err := readOn(inChunks(f, f.Size(), f), so)
	if so == nil || so.toEnd {
		return nil, m, err
	}
	so.file = st
	return so, m, err
}

// forget drops the readings of the recordings that are not written any more:
// closed, gone, or no longer the file that was read.
func (i *Index) forget(found []Segment, now time.Time) {
	written := make(map[segKey]string, len(i.growing))
	for _, seg := range found {
		if k := key(seg.Camera, seg.Stream, seg.Start); i.growing[k] != nil && i.written(seg, now) {
			written[k] = seg.Path
		}
	}
	for k, so := range i.growing {
		st, err := os.Stat(written[k]) // "": none
		if err != nil || !so.goesOn(st) {
			delete(i.growing, k)
		}
	}
}
