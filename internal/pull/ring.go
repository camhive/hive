package pull

import (
	"context"
	"slices"
	"sync"
	"time"
)

// What a Ring holds at most (ADR-0025).
const (
	keepFor   = 9 * time.Second
	keepCount = 5 // the newest and four older ones
	keepBytes = 1 << 20

	// Kept keyframes are this far apart, except the newest: at a shorter
	// interval keepCount of them would not reach back to an episode's start,
	// up to 7 s ago. 2 s, less the jitter of arrival, so that a 2 s interval
	// is not thinned.
	keepApart = 2*time.Second - jitter
)

// What an episode is given: at most episodeKept kept keyframes, then a new
// one at most every takeEvery.
const (
	episodeKept = 3
	takeEvery   = 2500 * time.Millisecond
)

// Keyframe is one keyframe of an analysed Stream that decodes on its own:
// the parameter sets, then the slices of the picture, as Annex B. Data is
// shared by all who hold the Keyframe and must not be changed.
type Keyframe struct {
	At    time.Time // when it arrived, on the clock of the motion episodes
	Codec Codec
	Data  []byte
}

// Consumer takes the keyframes of a motion episode, one call at a time.
type Consumer interface {
	// Take is given the next keyframe. It returns whether it found what it
	// looks for: the rest of the kept keyframes is then skipped.
	Take(ctx context.Context, k Keyframe) (found bool)
}

// kept is a keyframe in a Ring with its number among all it was given.
type kept struct {
	Keyframe
	n uint64
}

// Ring keeps the last keyframes of a Camera's analysed Stream in memory
// (ADR-0025), so that a motion episode, which is confirmed seconds after it
// began, still gets the pictures of its beginning. They are never decoded
// or written here and are dropped when they age out, also when the camera
// is gone. The packet path only appends under a short lock.
type Ring struct {
	mu      sync.Mutex
	frames  []kept // oldest first
	bytes   int
	count   uint64        // keyframes ever kept; the newest one's number
	aging   bool          // a timer will drop the oldest
	arrived chan struct{} // closed at the next keyframe; nil when nobody waits
	cadence cadence
	codec   Codec
}

// NewRing creates an empty Ring.
func NewRing() *Ring { return &Ring{} }

// restart begins a new session with the camera, whose Stream has this codec:
// what it sends now says nothing about the interval across the break.
func (r *Ring) restart(c Codec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cadence, r.codec = cadence{}, c
}

// Codec is that of the Stream since the camera last connected, "" before. Of
// Other no keyframe is kept.
func (r *Ring) Codec() Codec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.codec
}

// unit notes that the Stream sent an access unit of any kind.
func (r *Ring) unit(at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cadence.unit(at)
}

// keyframe notes that the Stream sent a keyframe, kept or not, and whether
// it can be: its parameter sets are known and it is not too large.
func (r *Ring) keyframe(at time.Time, usable bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cadence.keyframe(at, usable)
}

// keep adds a keyframe of at most keepBytes. It takes the place of the
// newest one if that came too soon after the one before it; then the oldest
// over the limits are dropped.
func (r *Ring) keep(k Keyframe) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n := len(r.frames); n > 1 && r.frames[n-1].At.Sub(r.frames[n-2].At) < keepApart {
		r.drop(n-1, n)
	}
	r.count++
	r.frames = append(r.frames, kept{k, r.count})
	r.bytes += len(k.Data)
	over := 0
	for size := r.bytes; len(r.frames)-over > keepCount || size > keepBytes; over++ {
		size -= len(r.frames[over].Data)
	}
	r.drop(0, over)
	if !r.aging {
		r.aging = true
		time.AfterFunc(keepFor, r.age)
	}
	if r.arrived != nil {
		close(r.arrived)
		r.arrived = nil
	}
}

// drop forgets the keyframes from index i up to j.
func (r *Ring) drop(i, j int) {
	for _, k := range r.frames[i:j] {
		r.bytes -= len(k.Data)
	}
	r.frames = slices.Delete(r.frames, i, j)
}

// expire drops the keyframes that aged out and returns in how long the
// next one will; 0 when none is left.
func (r *Ring) expire(now time.Time) time.Duration {
	for i, k := range r.frames {
		if left := keepFor - now.Sub(k.At); left > 0 {
			r.drop(0, i)
			return left
		}
	}
	r.drop(0, len(r.frames))
	return 0
}

// age runs when the oldest keyframe may have aged out and again for the
// next one, until none is left.
func (r *Ring) age() {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.expire(time.Now())
	r.aging = next > 0
	if r.aging {
		time.AfterFunc(next, r.age)
	}
}

// Serve gives c the keyframes of a motion episode that began at start:
// first the kept ones, oldest first and at most three, from the last one
// before start onwards, until c found something; then the newest one not
// given yet, at most every 2.5 s, until ctx (the episode) ends. The 2.5 s
// count from the first kept one, so the time c needs for the kept ones does
// not delay the first new one. A slow consumer misses keyframes; it never
// holds up the camera's packets.
func (r *Ring) Serve(ctx context.Context, start time.Time, c Consumer) {
	first, seen := r.episode(start, time.Now())
	var last time.Time // when c was given the first kept or the last new one; zero: never
	for _, k := range first {
		if ctx.Err() != nil {
			return
		}
		if last.IsZero() {
			last = time.Now()
		}
		if c.Take(ctx, k) {
			break
		}
	}
	for {
		if !last.IsZero() {
			sleep(ctx, time.Until(last.Add(takeEvery)))
		}
		k, n, ok := r.newer(ctx, seen)
		if !ok {
			return
		}
		seen, last = n, time.Now()
		c.Take(ctx, k)
	}
}

// episode returns the kept keyframes, as of now, for an episode that began at
// start and the number of the last of them; 0 when there is none.
func (r *Ring) episode(start, now time.Time) ([]Keyframe, uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.expire(now)
	from := slices.IndexFunc(r.frames, func(k kept) bool { return !k.At.Before(start) })
	if from < 0 {
		from = len(r.frames)
	}
	from = max(from-1, 0) // the one before the start
	given := r.frames[from:min(from+episodeKept, len(r.frames))]
	out := make([]Keyframe, 0, len(given))
	var last uint64
	for _, k := range given {
		out, last = append(out, k.Keyframe), k.n
	}
	return out, last
}

// newer waits for a keyframe after number seen and returns the newest with
// its number; false when ctx ended.
func (r *Ring) newer(ctx context.Context, seen uint64) (Keyframe, uint64, bool) {
	for ctx.Err() == nil {
		k, n, arrived := r.newest(seen, time.Now())
		if arrived == nil {
			return k, n, true
		}
		select {
		case <-ctx.Done():
		case <-arrived:
		}
	}
	return Keyframe{}, 0, false
}

// newest returns the newest keyframe as of now and its number when it came
// after number seen, otherwise a channel that closes when the next one arrives.
func (r *Ring) newest(seen uint64, now time.Time) (Keyframe, uint64, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.expire(now)
	if n := len(r.frames); n > 0 && r.frames[n-1].n > seen {
		return r.frames[n-1].Keyframe, r.frames[n-1].n, nil
	}
	if r.arrived == nil {
		r.arrived = make(chan struct{})
	}
	return Keyframe{}, 0, r.arrived
}

// Cadence says how the Stream has sent keyframes since the camera last
// connected.
func (r *Ring) Cadence() Cadence {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cadence.read()
}
