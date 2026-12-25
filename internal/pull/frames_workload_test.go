package pull

import (
	"runtime"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/format"
)

// The benchmark workload is what its comment says: one second of a 15 fps
// sub stream, a 20 kB keyframe and 14 P-frames of 400 B.
func TestFrameSecondIsOneSecondOfSubStream(t *testing.T) {
	var sizes []int
	var keys int
	r := newFrameReader(&format.H264{PayloadTyp: 96, PacketizationMode: 1}, func(_ time.Time, size int, key bool) {
		sizes = append(sizes, size)
		if key {
			keys++
		}
	}, nil)
	for _, p := range subStreamSecond() {
		r.packet(p)
	}
	if len(sizes) != 15 || keys != 1 || sizes[0] != 20_001 || sizes[1] != 400 {
		t.Fatalf("%d frames, %d keyframes, sizes %v", len(sizes), keys, sizes)
	}
	FrameSecond()() // runs without a reader to report to
}

// The workload includes the keyframe tap (ADR-0025): every second after the
// first leaves its keyframe in the ring, though the packets repeat.
func TestFrameSecondKeepsItsKeyframe(t *testing.T) {
	second, ring := framesOf(subStreamSecond())
	for range 5 {
		second()
	}
	if ring.count != 4 || len(ring.frames[0].Data) < 20_000 {
		t.Fatalf("%d keyframes kept in 5 s", ring.count)
	}
}

// What the ring drops is released: over half an hour of video, 40 MB of
// keyframes, leaves no more on the heap than the ring's few.
func TestKeyframesDoNotPileUpOnTheHeap(t *testing.T) {
	second, ring := framesOf(subStreamSecond())
	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	second()
	before := heap()
	for range 2000 {
		second()
	}
	after := heap()
	if ring.count != 2000 {
		t.Fatalf("%d keyframes kept, want 2000", ring.count)
	}
	if after > before+keepBytes {
		t.Fatalf("the heap grew from %d to %d bytes", before, after)
	}
	runtime.KeepAlive(second)
}
