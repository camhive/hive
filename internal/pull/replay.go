package pull

import (
	"iter"
	"slices"
	"time"
)

// This file serves a program that scores a recording with the object detector
// (tools/detectscore, ADR-0025, decision 3): it goes through the code of the
// tap and of the Ring, so that it picks the keyframes, and the bytes of them,
// that a live episode got. The Hive itself does not use it.

// Recorded makes the Keyframe of a recorded access unit, with the parameter
// sets of the recording (for H.265 VPS, SPS, PPS, for H.264 SPS, PPS) unless
// the unit brings its own. It is false for a unit that the tap does not keep.
func Recorded(at time.Time, codec Codec, sets, unit [][]byte) (Keyframe, bool) {
	t := tap{codec: codec, sets: sdpSets(sets...)}
	switch codec {
	case H264:
		t.role, t.head = h264Role, 1
	case H265:
		t.role, t.head = h265Role, 2
	default:
		return Keyframe{}, false
	}
	keySlices, _ := t.read(slices.DeleteFunc(slices.Clone(unit), func(nalu []byte) bool { return len(nalu) == 0 }))
	if len(keySlices) == 0 || t.joined(keySlices) {
		return Keyframe{}, false
	}
	data := t.annexB(keySlices)
	return Keyframe{At: at, Codec: codec, Data: data}, data != nil
}

// Watched passes arrivals on and says in c, once it is left, how they came: a
// Stream whose keyframes do not serve is not what the live detector looks at
// (ADR-0025, decision 2).
func Watched(arrivals iter.Seq[Keyframe], c *Cadence) iter.Seq[Keyframe] {
	return func(yield func(Keyframe) bool) {
		var seen cadence
		defer func() { *c = seen.read() }()
		for k := range arrivals {
			seen.keyframe(k.At, true)
			if !yield(k) {
				return
			}
		}
	}
}

// Replay gives the keyframes that Serve gives a motion episode of the time
// from start to until, which was confirmed at asked, when they arrive as
// arrivals has them (oldest first) and its consumer takes no time and finds
// nothing. It reads no further than it must and holds what a Ring holds.
func Replay(arrivals iter.Seq[Keyframe], start, asked, until time.Time) iter.Seq[Keyframe] {
	return func(yield func(Keyframe) bool) {
		next, stop := iter.Pull(arrivals)
		defer stop()
		p := replay{ring: &Ring{aging: true}, next: next} // no timer: the clock is the recording's
		p.coming, p.more = next()
		p.advance(asked)
		first, seen := p.ring.episode(start, asked)
		for _, k := range first {
			if !yield(k) {
				return
			}
		}
		now := asked
		if len(first) > 0 {
			now = asked.Add(takeEvery)
		}
		for {
			k, n, at, ok := p.after(seen, now, until)
			if !ok || !yield(k) {
				return
			}
			seen, now = n, at.Add(takeEvery)
		}
	}
}

// replay is a Ring and the arrivals it has not seen yet.
type replay struct {
	ring   *Ring
	next   func() (Keyframe, bool)
	coming Keyframe
	more   bool // coming is one
}

// advance has the ring keep what arrived up to now.
func (p *replay) advance(now time.Time) {
	for p.more && !p.coming.At.After(now) {
		p.ring.keep(p.coming)
		p.coming, p.more = p.next()
	}
}

// after gives the first keyframe that is new to who has seen the ones up to
// seen and asks from now to until, with its number and when they got it.
func (p *replay) after(seen uint64, now, until time.Time) (Keyframe, uint64, time.Time, bool) {
	for now.Before(until) {
		p.advance(now)
		k, n, arrived := p.ring.newest(seen, now)
		if arrived == nil {
			return k, n, now, true
		}
		if !p.more {
			break
		}
		now = p.coming.At
	}
	return Keyframe{}, 0, now, false
}
