package pull

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"
)

func annexB(nalus ...[]byte) []byte {
	var out []byte
	for _, n := range nalus {
		out = append(append(out, 0, 0, 0, 1), n...)
	}
	return out
}

// tapped feeds packets to a reader and returns the keyframes its ring kept.
func tapped(t *testing.T, f format.Format, pkts ...*rtp.Packet) []Keyframe {
	t.Helper()
	ring := NewRing()
	r := newFrameReader(f, nil, ring)
	if r == nil {
		t.Fatal("no reader")
	}
	for _, p := range pkts {
		r.packet(p)
	}
	return ring.kept(time.Time{})
}

func wantData(t *testing.T, got []Keyframe, codec Codec, want ...[]byte) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d keyframes %x, want %d", len(got), got, len(want))
	}
	for i, k := range got {
		if k.Codec != codec || !bytes.Equal(k.Data, want[i]) || k.At.IsZero() {
			t.Fatalf("keyframe %d: %s %x at %v, want %s %x", i, k.Codec, k.Data, k.At, codec, want[i])
		}
	}
}

var (
	sps264 = []byte{0x67, 0x42, 1}
	pps264 = []byte{0x68, 0xcb, 1}
	vps265 = []byte{0x40, 1, 1}
	sps265 = []byte{0x42, 1, 1}
	pps265 = []byte{0x44, 1, 1}
)

func fmt264() *format.H264 {
	return &format.H264{PayloadTyp: 96, PacketizationMode: 1, SPS: sps264, PPS: pps264}
}

func fmt265() *format.H265 {
	return &format.H265{PayloadTyp: 96, VPS: vps265, SPS: sps265, PPS: pps265}
}

// lead is two P-frames: whether a session's first unit is whole is unknown,
// so the reader takes keyframes only after them.
func lead() []*rtp.Packet {
	return []*rtp.Packet{pkt(1, 0, true, 0x41, 9), pkt(2, 3000, true, 0x41, 9)}
}

func lead265() []*rtp.Packet {
	return []*rtp.Packet{pkt(1, 0, true, 0x02, 1, 9), pkt(2, 3000, true, 0x02, 1, 9)}
}

func TestTapKeepsAnIDRWithTheParameterSetsOfTheSDPInFront(t *testing.T) {
	idr := []byte{0x65, 1, 2, 3}
	payload := bytes.Clone(idr)
	p := pkt(3, 6000, true, payload...)
	got := tapped(t, fmt264(), append(lead(), p, pkt(4, 9000, true, 0x41, 9))...)
	if !bytes.Equal(p.Payload, idr) {
		t.Fatalf("the packet was changed: %x", p.Payload) // it goes to the engine as the camera sent it
	}
	for i := range p.Payload { // the ring's bytes are its own, not the packet's
		p.Payload[i] = 0xff
	}
	wantData(t, got, H264, annexB(sps264, pps264, idr))
}

func TestTapUsesInBandParameterSetsOverThoseOfTheSDP(t *testing.T) {
	sps, pps0, pps1 := []byte{0x67, 0x42, 2}, []byte{0x68, 0xcb, 2}, []byte{0x68, 0x40, 2}
	idr := []byte{0x65, 1}
	got := tapped(t, fmt264(), append(lead(),
		// SPS and both PPS in the keyframe's own unit, with an AUD and an SEI, which are not needed.
		pkt(3, 6000, false, 0x09, 0xf0), pkt(4, 6000, false, sps...), pkt(5, 6000, false, pps0...), pkt(6, 6000, false, pps1...),
		pkt(7, 6000, false, 0x06, 5, 1, 0, 0x80), pkt(8, 6000, false, idr...), pkt(9, 6000, true, 0x65, 2),
		// The next keyframe comes without its own: the last ones count.
		pkt(10, 9000, true, idr...))...)
	wantData(t, got, H264, annexB(sps, pps0, pps1, idr, []byte{0x65, 2}), annexB(sps, pps0, pps1, idr))
}

func TestTapUsesParameterSetsSentAsTheirOwnUnit(t *testing.T) {
	f := &format.H264{PayloadTyp: 96, PacketizationMode: 1} // nothing in the SDP
	sps, pps, idr := []byte{0x67, 0x42, 3}, []byte{0x68, 0xcb, 3}, []byte{0x65, 1}
	got := tapped(t, f, append(lead(),
		pkt(3, 6000, true, idr...), // cannot be decoded: no parameter sets yet
		pkt(4, 9000, true, sps...), pkt(5, 12000, true, pps...), pkt(6, 15000, true, idr...))...)
	wantData(t, got, H264, annexB(sps, pps, idr))
}

func TestTapKeepsItsOwnCopyOfInBandParameterSets(t *testing.T) {
	ring := NewRing()
	r := newFrameReader(&format.H264{PayloadTyp: 96, PacketizationMode: 1}, nil, ring)
	sps, pps, idr := []byte{0x67, 0x42, 3}, []byte{0x68, 0xcb, 3}, []byte{0x65, 1}
	want := annexB(sps, pps, idr)
	for _, p := range append(lead(), pkt(3, 6000, true, sps...), pkt(4, 9000, true, pps...), pkt(5, 12000, true, idr...)) {
		r.packet(p)
		for i := range p.Payload { // the packet's buffer belongs to its sender
			p.Payload[i] = 0xff
		}
	}
	wantData(t, ring.kept(time.Time{}), H264, want)
}

// Without any parameter set the camera does send keyframes, but none that
// decodes: camera care must not be told that there are none.
func TestTapSaysThatKeyframesWithoutParameterSetsDoNotDecode(t *testing.T) {
	ring := NewRing()
	r := newFrameReader(&format.H264{PayloadTyp: 96, PacketizationMode: 1}, nil, ring)
	for _, p := range append(lead(), pkt(3, 6000, true, 0x65, 1)) {
		r.packet(p)
	}
	wantData(t, ring.kept(time.Time{}), H264)
	if got := ring.Cadence(); got != (Cadence{State: CadenceUndecodable}) {
		t.Fatalf("%+v", got)
	}
}

func TestTapSaysWhenNoKeyframesCome(t *testing.T) {
	ring := NewRing()
	tap := newTap(fmt264(), ring)
	at := time.Now()
	for i := range uint32(61) {
		tap.unit(at.Add(time.Duration(i)*time.Second), pkt(0, i, true, 0x41), [][]byte{{0x41, 1}})
	}
	if got := ring.Cadence(); got != (Cadence{State: CadenceNone}) {
		t.Fatalf("%+v", got)
	}
}

// A keyframe over the ring's byte limit is one the Stream sends, so the
// cadence counts it, but it is not even copied, and it serves nobody.
func TestTapDoesNotCopyAKeyframeTooLargeToKeep(t *testing.T) {
	ring := NewRing()
	tap := newTap(fmt264(), ring)
	at := time.Now()
	send := func(size int) uint64 {
		au := [][]byte{append([]byte{0x65}, make([]byte, size-1)...)}
		var before, after runtime.MemStats
		p := pkt(0, uint32(at.UnixMilli()), true, 0x65)
		runtime.ReadMemStats(&before)
		tap.unit(at, p, au)
		runtime.ReadMemStats(&after)
		at = at.Add(2 * time.Second)
		return after.TotalAlloc - before.TotalAlloc
	}
	fits := keepBytes - 3*4 - len(sps264) - len(pps264) // with the start codes
	send(fits)
	if n, size := ring.held(); n != 1 || size != keepBytes {
		t.Fatalf("%d keyframes, %d bytes held, want 1 of exactly the limit", n, size)
	}
	for _, size := range []int{fits + 1, 7 << 20} {
		if got := send(size); got > 64<<10 {
			t.Errorf("%d bytes allocated for a keyframe of %d", got, size)
		}
	}
	if n, _ := ring.held(); n != 1 {
		t.Fatalf("%d keyframes held, want the first to stay alone", n)
	}
	if got := ring.Cadence(); got != (Cadence{CadenceUndecodable, 2 * time.Second}) {
		t.Fatalf("%+v", got)
	}
}

func TestTapIgnoresAbsurdParameterSets(t *testing.T) {
	huge := append([]byte{0x67}, make([]byte, maxSetBytes)...)
	idr := []byte{0x65, 1}
	got := tapped(t, fmt264(), append(lead(), pkt(3, 6000, true, huge...), pkt(4, 9000, true, idr...))...)
	wantData(t, got, H264, annexB(sps264, pps264, idr))
}

// Intra refresh: a recovery point is a random access point for the motion
// detector's size statistics, but needs the frames before it to decode.
func TestTapDoesNotTakeARecoveryPointWithoutAnIDR(t *testing.T) {
	var got frames
	ring := NewRing()
	r := newFrameReader(fmt264(), got.add, ring)
	for _, p := range append(lead(), pkt(3, 6000, false, 0x06, 6, 1, 0x84, 0x80), pkt(4, 6000, true, 0x41, 1)) {
		r.packet(p)
	}
	if all := got.all(); len(all) != 3 || !all[2].key {
		t.Fatalf("frames %v: the last must be a random access point", all)
	}
	wantData(t, ring.kept(time.Time{}), H264)
}

func TestTapKeepsH265IDRAndCRAOnly(t *testing.T) {
	for typ, keep := range map[byte]bool{1: false, 16: false, 19: true, 20: true, 21: true} {
		slice := []byte{typ << 1, 1, 7}
		got := tapped(t, fmt265(), append(lead265(), pkt(3, 6000, true, slice...))...)
		if !keep {
			wantData(t, got, H265)
			continue
		}
		wantData(t, got, H265, annexB(vps265, sps265, pps265, slice))
	}
}

func TestTapDropsUnitsWithMissingPackets(t *testing.T) {
	first, second := []byte{0x65, 1}, []byte{0x65, 2}
	whole := annexB(sps264, pps264, []byte{0x65, 5})
	// After the damage: P-frames, then a whole keyframe, which must be kept.
	// The P-frame behind it is there because the depacketizer runs one unit
	// late after a lost marker.
	recover264 := func(seq uint16) []*rtp.Packet {
		return []*rtp.Packet{pkt(seq, 90000, true, 0x41, 9), pkt(seq+1, 93000, true, 0x41, 9), pkt(seq+2, 96000, true, 0x65, 5), pkt(seq+3, 99000, true, 0x41, 9)}
	}
	for name, pkts := range map[string][]*rtp.Packet{
		"a middle slice": {pkt(3, 6000, false, first...), pkt(5, 6000, true, second...)},
		"the head":       {pkt(4, 6000, true, second...)},
		"a fragment":     {pkt(3, 6000, false, 0x7c, 0x85, 1), pkt(5, 6000, true, 0x7c, 0x45, 3)},
		"a fragment of the second slice": {pkt(3, 6000, false, first...),
			pkt(4, 6000, false, 0x7c, 0x85, 1), pkt(6, 6000, true, 0x7c, 0x45, 3)},
		"the tail":                   {pkt(3, 6000, false, first...), pkt(5, 9000, true, 0x41, 9)},
		"the tail and the next head": {pkt(3, 6000, false, first...), pkt(6, 9000, true, second...)},
		// The last fragment, with the marker and the timestamp of the packet
		// before it, completes the older unit, not its own.
		"the tail and the next head, in fragments": {pkt(3, 6000, false, 0x41, 8),
			pkt(6, 9000, false, 0x7c, 0x85, 1), pkt(7, 9000, true, 0x7c, 0x45, 3)},
		"nothing, but a slice comes twice": {pkt(3, 6000, false, first...), pkt(3, 6000, false, first...), pkt(4, 6000, true, second...)},
		"an unreadable packet":             {pkt(3, 6000, false, first...), pkt(4, 6000, false), pkt(5, 6000, true, second...)},
	} {
		t.Run(name, func(t *testing.T) {
			got := tapped(t, fmt264(), append(append(lead(), pkts...), recover264(pkts[len(pkts)-1].SequenceNumber+1)...)...)
			wantData(t, got, H264, whole)
		})
	}
	t.Run("the head, at the start of a session", func(t *testing.T) {
		got := tapped(t, fmt264(), append([]*rtp.Packet{pkt(1, 0, true, first...)}, recover264(2)...)...)
		wantData(t, got, H264, whole)
	})
	t.Run("also when it starts at sequence number 0", func(t *testing.T) {
		got := tapped(t, fmt264(), append([]*rtp.Packet{pkt(0, 0, true, first...)}, recover264(1)...)...)
		wantData(t, got, H264, whole)
	})
	t.Run("H.265 tail merges with the next unit", func(t *testing.T) {
		idr := []byte{19 << 1, 1, 1}
		got := tapped(t, fmt265(), append(lead265(), pkt(3, 6000, false, idr...), pkt(5, 9000, true, 0x02, 1, 9),
			pkt(6, 12000, true, 0x02, 1, 9), pkt(7, 15000, true, idr...))...)
		wantData(t, got, H265, annexB(vps265, sps265, pps265, idr))
	})
}

// Most cameras open a session with a keyframe. It is kept when it brings its
// own parameter sets and its first slice is the picture's first: then
// nothing it needs came before the session's first packet.
func TestTapKeepsTheKeyframeASessionStartsWith(t *testing.T) {
	first, second := []byte{0x65, 0x80, 1}, []byte{0x65, 0x40, 2}
	sps, pps := []byte{0x67, 0x42, 9}, []byte{0x68, 0xcb, 9} // not the SDP's
	whole := annexB(sps, pps, first, second)
	opening := func(rest ...*rtp.Packet) []*rtp.Packet {
		return append([]*rtp.Packet{pkt(7, 100, false, sps...), pkt(8, 100, false, pps...)}, rest...)
	}
	for name, tc := range map[string]struct {
		pkts []*rtp.Packet
		want [][]byte
	}{
		"parameter sets, then the slices": {opening(pkt(9, 100, false, first...), pkt(10, 100, true, second...)), [][]byte{whole}},
		"fragments":                       {opening(pkt(9, 100, false, 0x7c, 0x85, 0x80), pkt(10, 100, true, 0x7c, 0x45, 1)), [][]byte{annexB(sps, pps, first)}},
		"no marker, ended by the next":    {opening(pkt(9, 100, false, first...), pkt(10, 100, false, second...), pkt(11, 3000, true, 0x41, 9)), [][]byte{whole}},
		"no parameter sets of its own":    {[]*rtp.Packet{pkt(9, 100, false, first...), pkt(10, 100, true, second...)}, nil},
		"only the PPS":                    {opening(pkt(9, 100, false, first...), pkt(10, 100, true, second...))[1:], nil},
		"a gap inside":                    {opening(pkt(9, 100, false, first...), pkt(11, 100, true, second...)), nil},
		"a gap before the end":            {opening(pkt(9, 100, false, first...), pkt(11, 3000, true, 0x41, 9)), nil},
		"an unreadable packet inside":     {opening(pkt(9, 100, false, first...), pkt(10, 100, false), pkt(11, 100, true, second...)), nil},
		"the first slice is missing":      {opening(pkt(9, 100, true, second...)), nil},
		"a slice without content":         {opening(pkt(9, 100, true, 0x65)), nil},
	} {
		t.Run(name, func(t *testing.T) { wantData(t, tapped(t, fmt264(), tc.pkts...), H264, tc.want...) })
	}
}

// H.265 with layers: a keyframe is the base layer, which decodes alone.
// Slices and parameter sets of other layers are left out, and those alone
// are no keyframe.
func TestTapTakesTheBaseLayerOnly(t *testing.T) {
	base := []byte{38, 1, 0x80, 1}
	after := func(rest ...*rtp.Packet) []*rtp.Packet { // the parameter sets
		return slices.Concat([]*rtp.Packet{pkt(1, 0, false, vps265...), pkt(2, 0, false, sps265...), pkt(3, 0, false, pps265...)}, rest)
	}
	for layer, head := range map[int][2]byte{1: {0, 1<<3 | 1}, 32: {1, 1}} { // behind the type's bits
		upper, pps := []byte{38 | head[0], head[1], 0x80, 2}, []byte{68 | head[0], head[1], 7}
		got := tapped(t, fmt265(), after(pkt(4, 0, false, pps...), pkt(5, 0, false, base...), pkt(6, 0, true, upper...))...)
		wantData(t, got, H265, annexB(vps265, sps265, pps265, base))
		if got = tapped(t, fmt265(), after(pkt(4, 0, true, upper...))...); len(got) != 0 {
			t.Fatalf("layer %d alone was kept", layer) // the base layer's slice is missing
		}
	}
	// An aggregation packet may hold a NAL unit without a whole header.
	got := tapped(t, fmt265(), after(pkt(4, 0, true, 96, 1, 0, 1, 38, 0, 4, 38, 1, 0x80, 1))...)
	wantData(t, got, H265, annexB(vps265, sps265, pps265, base))
}

// Two pictures with one timestamp, which RTP does not allow: after a lost
// marker the depacketizer runs one unit late and joins them (#211).
func TestTapDropsTwoPicturesJoinedByTheirTimestamp(t *testing.T) {
	one, two, three := []byte{0x65, 0x80, 1}, []byte{0x65, 0x80, 2}, []byte{0x65, 0x80, 3}
	got := tapped(t, fmt264(), append(lead(),
		pkt(3, 6000, false, 0x41, 7), // its marker, seq 4, is lost
		pkt(5, 9000, true, 0x41, 8),
		pkt(6, 12000, true, one...),
		pkt(7, 12000, false, two...), pkt(8, 12000, true, 0x65, 0x40, 2),
		pkt(9, 15000, true, three...))...)
	wantData(t, got, H264, annexB(sps264, pps264, three))
}

func TestTapKeepsTheWholeKeyframeRightAfterADamagedUnit(t *testing.T) {
	idr := []byte{0x65, 5}
	got := tapped(t, fmt264(), append(lead(),
		pkt(4, 6000, true, 0x41, 8), // seq 3, its head, is lost
		pkt(5, 9000, true, idr...))...)
	wantData(t, got, H264, annexB(sps264, pps264, idr))
	got = tapped(t, fmt264(), append(lead(),
		pkt(3, 6000, false, 0x41, 7),                              // its marker, seq 4, is lost: the next unit brings it out
		pkt(5, 9000, false, 0x41, 8), pkt(6, 9000, true, 0x41, 8), // in two slices, so the depacketizer catches up
		pkt(7, 12000, true, idr...))...)
	wantData(t, got, H264, annexB(sps264, pps264, idr))
	idr = []byte{19 << 1, 1, 5}
	got = tapped(t, fmt265(), append(lead265(), pkt(4, 6000, true, 0x02, 1, 8), pkt(5, 9000, true, idr...))...)
	wantData(t, got, H265, annexB(vps265, sps265, pps265, idr))
}

// sent is one packet of the loss test's stream and the unit it belongs to.
type sent struct {
	pkt  *rtp.Packet
	unit int
}

// lossy is a stream of units in every packetization: each unit is a list of
// payloads, the last one with the marker.
func lossy(units [][][]byte) []sent {
	var out []sent
	seq := uint16(65530) // wraps on the way
	for u, payloads := range units {
		for i, p := range payloads {
			out = append(out, sent{pkt(seq, uint32(u)*3000, i == len(payloads)-1, p...), u})
			seq++
		}
	}
	return out
}

// Wherever a session starts and whatever up to three packets are lost, a
// keyframe kept is one the camera sent, whole. The one a session starts with
// is kept if it brings its parameter sets, as unit 3 does, and only then. Any
// other whole one is kept too, unless the unit before it was
// not ended by its marker, lost or in a packet that could not be read: its
// own head may be lost then. H.264's depacketizer may run one unit late from
// there on, so nothing is asked of it after such a unit.
func TestTapKeepsExactlyTheWholeKeyframes(t *testing.T) {
	for name, tc := range map[string]struct {
		f     format.Format
		units [][][]byte
		keys  map[int][]byte // the keyframes by unit
		late  bool           // the depacketizer may run one unit late
	}{
		// The first slice of each keyframe has 0x80 behind its header.
		"H.264": {fmt264(), [][][]byte{
			{{0x41, 1}}, {{0x65, 0x81}, {0x65, 2}}, {{0x41, 2}},
			{sps264, pps264, {0x65, 0x83}}, {{0x7c, 0x81, 3}, {0x7c, 0x41, 3}}, // a P-frame in two fragments
			{{0x65, 0x84}, {0x7c, 0x85, 5}, {0x7c, 0x05, 0x86}, {0x7c, 0x45, 7}},
			{{0x78, 0, 2, 0x65, 0x88, 0, 2, 0x65, 9}},
			{{0x7c, 0x85, 0x8a}, {0x7c, 0x45, 0x8b}, {0x65, 12}}, {{0x41, 4}}, {{0x41, 5}},
		}, map[int][]byte{
			1: annexB(sps264, pps264, []byte{0x65, 0x81}, []byte{0x65, 2}),
			3: annexB(sps264, pps264, []byte{0x65, 0x83}),
			5: annexB(sps264, pps264, []byte{0x65, 0x84}, []byte{0x65, 5, 0x86, 7}),
			6: annexB(sps264, pps264, []byte{0x65, 0x88}, []byte{0x65, 9}),
			7: annexB(sps264, pps264, []byte{0x65, 0x8a, 0x8b}, []byte{0x65, 12}),
		}, true},
		"H.265": {fmt265(), [][][]byte{
			{{2, 1, 1}}, {{38, 1, 0x81}, {38, 1, 2}}, {{2, 1, 2}},
			{vps265, {96, 1, 0, 3, 0x42, 1, 1, 0, 3, 0x44, 1, 1}, {38, 1, 0x83}}, {{98, 1, 0x81, 3}, {98, 1, 0x41, 3}},
			{{38, 1, 0x84}, {98, 1, 0x93, 5}, {98, 1, 0x13, 0x86}, {98, 1, 0x53, 7}},
			{{96, 1, 0, 3, 38, 1, 0x88, 0, 3, 38, 1, 9}},
			{{98, 1, 0x93, 0x8a}, {98, 1, 0x53, 0x8b}, {38, 1, 12}}, {{2, 1, 4}}, {{2, 1, 5}},
		}, map[int][]byte{
			1: annexB(vps265, sps265, pps265, []byte{38, 1, 0x81}, []byte{38, 1, 2}),
			3: annexB(vps265, sps265, pps265, []byte{38, 1, 0x83}),
			5: annexB(vps265, sps265, pps265, []byte{38, 1, 0x84}, []byte{38, 1, 5, 0x86, 7}),
			6: annexB(vps265, sps265, pps265, []byte{38, 1, 0x88}, []byte{38, 1, 9}),
			7: annexB(vps265, sps265, pps265, []byte{38, 1, 0x8a, 0x8b}, []byte{38, 1, 12}),
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			stream := lossy(tc.units)
			for a := range stream {
				for b := range stream {
					for c := range stream {
						lost := map[int]bool{a: true, b: true, c: true}
						checkKept(t, tc.f, stream, lost, tc.keys, tc.late)
					}
				}
			}
			for from := range stream {
				lost := map[int]bool{}
				for i := range from {
					lost[i] = true
				}
				checkKept(t, tc.f, stream, lost, tc.keys, tc.late)
				for a := from; a < len(stream); a++ {
					for b := a; b < len(stream); b++ {
						lost[a], lost[b] = true, true
						checkKept(t, tc.f, stream, lost, tc.keys, tc.late)
						delete(lost, a)
						delete(lost, b)
					}
				}
			}
		})
	}
}

// randomUnits returns n units in random packetizations and the keyframes
// among them with their unit. Each slice has a content of its own, so that a
// keyframe with a slice missing or from another one is not taken for one that
// was sent. The camera either sends its parameter sets with every keyframe,
// and then they change and never are the SDP's, or they are the SDP's and it
// sends them now and then. (Sets that change without coming with every
// keyframe are lost with their packet, and nothing would tell.)
func randomUnits(rnd *rand.Rand, codec Codec, n int) (units [][][]byte, keys map[string]int) {
	keys = map[string]int{}
	id, changing, version := 0, rnd.IntN(2) == 0, 0
	for u := range n {
		var nalus [][]byte
		key := u == 0 || rnd.IntN(3) == 0
		if key && changing && (version == 0 || rnd.IntN(2) == 0) {
			version++
		}
		if key && (changing || rnd.IntN(2) == 0) {
			nalus = append(nalus, setsOf(codec, version)...)
		}
		picture := make([][]byte, 1+rnd.IntN(3))
		for i := range picture {
			id++
			picture[i] = sliceOf(codec, key, i == 0, id, rnd.IntN(6))
		}
		if key {
			keys[string(annexB(append(setsOf(codec, version), picture...)...))] = u
		}
		units = append(units, packetized(rnd, codec, append(nalus, picture...)))
	}
	return units, keys
}

// sliceOf returns a slice of a keyframe or P-frame, made its own by id.
func sliceOf(codec Codec, key, first bool, id, padding int) []byte {
	head := map[Codec]map[bool][]byte{
		H264: {true: {0x65}, false: {0x41}},
		H265: {true: {19 << 1, 1}, false: {1 << 1, 1}},
	}[codec][key]
	bit := byte(0x40)
	if first {
		bit = 0x80 // the picture's first slice
	}
	return slices.Concat(head, []byte{bit, byte(id >> 8), byte(id), 0xaa}, bytes.Repeat([]byte{0xbb}, padding))
}

// setsOf returns the SDP's parameter sets for version 0, others for others.
// setsOf returns the SDP's parameter sets for version 0, others for others.
func setsOf(codec Codec, version int) [][]byte {
	sets := [][]byte{sps264, pps264}
	if codec == H265 {
		sets = [][]byte{vps265, sps265, pps265}
	}
	for i, s := range sets {
		sets[i] = append(bytes.Clone(s), bytes.Repeat([]byte{0xcc}, version)...)
	}
	return sets
}

// packetized puts a unit's NAL units into payloads: alone, two together in
// an aggregation packet, or in two to four fragments.
func packetized(rnd *rand.Rand, codec Codec, nalus [][]byte) (payloads [][]byte) {
	header, aggregate := 1, []byte{0x78}
	if codec == H265 {
		header, aggregate = 2, []byte{48 << 1, 1}
	}
	for len(nalus) > 0 {
		n := nalus[0]
		switch mode := rnd.IntN(3); {
		case mode == 0 && len(nalus) > 1:
			p := bytes.Clone(aggregate)
			for _, n := range nalus[:2] {
				p = append(append(p, 0, byte(len(n))), n...)
			}
			payloads, nalus = append(payloads, p), nalus[2:]
			continue
		case mode == 1 && len(n) >= header+4:
			fu := []byte{n[0]&0xe0 | 28, n[0] & 0x1f}
			if codec == H265 {
				fu = []byte{n[0]&0x81 | 49<<1, n[1], n[0] >> 1 & 0x3f}
			}
			parts := 2 + rnd.IntN(3)
			for i, rest := 0, n[header:]; i < parts; i++ {
				p := bytes.Clone(fu)
				size := 1
				if i == 0 {
					p[len(p)-1] |= 0x80
				}
				if i == parts-1 {
					p[len(p)-1] |= 0x40
					size = len(rest)
				}
				payloads, rest = append(payloads, append(p, rest[:size]...)), rest[size:]
			}
		default:
			payloads = append(payloads, n)
		}
		nalus = nalus[1:]
	}
	return payloads
}

// retimed gives some units the timestamp of the one before, against the RTP
// payload formats.
func retimed(rnd *rand.Rand, stream []sent) []sent {
	unit, ts := 0, uint32(0)
	for _, s := range stream {
		if s.unit != unit && rnd.IntN(6) != 0 {
			ts += 3000
		}
		unit, s.pkt.Timestamp = s.unit, ts
	}
	return stream
}

// disturbed is the stream as a bad network delivers it from some packet on:
// packets lost, sent twice or overtaken by later ones.
func disturbed(rnd *rand.Rand, stream []sent) []sent {
	var out []sent
	for _, s := range stream[rnd.IntN(len(stream)/2):] {
		switch rnd.IntN(20) {
		case 0:
			continue
		case 1:
			out = append(out, s)
		}
		out = append(out, s)
	}
	for range rnd.IntN(4) {
		i := rnd.IntN(len(out))
		j := min(i+1+rnd.IntN(3), len(out)-1)
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// Random streams of random units on a bad network: every keyframe kept is
// byte for byte one the camera sent, with the parameter sets it was coded
// with. The second seed is new in each run; to
// repeat a failure, put the logged one in its place.
func TestTapKeepsOnlySentKeyframesOnABadNetwork(t *testing.T) {
	const streams = 1500 // per codec and seed
	for _, seed := range []uint64{207, uint64(time.Now().UnixNano())} {
		for codec, f := range map[Codec]format.Format{H264: fmt264(), H265: fmt265()} {
			t.Run(fmt.Sprintf("%s seed %d", codec, seed), func(t *testing.T) {
				rnd := rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // a test's random streams
				kept, opening := 0, 0
				for n := range streams {
					ring := NewRing()
					r := newFrameReader(f, nil, ring)
					units, keys := randomUnits(rnd, codec, 12)
					stream := disturbed(rnd, retimed(rnd, lossy(units)))
					for _, s := range stream {
						before := ring.count
						r.packet(s.pkt)
						if ring.count == before {
							continue
						}
						kept++
						data := ring.frames[len(ring.frames)-1].Data
						unit, ok := keys[string(data)]
						if !ok {
							t.Fatalf("stream %d: kept %x, which the camera did not send", n, data)
						}
						if unit == stream[0].unit {
							opening++
						}
					}
				}
				t.Logf("%d keyframes kept in %d streams, %d of them the unit the session started with", kept, streams, opening)
				if kept < streams || opening == 0 {
					t.Fatal("too few keyframes kept: the test shows nothing")
				}
			})
		}
	}
}

// checkKept plays stream without the lost packets and checks each keyframe
// the ring was given.
func checkKept(t *testing.T, f format.Format, stream []sent, lost map[int]bool, keys map[int][]byte, late bool) {
	t.Helper()
	ring := NewRing()
	completed := 0
	r := newFrameReader(f, func(time.Time, int, bool) { completed++ }, ring)
	kept := map[string]bool{}
	missing, open := map[int]bool{}, map[int]bool{} // units; open: not ended by its marker
	first := -1                                     // the unit the session starts with
	for i, s := range stream {
		if lost[i] {
			missing[s.unit] = true
			open[s.unit] = open[s.unit] || s.pkt.Marker
			continue
		}
		if first < 0 {
			first = s.unit
		}
		before, units := ring.count, completed
		r.packet(s.pkt)
		open[s.unit] = s.pkt.Marker && completed == units
		if ring.count > before {
			kept[string(ring.frames[len(ring.frames)-1].Data)] = true
		}
	}
	for u, data := range keys {
		excused := open[u-1]
		for before := range u {
			excused = excused || late && open[before]
		}
		if u == first {
			excused = u != 3
		}
		switch k := kept[string(data)]; {
		case k && (missing[u] || u == first && u != 3):
			t.Fatalf("lost %v: unit %d was kept", lost, u)
		case !k && !missing[u] && !excused:
			t.Fatalf("lost %v: the whole unit %d was not kept", lost, u)
		}
		delete(kept, string(data))
	}
	for data := range kept {
		t.Fatalf("lost %v: kept %x, which the camera did not send", lost, data)
	}
}

func TestTapFollowsSequenceNumbersThroughTheirWrap(t *testing.T) {
	got := tapped(t, fmt264(), pkt(65533, 0, true, 0x41, 9), pkt(65534, 3000, true, 0x41, 9),
		pkt(65535, 6000, false, 0x65, 1), pkt(0, 6000, true, 0x65, 2))
	wantData(t, got, H264, annexB(sps264, pps264, []byte{0x65, 1}, []byte{0x65, 2}))
}

// The detector must know a Stream's codec, also one that has no keyframes to
// keep, to tell whether it can decode it.
func TestTheRingKnowsTheStreamsCodec(t *testing.T) {
	audio := &description.Media{Type: description.MediaTypeAudio, Formats: []format.Format{&format.G711{}}}
	for want, f := range map[Codec]format.Format{H264: fmt264(), H265: fmt265(), Other: &format.MJPEG{}} {
		ring := NewRing()
		if got := ring.Codec(); got != "" {
			t.Fatalf("before the camera connects: %q", got)
		}
		videoFrames([]*description.Media{audio, {Type: description.MediaTypeVideo, Formats: []format.Format{f}}}, nil, ring)
		if got := ring.Codec(); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
