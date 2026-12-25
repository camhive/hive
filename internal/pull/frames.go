package pull

import (
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/pion/rtp"
)

// FrameFunc is told about each video access unit the pull forwards: when it
// arrived, its size in bytes and whether it is a keyframe (ADR-0020).
type FrameFunc func(at time.Time, size int, key bool)

// frameReader reassembles one video media's RTP packets into access units
// and reports their sizes. Its tap copies the keyframes for the object
// detector (ADR-0025); nothing else looks beyond NAL unit lengths and
// headers.
type frameReader struct {
	decode func(*rtp.Packet) ([][]byte, error)
	key    func([][]byte) bool
	emit   FrameFunc
	tap    *tap // nil: keyframes are not kept
}

// newFrameReader returns a reader for H.264 and H.265, nil for anything
// else. emit and ring may be nil.
func newFrameReader(f format.Format, emit FrameFunc, ring *Ring) *frameReader {
	r := &frameReader{emit: emit}
	switch f := f.(type) {
	case *format.H264:
		d, err := f.CreateDecoder()
		if err != nil {
			return nil
		}
		r.decode, r.key = d.Decode, h264.IsRandomAccess
	case *format.H265:
		d, err := f.CreateDecoder()
		if err != nil {
			return nil
		}
		r.decode, r.key = d.Decode, h265.IsRandomAccess
	default:
		return nil
	}
	if emit == nil {
		r.emit = func(time.Time, int, bool) {}
	}
	if ring != nil {
		r.tap = newTap(f, ring)
	}
	return r
}

// packet consumes one RTP packet; a completed access unit is reported.
// Incomplete or damaged units are skipped: the next one starts afresh.
func (r *frameReader) packet(pkt *rtp.Packet) {
	if r.tap != nil {
		r.tap.loss.arrived(pkt)
	}
	au, err := r.decode(pkt)
	if err != nil {
		if r.tap != nil {
			r.tap.loss.failed(pkt, err)
		}
		return
	}
	size := 0
	for _, nalu := range au {
		size += len(nalu)
	}
	at := time.Now()
	r.emit(at, size, r.key(au))
	if r.tap != nil {
		r.tap.unit(at, pkt, au)
	}
}

// videoFrames finds the first video media among medias that can be read and
// returns it with its reader; nil when there is none or nobody asks. The ring
// learns the codec in any case.
func videoFrames(medias []*description.Media, emit FrameFunc, ring *Ring) (*description.Media, *frameReader) {
	if emit == nil && ring == nil {
		return nil, nil
	}
	for _, m := range medias {
		if m.Type != description.MediaTypeVideo {
			continue
		}
		for _, f := range m.Formats {
			if r := newFrameReader(f, emit, ring); r != nil {
				return m, r
			}
			if ring != nil {
				ring.restart(Other)
			}
		}
	}
	return nil, nil
}
