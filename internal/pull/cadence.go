package pull

import (
	"slices"
	"time"
)

// CadenceState says whether a Stream's keyframes serve the object detector
// (ADR-0025).
type CadenceState string

// Cadence states.
const (
	CadenceUnknown CadenceState = "unknown" // not watched long enough
	CadenceRegular CadenceState = "regular" // at most 4 s apart
	CadenceSparse  CadenceState = "sparse"  // more than 4 s apart
	CadenceNone    CadenceState = "none"    // no IDR or CRA for a minute
	// Keyframes come, but none can be kept: the camera sent no parameter sets,
	// neither in the SDP nor in the Stream, or they are over keepBytes.
	CadenceUndecodable CadenceState = "undecodable"
)

// Cadence is how often a Stream sends keyframes.
type Cadence struct {
	State    CadenceState
	Interval time.Duration // the median of the last ones; 0 before two keyframes
}

const (
	cadenceGaps = 5                      // intervals the median is taken from
	sparseOver  = 4 * time.Second        // ADR-0025's limit
	jitter      = 250 * time.Millisecond // of arrival, so that a 4 s interval is not sparse
	lostOne     = 2 * sparseOver         // between two keyframes 4 s apart when the one between is lost
	noneAfter   = time.Minute            // without a keyframe
)

// cadence measures one session with a camera. A keyframe lost on the way
// doubles one interval, which the median of two or more leaves out. Until
// there are two, only what one lost or late keyframe cannot explain is sparse:
// a camera whose keyframes serve must not look otherwise after a reconnect.
type cadence struct {
	since time.Time // the last keyframe, or the first unit before any
	last  time.Time // the latest unit
	any   bool      // a keyframe came
	bare  bool      // the last one could not be kept
	gaps  []time.Duration
}

func (c *cadence) unit(at time.Time) {
	if c.since.IsZero() {
		c.since = at
	}
	c.last = at
}

func (c *cadence) keyframe(at time.Time, usable bool) {
	if c.any {
		if len(c.gaps) == cadenceGaps {
			c.gaps = slices.Delete(c.gaps, 0, 1)
		}
		c.gaps = append(c.gaps, at.Sub(c.since))
	}
	c.since, c.any, c.bare = at, true, !usable
}

func (c *cadence) read() Cadence {
	out := Cadence{State: CadenceUnknown}
	if len(c.gaps) > 0 {
		sorted := slices.Sorted(slices.Values(c.gaps))
		out.Interval = sorted[(len(sorted)-1)/2]
		switch {
		case out.Interval <= sparseOver+jitter:
			out.State = CadenceRegular
		case len(c.gaps) > 1 || out.Interval > lostOne+jitter:
			out.State = CadenceSparse
		}
	}
	switch without := c.last.Sub(c.since); {
	case without >= noneAfter:
		out.State = CadenceNone
	case c.bare:
		out.State = CadenceUndecodable
	case len(c.gaps) == 0 && without > lostOne+jitter: // so is the first interval, when it ends
		out.State = CadenceSparse
	}
	return out
}
