package detect

import (
	"context"
	"time"

	"github.com/camhive/hive/internal/pull"
)

// snapshots is an episode that is judged from the Camera's snapshots: the
// first is asked for at once, and each next one 2.5 s after the one before
// it, but never before that one was judged.
func (d *Detector) snapshots(ctx context.Context, e *episode) {
	for {
		next := time.After(pace)
		d.snapshot(ctx, e)
		select {
		case <-ctx.Done():
			return
		case <-next:
		}
	}
}

// snapshot asks for one picture and waits until it was judged. The Camera is
// not asked while detection pauses.
func (d *Detector) snapshot(ctx context.Context, e *episode) {
	if d.paused() {
		return
	}
	picture, err := e.Snapshot(ctx)
	// The picture may be larger than a sub stream's whatever Stream is analysed.
	r, ok := keyframeRequest(pull.Keyframe{Codec: JPEG, Data: picture}, true)
	if err != nil || !ok {
		d.judged(e, false)
		return
	}
	j := &job{request: r, at: time.Now(), found: make(chan bool, 1)}
	if !d.submit(e, j) {
		return
	}
	select {
	case <-j.found:
	case <-ctx.Done():
	}
}

func (d *Detector) paused() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.queue.paused
}
