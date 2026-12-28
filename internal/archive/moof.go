package archive

import (
	"bytes"
	"errors"
	"fmt"

	amp4 "github.com/abema/go-mp4"
)

// trackRun is one track's samples in a fragment, as far as their timing
// goes: what a seek needs to skip a fragment without reading its mdat.
type trackRun struct {
	id      int
	base    uint64 // decode time of the first sample, in track units
	total   uint64 // all durations
	last    uint64 // duration of the last sample
	samples int
	sync    bool // holds a sync sample
}

// lastDTS is the decode time of the run's last sample.
func (r *trackRun) lastDTS() uint64 { return r.base + r.total - r.last }

// Flags of a trun box and of a sample, as fmp4.Parts reads them: the
// timing here must match what the full read sees.
const (
	trunDataOffsetPresent     = 0x1
	trunSampleDurationPresent = 0x100
	trunSampleSizePresent     = 0x200
	trunSampleFlagsPresent    = 0x400
	sampleIsNonSync           = 1 << 16
)

// nextMoof reads only the moof of the next fragment from off on, and
// returns its track runs and the offset after the fragment's mdat. It refuses
// what nextFragment refuses, so that whoever goes by the headers meets a
// damage where the row of the recording ends (#272).
// errTruncated: there is no complete one.
func nextMoof(f SegmentFile, off int64) ([]*trackRun, int64, error) {
	moof, mdat, err := findFragment(f, off)
	if err != nil {
		return nil, 0, err
	}
	raw, err := readMoof(f, moof)
	if err != nil {
		return nil, 0, err
	}
	runs, err := moofRuns(raw, uint64(moof.size+mdat.size)) //nolint:gosec // sizes are positive
	return runs, mdat.off + mdat.size, asDamaged(err)
}

// findFragment finds the next moof from off on and the box after it, its
// mdat. errTruncated: there is no complete fragment.
func findFragment(f SegmentFile, off int64) (moof, mdat boxHeader, err error) {
	if moof, err = findBox(f, off, "moof"); err != nil {
		return moof, mdat, err
	}
	if mdat, err = boxAt(f, moof.off+moof.size); err != nil {
		return moof, mdat, err
	}
	switch {
	case moof.size > maxHeaderBytes:
		err = fmt.Errorf("%w: moof of %d bytes", ErrDamaged, moof.size)
	case moof.size+mdat.size > maxFragmentBytes:
		err = fmt.Errorf("%w: fragment of %d bytes", ErrDamaged, moof.size+mdat.size)
	case mdat.typ != "mdat":
		err = fmt.Errorf("%w: %q after a moof", ErrDamaged, mdat.typ)
	}
	return moof, mdat, err
}

// readMoof reads a moof that findFragment found and checks its boxes.
func readMoof(f SegmentFile, moof boxHeader) ([]byte, error) {
	raw := make([]byte, moof.size)
	if err := readAt(f, raw, moof.off); err != nil {
		return nil, err
	}
	return raw, checkBoxes(raw)
}

// findBox finds the next top-level box of type typ from off on.
// errTruncated: there is none (boxAt answers it at the end of the file), or
// not yet, behind the offset it names.
func findBox(f SegmentFile, off int64, typ string) (boxHeader, error) {
	for {
		b, err := boxAt(f, off)
		if err != nil || b.typ == typ {
			return b, err
		}
		if b.toEnd {
			return b, errTruncated // the file may go on, and the box with it
		}
		off += b.size
	}
}

// moofRuns reads the timing of every track run in a moof, as fmp4.Parts
// reads it (tfhd defaults, no trex), and refuses what that and checkPayloads
// refuse of the fragment, which has size bytes.
func moofRuns(raw []byte, size uint64) ([]*trackRun, error) {
	m := moofReader{size: size}
	_, err := amp4.ReadBoxStructure(bytes.NewReader(raw), func(h *amp4.ReadHandle) (any, error) {
		if h.BoxInfo.ExtendToEOF { // of the fragment, beyond the moof
			return nil, errors.New("a box to the end inside a moof")
		}
		switch h.BoxInfo.Type.String() {
		case "moof", "traf":
			if err := m.enter(h.BoxInfo.Type.String(), len(h.Path)); err != nil {
				return nil, err
			}
			return h.Expand()
		case "mfhd", "tfhd", "tfdt", "trun":
			box, _, err := h.ReadPayload()
			if err != nil {
				return nil, err
			}
			return nil, m.add(box)
		case "mdat":
			return nil, errors.New("mdat inside a moof")
		}
		return nil, nil
	})
	if err == nil {
		err = m.whole()
	}
	return m.runs, err
}

// moofReader is what moofRuns has seen of a moof.
type moofReader struct {
	size     uint64
	numbered bool // mfhd was there
	runs     []*trackRun
	tfhd     *amp4.Tfhd // of the latest traf
	timed    bool       // it has its tfdt
	end      uint64     // of the latest sample's bytes
}

// enter begins a moof or a traf that lies depth deep.
func (m *moofReader) enter(typ string, depth int) error {
	if typ == "moof" {
		if depth > 1 {
			return errors.New("moof inside a moof")
		}
		return nil
	}
	if err := m.whole(); err != nil {
		return err
	}
	m.runs, m.tfhd, m.timed = append(m.runs, &trackRun{}), nil, false
	return nil
}

// whole says that the moof has its number, and its latest traf its headers.
func (m *moofReader) whole() error {
	if !m.numbered || len(m.runs) > 0 && (m.tfhd == nil || !m.timed) {
		return errors.New("a moof without all its headers")
	}
	return nil
}

// add takes one box of a moof, or of its latest traf, into account.
func (m *moofReader) add(box amp4.IBox) error {
	if _, ok := box.(*amp4.Mfhd); ok != (len(m.runs) == 0) || ok && m.numbered {
		return fmt.Errorf("%q out of its place", box.GetType().String())
	}
	switch b := box.(type) {
	case *amp4.Mfhd:
		m.numbered = true
	case *amp4.Tfhd:
		if m.tfhd != nil {
			return errors.New("two headers of a track")
		}
		m.tfhd, m.run().id = b, int(b.TrackID)
	case *amp4.Tfdt:
		if m.timed {
			return errors.New("two decode times of a track")
		}
		m.timed, m.run().base = true, b.GetBaseMediaDecodeTime()
	case *amp4.Trun:
		return m.addSamples(b)
	}
	return nil
}

func (m *moofReader) run() *trackRun { return m.runs[len(m.runs)-1] }

// addSamples adds a run's samples, whose bytes lie in the fragment one after
// the other, behind those of the run before.
func (m *moofReader) addSamples(trun *amp4.Trun) error {
	if m.tfhd == nil {
		return errors.New("trun before tfhd")
	}
	if len(trun.Entries) == 0 {
		return nil
	}
	if !trun.CheckFlag(trunDataOffsetPresent) {
		return errors.New("samples that do not say where they lie")
	}
	at := uint64(trun.DataOffset) //nolint:gosec // before the moof: far beyond the size
	if at < m.end {
		return fmt.Errorf("samples at byte %d, inside those before them, which end at %d", at, m.end)
	}
	r := m.run()
	for _, e := range trun.Entries {
		dur, flags, size := sampleOf(e, trun, m.tfhd)
		if size == 0 || at > m.size || uint64(size) > m.size-at {
			return fmt.Errorf("a sample of %d bytes at byte %d of %d", size, at, m.size)
		}
		at += uint64(size)
		r.total += uint64(dur)
		r.last = uint64(dur)
		r.samples++
		r.sync = r.sync || flags&sampleIsNonSync == 0
	}
	m.end = at
	return nil
}

// sampleOf is what a run says of a sample, or its track's header for it.
func sampleOf(e amp4.TrunEntry, trun *amp4.Trun, tfhd *amp4.Tfhd) (dur, flags, size uint32) {
	dur, flags, size = tfhd.DefaultSampleDuration, tfhd.DefaultSampleFlags, tfhd.DefaultSampleSize
	if trun.CheckFlag(trunSampleDurationPresent) {
		dur = e.SampleDuration
	}
	if trun.CheckFlag(trunSampleFlagsPresent) {
		flags = e.SampleFlags
	}
	if trun.CheckFlag(trunSampleSizePresent) {
		size = e.SampleSize
	}
	return dur, flags, size
}
