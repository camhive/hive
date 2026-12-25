package pull

import (
	"bytes"
	"errors"
	"slices"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtph264"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtph265"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/pion/rtp"
)

// Codec is how a kept keyframe is compressed.
type Codec string

// Codecs whose keyframes are kept, and any other a Stream may have.
const (
	H264  Codec = "h264"
	H265  Codec = "h265"
	Other Codec = "other"
)

// maxSetBytes is the largest parameter set remembered; real ones have tens
// of bytes, and the camera's word is not trusted with more memory.
const maxSetBytes = 4 << 10

// maxSets is how many parameter sets of one type are remembered.
const maxSets = 4

// role is what a NAL unit is to a keyframe: the index of its parameter set
// type (in the order they precede a picture), a slice of an IDR or CRA
// picture, or neither.
type role int

const (
	roleOther role = -1
	roleSlice role = -2
)

func h264Role(nalu []byte) role {
	switch h264.NALUType(nalu[0] & 0x1F) {
	case h264.NALUTypeSPS:
		return 0
	case h264.NALUTypePPS:
		return 1
	case h264.NALUTypeIDR:
		return roleSlice
	default:
		return roleOther
	}
}

// h265Role leaves out the NAL units of other layers than the base layer
// (nuh_layer_id 0): the base layer decodes alone.
func h265Role(nalu []byte) role {
	if len(nalu) < 2 || nalu[0]&1 != 0 || nalu[1]>>3 != 0 {
		return roleOther
	}
	switch h265.NALUType((nalu[0] >> 1) & 0x3F) {
	case h265.NALUType_VPS_NUT:
		return 0
	case h265.NALUType_SPS_NUT:
		return 1
	case h265.NALUType_PPS_NUT:
		return 2
	// BLA pictures (types 16 to 18) are not taken on purpose: they come from
	// splicing streams, which a camera does not do.
	case h265.NALUType_IDR_W_RADL, h265.NALUType_IDR_N_LP, h265.NALUType_CRA_NUT:
		return roleSlice
	default:
		return roleOther
	}
}

// tap copies the keyframes out of one session's access units into a Ring
// (ADR-0025): IDR (H.264), IDR and CRA (H.265), never a mere recovery
// point, and never a unit that may miss packets.
type tap struct {
	ring  *Ring
	codec Codec
	role  func(nalu []byte) role
	head  int        // bytes of a NAL unit's header
	sets  [][][]byte // the latest parameter sets by type, starting with the SDP's
	loss  loss
}

// newTap returns the tap for a format newFrameReader reads.
func newTap(f format.Format, ring *Ring) *tap {
	switch f := f.(type) {
	case *format.H264:
		ring.restart(H264)
		return &tap{ring: ring, codec: H264, role: h264Role, head: 1, sets: sdpSets(f.SPS, f.PPS)}
	case *format.H265:
		ring.restart(H265)
		return &tap{ring: ring, codec: H265, role: h265Role, head: 2, sets: sdpSets(f.VPS, f.SPS, f.PPS), loss: loss{markers: true}}
	}
	return nil
}

func sdpSets(sets ...[]byte) [][][]byte {
	out := make([][][]byte, len(sets))
	for i, s := range sets {
		if len(s) > 0 {
			out[i] = [][]byte{s}
		}
	}
	return out
}

// unit reads the access unit the depacketizer completed at pkt.
func (t *tap) unit(at time.Time, pkt *rtp.Packet, au [][]byte) {
	t.ring.unit(at)
	keySlices, ownSets := t.read(au)
	whole := t.loss.whole(pkt, ownSets && len(keySlices) > 0 && t.opens(keySlices[0]))
	if !whole || len(keySlices) == 0 || t.joined(keySlices) {
		return
	}
	data := t.annexB(keySlices)
	t.ring.keyframe(at, data != nil)
	if data != nil {
		t.ring.keep(Keyframe{At: at, Codec: t.codec, Data: data})
	}
}

// joined reports whether the slices are of two pictures, joined by their
// timestamp.
func (t *tap) joined(keySlices [][]byte) bool { return slices.ContainsFunc(keySlices[1:], t.opens) }

// opens reports whether the slice is the first one of a picture. Both codecs
// say so in the bit behind the NAL unit's header: H.264's first_mb_in_slice
// is 0, coded as a single 1; H.265 has first_slice_segment_in_pic_flag.
func (t *tap) opens(slice []byte) bool {
	return len(slice) > t.head && slice[t.head]&0x80 != 0
}

// read returns the unit's IDR or CRA slices and whether it brought parameter
// sets of every type, and remembers those. A NAL unit the depacketizer
// returns is whole, also in a unit that misses others.
func (t *tap) read(au [][]byte) (keySlices [][]byte, ownSets bool) {
	var fresh [3][][]byte
	for _, nalu := range au {
		switch r := t.role(nalu); {
		case r == roleSlice:
			keySlices = append(keySlices, nalu)
		case r >= 0 && len(nalu) <= maxSetBytes && len(fresh[r]) < maxSets && !holds(fresh[r], nalu):
			fresh[r] = append(fresh[r], nalu)
		}
	}
	return keySlices, t.remember(fresh[:len(t.sets)])
}

// remember replaces the parameter sets of each type by the fresh ones and
// returns whether there were some of every type.
func (t *tap) remember(fresh [][][]byte) (all bool) {
	all = true
	for i, f := range fresh {
		if len(f) == 0 {
			all = false
		} else if !slices.EqualFunc(f, t.sets[i], bytes.Equal) {
			t.sets[i] = cloneAll(f)
		}
	}
	return all
}

// holds reports whether nalu is among nalus: a packet may arrive twice.
func holds(nalus [][]byte, nalu []byte) bool {
	return slices.ContainsFunc(nalus, func(n []byte) bool { return bytes.Equal(n, nalu) })
}

func cloneAll(nalus [][]byte) [][]byte {
	out := make([][]byte, len(nalus))
	for i, n := range nalus {
		out[i] = bytes.Clone(n) // out of the packet
	}
	return out
}

// annexB copies the parameter sets and the slices into one new Annex-B
// buffer; nil, and nothing copied, when a type of parameter set is missing
// or it is too large for the ring.
func (t *tap) annexB(keySlices [][]byte) []byte {
	if slices.ContainsFunc(t.sets, func(s [][]byte) bool { return len(s) == 0 }) {
		return nil
	}
	startCode := []byte{0, 0, 0, 1}
	nalus := [][]byte{nil} // so that a start code comes first
	for _, sets := range t.sets {
		nalus = append(nalus, sets...)
	}
	nalus = append(nalus, keySlices...)
	size := (len(nalus) - 1) * len(startCode)
	for _, n := range nalus {
		size += len(n)
	}
	if size > keepBytes {
		return nil
	}
	return bytes.Join(nalus, startCode)
}

// loss knows whether an access unit may miss packets: its RTP sequence
// numbers have a gap, or one of its packets could not be read. The packet
// after a gap may have lost the head of its own unit.
//
// So may the first packet of a session, unless the unit has all it needs:
// parameter sets of every type, the first slice of its picture and no loss
// since. (H.264 Baseline and Extended may send slices in any order and
// pictures twice, where the first slice proves less; cameras do not.)
//
// The H.264 depacketizer completes a unit at its marker or, when that is
// missing, while it reads the next unit, and does not say which. So loss
// follows what it can still hold: with nothing older than the packet's own
// timestamp, the unit completed is the packet's own. A marker and a packet
// before it with the same timestamp do not prove that: a unit in fragments
// brings out an older one only at its last fragment. The H.265 depacketizer
// goes by the marker alone: it joins such units and holds nothing after it.
type loss struct {
	markers bool // units end at a marker only (H.265)

	started bool
	next    uint16 // the sequence number expected
	damaged bool
	opening bool   // only because the session began with this unit
	until   uint32 // the RTP timestamp of the last damaged unit

	ts    uint32 // the RTP timestamp of the last packet
	holds bool   // the depacketizer may hold NAL units
	older bool   // and some may be of an earlier timestamp than ts
}

// arrived notes a packet before it is depacketized.
func (l *loss) arrived(pkt *rtp.Packet) {
	if !l.started || pkt.SequenceNumber != l.next {
		l.hit(pkt)
		l.opening = !l.started
	}
	l.started, l.next = true, pkt.SequenceNumber+1
	if pkt.Timestamp != l.ts {
		l.ts, l.older = pkt.Timestamp, l.holds
	}
}

// failed notes that the packet completed no unit: the depacketizer waits for
// more, or it could not read the packet and kept nothing of it.
func (l *loss) failed(pkt *rtp.Packet, err error) {
	if incomplete(err) {
		l.holds = true
		return
	}
	l.hit(pkt)
}

// hit marks the unit of pkt, and the one being assembled, as damaged.
func (l *loss) hit(pkt *rtp.Packet) {
	l.damaged, l.opening, l.until = true, false, pkt.Timestamp
}

// whole reports whether the unit completed at pkt has all its packets. The
// damage ends with the timestamp it was found at: a unit known to be of a
// later one is whole. Where the unit may be an older one, it counts as
// damaged too, and the depacketizer then holds pkt's own. complete says that
// the unit has all it needs from its head, see loss.
func (l *loss) whole(pkt *rtp.Packet, complete bool) bool {
	own, past := !l.older, pkt.Timestamp != l.until
	whole := !l.damaged || own && past || l.opening && complete
	l.damaged = l.damaged && !past
	l.holds, l.older = !own && !l.markers, false
	return whole
}

// incomplete reports whether the depacketizer only waits for more packets.
func incomplete(err error) bool {
	return errors.Is(err, rtph264.ErrMorePacketsNeeded) || errors.Is(err, rtph265.ErrMorePacketsNeeded)
}
