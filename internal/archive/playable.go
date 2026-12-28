package archive

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
)

// CopyPlayable copies fragmented MP4 from r to w keeping only its video
// tracks. Browsers refuse a whole file when one track is a format they
// cannot decode, and the engine records camera audio as it arrives (G.711
// becomes LPCM, "ipcm", which no browser plays), so archive playback would
// show nothing at all. Exports keep every track; this is for playback.
//
// Input that is not fragmented MP4, or has nothing to drop, is copied
// unchanged. Output ends after the last whole box when the input is cut off.
func CopyPlayable(w io.Writer, r io.Reader) error {
	var head bytes.Buffer
	keep, init, err := readInit(io.TeeReader(r, &head))
	if err != nil || keep == nil {
		return passThrough(w, head.Bytes(), r)
	}
	if _, err := w.Write(init); err != nil {
		return err
	}
	for {
		box, typ, err := readBox(r, maxSpanFragmentBytes)
		if err != nil {
			return endOfInput(err)
		}
		if typ == "moof" {
			mdat, _, err := readBox(r, maxSpanFragmentBytes)
			if err != nil {
				return endOfInput(err)
			}
			box = filterParts(append(box, mdat...), keep)
		}
		if _, err := w.Write(box); err != nil {
			return err
		}
	}
}

// readInit reads the boxes up to moov and returns the video track IDs and
// the init segment with only those tracks. keep is nil when every track is
// video (nothing to drop) or none is (dropping would leave nothing).
func readInit(r io.Reader) (keep map[int]bool, init []byte, err error) {
	raw, err := readHeader(r)
	if err != nil {
		return nil, nil, err
	}
	in, err := decodeInit(raw)
	if err != nil {
		return nil, nil, err
	}
	out := fmp4.Init{UserData: in.UserData}
	keep = map[int]bool{}
	for _, t := range in.Tracks {
		if t.Codec != nil && t.Codec.IsVideo() {
			keep[t.ID] = true
			out.Tracks = append(out.Tracks, t)
		}
	}
	if len(keep) == 0 || len(keep) == len(in.Tracks) {
		return nil, nil, nil
	}
	var buf seekablebuffer.Buffer
	if err := out.Marshal(&buf); err != nil {
		return nil, nil, err
	}
	return keep, buf.Bytes(), nil
}

// readHeader reads the boxes from ftyp up to and including moov.
func readHeader(r io.Reader) ([]byte, error) {
	var raw []byte
	for {
		box, typ, err := readBox(r, maxHeaderBytes-len(raw))
		if err != nil {
			return nil, err
		}
		if len(raw) == 0 && typ != "ftyp" {
			return nil, errors.New("archive: not an MP4 file")
		}
		raw = append(raw, box...)
		if typ == "moov" {
			return raw, nil
		}
	}
}

// filterParts rewrites a moof+mdat pair with only the kept tracks; a pair it
// cannot read is passed on as it is.
func filterParts(raw []byte, keep map[int]bool) []byte {
	parts, err := decodeParts(raw)
	if err != nil {
		return raw
	}
	var buf seekablebuffer.Buffer
	for _, p := range parts {
		tracks := p.Tracks[:0]
		for _, t := range p.Tracks {
			if keep[t.ID] {
				tracks = append(tracks, t)
			}
		}
		p.Tracks = tracks
		if len(tracks) == 0 {
			continue
		}
		if err := p.Marshal(&buf); err != nil {
			return raw
		}
	}
	return buf.Bytes()
}

// maxAhead is how much of a box readBox makes room for before it is there.
const maxAhead = 1 << 20

// readBox reads one whole top-level box of at most limit bytes, header
// included. What it holds grows with the bytes that arrive, whatever size
// the header claims (#272). A box over limit is an error that endOfInput
// does not take for the end of the input.
func readBox(r io.Reader, limit int) (box []byte, typ string, err error) {
	hdr, size, err := readBoxHeader(r)
	if err != nil {
		return nil, "", err
	}
	toEnd := size == 0
	if toEnd {
		size = uint64(limit) + 1 //nolint:gosec // limit is one of ours; one byte more than it tells that the box is over it
	} else if size > uint64(limit) { //nolint:gosec // as above
		return nil, "", fmt.Errorf("archive: %q box of %d bytes", hdr[4:8], size)
	}
	var buf bytes.Buffer
	buf.Grow(int(min(size, maxAhead)) + bytes.MinRead)
	buf.Write(hdr)
	_, err = io.CopyN(&buf, r, int64(size)-int64(len(hdr))) //nolint:gosec // at most limit+1
	switch {
	case toEnd && err == nil:
		return nil, "", fmt.Errorf("archive: %q box of more than %d bytes", hdr[4:8], limit)
	case toEnd && errors.Is(err, io.EOF):
		err = nil
	}
	return buf.Bytes(), string(hdr[4:8]), unexpected(err)
}

// readBoxHeader reads a box header; size is 0 for a box to the end of the
// stream, else at least the header's own length.
func readBoxHeader(r io.Reader) (hdr []byte, size uint64, err error) {
	hdr = make([]byte, 8)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return nil, 0, err
	}
	size = uint64(binary.BigEndian.Uint32(hdr))
	if size == 0 {
		return hdr, 0, nil
	}
	if size == 1 { // a 64-bit size follows
		hdr = append(hdr, make([]byte, 8)...)
		if _, err := io.ReadFull(r, hdr[8:]); err != nil {
			return nil, 0, unexpected(err)
		}
		size = binary.BigEndian.Uint64(hdr[8:])
	}
	if size < uint64(len(hdr)) {
		return nil, 0, errBadBox
	}
	return hdr, size, nil
}

func unexpected(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// errBadBox is a box size no box can have: the data from here is not MP4.
var errBadBox = errors.New("archive: bad box size")

// endOfInput: the input ended, cleanly, cut off mid-box or turned into
// something that is not MP4; the output so far is whole boxes either way.
// Other read errors are returned.
func endOfInput(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, errBadBox) {
		return nil
	}
	return err
}

func passThrough(w io.Writer, head []byte, r io.Reader) error {
	if _, err := w.Write(head); err != nil {
		return err
	}
	_, err := io.Copy(w, r)
	return err
}
