package archive

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"

	amp4 "github.com/abema/go-mp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
)

// A recording can be damaged, or made by someone who may write to the
// archive (#272): what its boxes claim is checked against the bytes they
// have before the MP4 libraries, which allocate by the claim, read them.
// Every check is of one header or one fragment, so that a reader needs no
// more of a file than that.

// Bounds on one header or fragment. The engine writes a fragment a second:
// 11 boxes, one run per track and, of a camera of 15 pictures a second with
// sound, 65 samples (measured on MediaMTX v1.21.3, 1080p and 4K).
const (
	// maxNesting is the deepest box checkBoxes looks into: a track's stbl
	// lies at 5 (moov, trak, mdia, minf, stbl) with its boxes one below.
	maxNesting = 6
	// maxBoxes is for all boxes looked at; a header of two tracks has 34.
	maxBoxes = 256
	// maxRuns is for the runs of samples of a fragment. The library copies a
	// track's samples again for every run.
	maxRuns = 16
	// maxFragmentSamples is for a fragment of a recording and of a span:
	// 120 pictures a second and sound in packets of 1 ms are 1120 in the
	// second that the engine is told to put in one, video.RecordPart. It
	// allows three of them; a longer part needs a higher bound.
	maxFragmentSamples = 4096
	// minSampleBytes is the least a sample takes in its run: the engine
	// writes its duration and its size, four bytes each.
	minSampleBytes = 4
	// maxDecodeTime keeps sums of decode times inside an int64.
	maxDecodeTime = 1 << 62
)

// ErrDamaged is a recording whose bytes are there and cannot be read.
var ErrDamaged = errors.New("archive: damaged recording")

// quiet is for what has been told already.
var quiet = slog.New(slog.DiscardHandler)

// errCrashed is an ErrDamaged that a panic was: more likely a bug of the hive
// than the recording's damage, so nothing is remembered of it for good.
var errCrashed = errors.New("reading it failed inside the hive")

// asDamaged is err as ErrDamaged and nothing else: the libraries answer
// io.EOF for a box that is short, which readers of a span would take for
// its end.
func asDamaged(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrDamaged, err.Error())
}

// decodeInit reads a segment header: its boxes from ftyp to moov.
func decodeInit(raw []byte) (*fmp4.Init, error) {
	if err := checkBoxes(raw); err != nil {
		return nil, err
	}
	var init fmp4.Init
	if err := init.Unmarshal(bytes.NewReader(raw)); err != nil {
		return nil, asDamaged(err)
	}
	return &init, nil
}

// decodeParts reads fragments (moof and mdat), usually one. Their samples
// point into raw and share no byte of it, so a copy of them is no larger.
func decodeParts(raw []byte) (fmp4.Parts, error) {
	if err := checkBoxes(raw); err != nil {
		return nil, err
	}
	var parts fmp4.Parts
	if err := parts.Unmarshal(raw); err != nil {
		return nil, asDamaged(err)
	}
	if err := checkPayloads(raw, parts); err != nil {
		return nil, err
	}
	return parts, nil
}

// checkPayloads refuses samples that share bytes. The engine and the muxer
// write them one after the other in the order of their runs, so each has to
// begin behind the one before.
func checkPayloads(raw []byte, parts fmp4.Parts) error {
	end := 0
	for _, p := range parts {
		for _, t := range p.Tracks {
			for _, s := range t.Samples {
				at := cap(raw) - cap(s.Payload) // it is a slice of raw
				if at < end {
					return fmt.Errorf("%w: a sample at byte %d, inside the one before it, which ends at %d", ErrDamaged, at, end)
				}
				end = at + len(s.Payload)
			}
		}
	}
	return nil
}

// checkBoxes walks the boxes the libraries walk and refuses what would cost
// more than its bytes: more boxes, runs and samples than a fragment has,
// runs that claim samples they do not describe, boxes nested without end,
// and decode times that no sum can hold.
func checkBoxes(raw []byte) error {
	var c boxCount
	_, err := amp4.ReadBoxStructure(bytes.NewReader(raw), func(h *amp4.ReadHandle) (any, error) {
		b := h.BoxInfo
		if b.Size < b.HeaderSize || b.Size > uint64(len(raw))-b.Offset {
			return nil, fmt.Errorf("%q box of %d bytes", b.Type.String(), b.Size)
		}
		if len(h.Path) > maxNesting {
			return nil, errors.New("boxes nested too deep")
		}
		if c.boxes++; c.boxes > maxBoxes {
			return nil, fmt.Errorf("more than %d boxes", maxBoxes)
		}
		payload := raw[b.Offset+b.HeaderSize : b.Offset+b.Size]
		switch b.Type.String() {
		case "moov", "trak", "mdia", "minf", "stbl", "udta", "moof", "traf":
			return h.Expand()
		case "tfdt":
			return nil, checkDecodeTime(payload)
		case "trun":
			return nil, c.addRun(payload)
		}
		return nil, nil
	})
	return asDamaged(err)
}

// boxCount is what checkBoxes has seen of a header or fragment.
type boxCount struct{ boxes, runs, samples int }

// addRun checks a trun's payload: version and flags, the sample count, then
// the samples.
func (c *boxCount) addRun(payload []byte) error {
	if len(payload) < 8 {
		return errors.New("a run without a sample count")
	}
	n := binary.BigEndian.Uint32(payload[4:])
	if uint64(n)*minSampleBytes > uint64(len(payload)) {
		return fmt.Errorf("%d samples in a run of %d bytes", n, len(payload))
	}
	c.runs++
	c.samples += int(n)
	if c.runs > maxRuns || c.samples > maxFragmentSamples {
		return fmt.Errorf("%d samples in %d runs", c.samples, c.runs)
	}
	return nil
}

// checkDecodeTime checks a tfdt's payload: version and flags, then the
// decode time of the first sample, 64-bit from version 1 on.
func checkDecodeTime(payload []byte) error {
	if len(payload) >= 12 && payload[0] != 0 && binary.BigEndian.Uint64(payload[4:]) >= maxDecodeTime {
		return errors.New("a decode time beyond any recording")
	}
	return nil
}

// unharmed runs read, which reads the recording at *path. A panic in it, of
// the media library or our own, is that recording's damage and not the end
// of the hive: it is logged with the path and returned as ErrDamaged. read
// must not call back into code of the reader's user.
func unharmed(log *slog.Logger, path *string, read func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			log.Error("reading a recording failed inside the hive: a bug, or a file made to cause it", "path", *path, "panic", p, "stack", string(debug.Stack()))
			err = fmt.Errorf("%w: %w: %s: %v", ErrDamaged, errCrashed, *path, p)
		}
	}()
	return read()
}
