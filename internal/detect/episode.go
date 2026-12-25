package detect

import (
	"context"
	"time"

	"github.com/camhive/hive/internal/pull"
)

// Episode is a motion episode of a Camera (ADR-0020).
type Episode struct {
	ID        int64 // the caller's; its Decisions carry it
	Camera    string
	Start     time.Time // when the motion began, which is before it was confirmed
	Keyframes Keyframes // of the Camera's analysed Stream
	Full      bool      // the analysed Stream is the main stream: larger pictures are allowed
	// Snapshot, when set, is the source of the pictures instead of Keyframes:
	// it asks the Camera for one JPEG now (ADR-0025, decision 2).
	Snapshot func(ctx context.Context) ([]byte, error)
}

// Keyframes gives a consumer the keyframes of an episode; *pull.Ring does.
// Their At must carry the monotonic reading of the clock, as the Ring's does.
type Keyframes interface {
	Serve(ctx context.Context, start time.Time, c pull.Consumer)
}

// episode is an open Episode in the queue, which guards what changes.
type episode struct {
	Episode
	opened time.Time // when the Hive was told of it
	cancel context.CancelFunc

	waiting *job
	// paced is when the keyframe its pace counts from went to the sidecar: its
	// first, then each new one. Zero while none went.
	paced time.Time

	judged bool      // the last keyframe the sidecar was to judge got an answer
	looked time.Time // until when it was looked at: its beginning, then each answer and the next keyframe's turn
	blind  bool      // Config.Unwatched was told of it
}
