package archive

import (
	"bytes"
	"encoding/binary"
	"errors"
	"iter"
	"time"
)

// FMP4Duration is how long a fragmented MP4 plays, by the headers of its
// complete fragments, so a file still being written yields what is already
// there. At a header that is damaged it gives what comes before and
// ErrDamaged.
func FMP4Duration(data []byte) (time.Duration, error) {
	return lengthByHeaders(memory{bytes.NewReader(data)})
}

// FMP4SampleDurations lists the durations of the samples FMP4Duration adds
// up, in order. A recorder that dropped frames leaves one long sample where
// they were, which the total does not show (tools/sizing, #142).
//
// It reads the headers alone, one at a time (#293).
func FMP4SampleDurations(f SegmentFile) ([]time.Duration, error) {
	moov, off, err := readMoov(f)
	if err != nil {
		return nil, err
	}
	tr := timedTrack(moov)
	if tr.timescale == 0 {
		return nil, errors.New("archive: no timescale in moov")
	}
	var out []time.Duration
	for {
		moof, mdat, err := findFragment(f, off)
		if errors.Is(err, errTruncated) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		raw, err := readMoof(f, moof)
		if err != nil {
			return nil, err
		}
		parseMoof(raw[8:], tr, func(dur, n uint32) {
			for range n {
				out = append(out, fromTrackUnits(int64(dur), tr.timescale))
			}
		})
		off = mdat.off + mdat.size
	}
}

// track is what timing a segment needs of one track.
type track struct {
	id         uint32
	timescale  uint32
	defaultDur uint32 // from trex; 0 when absent
}

type mp4box struct {
	typ     string
	raw     []byte // header included
	payload []byte
}

// boxes gives data's top-level boxes, stopping at the first truncated one.
func boxes(data []byte) iter.Seq[mp4box] {
	return func(yield func(mp4box) bool) {
		for len(data) >= 8 {
			size := int(binary.BigEndian.Uint32(data[:4]))
			if size < 8 || size > len(data) || !yield(mp4box{typ: string(data[4:8]), raw: data[:size], payload: data[8:size]}) {
				return
			}
			data = data[size:]
		}
	}
}

// find returns the payload of the first child box with the given type.
func find(payload []byte, typ string) ([]byte, bool) {
	for b := range boxes(payload) {
		if b.typ == typ {
			return b.payload, true
		}
	}
	return nil, false
}

// timedTrack picks the track that times the segment: the first video track
// (handler "vide"), else the first track.
func timedTrack(moov []byte) track {
	var first, video *track
	for b := range boxes(moov) {
		if b.typ != "trak" {
			continue
		}
		t, handler := trakInfo(b.payload)
		if first == nil {
			first = &t
		}
		if handler == "vide" {
			video = &t
			break
		}
	}
	pick := first
	if video != nil {
		pick = video
	}
	if pick == nil {
		return track{}
	}
	pick.defaultDur = trexDefaultDuration(moov, pick.id)
	return *pick
}

// trakInfo reads a trak's ID (tkhd), timescale (mdhd) and handler type (hdlr).
func trakInfo(trak []byte) (track, string) {
	var t track
	if tkhd, ok := find(trak, "tkhd"); ok {
		t.id = versioned(tkhd, 12, 20)
	}
	mdia, ok := find(trak, "mdia")
	if !ok {
		return t, ""
	}
	if mdhd, ok := find(mdia, "mdhd"); ok {
		t.timescale = versioned(mdhd, 12, 20)
	}
	handler := ""
	if hdlr, ok := find(mdia, "hdlr"); ok && len(hdlr) >= 12 {
		handler = string(hdlr[8:12])
	}
	return t, handler
}

// versioned reads a 32-bit field of a full box whose offset depends on the
// version (v0: 32-bit times before it, v1: 64-bit); 0 when the box is short.
func versioned(box []byte, v0, v1 int) uint32 {
	off := v0
	if len(box) > 0 && box[0] == 1 {
		off = v1
	}
	if len(box) < off+4 {
		return 0
	}
	return binary.BigEndian.Uint32(box[off : off+4])
}

// trexDefaultDuration is the default sample duration trex declares for the
// track (0 when absent).
func trexDefaultDuration(moov []byte, id uint32) uint32 {
	mvex, ok := find(moov, "mvex")
	if !ok {
		return 0
	}
	for b := range boxes(mvex) {
		if b.typ == "trex" && len(b.payload) >= 16 && binary.BigEndian.Uint32(b.payload[4:8]) == id {
			return binary.BigEndian.Uint32(b.payload[12:16])
		}
	}
	return 0
}

// parseMoof visits the track's samples in one fragment.
func parseMoof(moof []byte, tr track, visit func(dur, n uint32)) {
	for b := range boxes(moof) {
		if b.typ == "traf" {
			parseTraf(b.payload, tr, visit)
		}
	}
}

// tfhdDefaultDuration is the default sample duration a tfhd declares, or
// fallback (the trex default) when it declares none.
func tfhdDefaultDuration(tfhd []byte, fallback uint32) uint32 {
	flags := binary.BigEndian.Uint32(tfhd[:4]) & 0xffffff
	off := 8 // version/flags + track_ID
	if flags&0x1 != 0 {
		off += 8 // base_data_offset
	}
	if flags&0x2 != 0 {
		off += 4 // sample_description_index
	}
	if flags&0x8 != 0 && len(tfhd) >= off+4 { // default-sample-duration-present
		return binary.BigEndian.Uint32(tfhd[off : off+4])
	}
	return fallback
}

// parseTraf visits one traf's samples if it belongs to the track.
func parseTraf(traf []byte, tr track, visit func(dur, n uint32)) {
	tfhd, ok := find(traf, "tfhd")
	if !ok || len(tfhd) < 8 || binary.BigEndian.Uint32(tfhd[4:8]) != tr.id {
		return
	}
	defaultDur := tfhdDefaultDuration(tfhd, tr.defaultDur)
	for b := range boxes(traf) {
		if b.typ == "trun" {
			parseTrun(b.payload, defaultDur, visit)
		}
	}
}

// parseTrun visits the samples of one run.
func parseTrun(trun []byte, defaultDur uint32, visit func(dur, n uint32)) {
	if len(trun) < 8 {
		return
	}
	flags := binary.BigEndian.Uint32(trun[:4]) & 0xffffff
	count := binary.BigEndian.Uint32(trun[4:8])
	off := 8
	if flags&0x1 != 0 {
		off += 4 // data_offset
	}
	if flags&0x4 != 0 {
		off += 4 // first_sample_flags
	}
	perSample := 0
	for _, bit := range []uint32{0x100, 0x200, 0x400, 0x800} { // duration, size, flags, cts offset
		if flags&bit != 0 {
			perSample += 4
		}
	}
	if flags&0x100 == 0 {
		visit(defaultDur, count)
		return
	}
	for k := uint32(0); k < count; k++ {
		p := off + int(k)*perSample
		if p+4 > len(trun) {
			break
		}
		visit(binary.BigEndian.Uint32(trun[p:p+4]), 1)
	}
}
