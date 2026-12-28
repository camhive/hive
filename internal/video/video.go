// Package video is the Hive's video engine boundary: ingest camera streams,
// record them continuously and serve live (WebRTC); the Hive reads the
// recordings itself (internal/archive, ADR-0019 §6). The
// only implementation today drives MediaMTX as a sidecar (ADR-0002); nothing
// outside this package knows MediaMTX exists.
package video

import (
	"context"
	"errors"
	"time"

	"github.com/camhive/hive/internal/pull"
)

// CameraID identifies a camera within a Hive. URL-path safe.
type CameraID string

// Stream names one of a camera's streams.
type Stream string

// Every camera exposes a main (full quality) and a sub (reduced) stream.
const (
	Main Stream = "main"
	Sub  Stream = "sub"
)

// Source is one camera stream the engine ingests and records.
type Source struct {
	Camera CameraID
	Stream Stream
	URL    string // rtsp://[user:pass@]host[:port]/path
	Audio  bool   // also take the camera's audio; off means the camera is never asked for it (ADR-0015)
	// Analyse reports this Stream's frame sizes for motion (ADR-0020); one
	// Stream per camera.
	Analyse bool
}

// Frame is one compressed video access unit of an analysed Source, as the
// Hive forwarded it (ADR-0020): when it arrived, its size and whether it is a
// keyframe. No pixels; nothing is decoded.
type Frame struct {
	At   time.Time
	Size int // bytes of the access unit's NAL units
	Key  bool
}

// Status is the live state of a source as seen by the engine.
type Status struct {
	Ready         bool     // frames are flowing
	Tracks        []string // codec names, e.g. "H264"
	BytesReceived int64
	Readers       int // current live viewers
	Video         Track
	// Failure is why the last attempt to connect the camera ended; it counts
	// while the source is not ready. Nil before the first one ended.
	Failure *pull.Failure
	// LoginInClear: in the last session that the camera answered, it took the
	// login in clear, where others on the network can read it (ADR-0017,
	// decision 10).
	LoginInClear bool
}

// Uptake is what becomes of a Source at the engine, as the Hive's own pull knows it
// (ADR-0002, second amendment of 2026-12-27).
type Uptake int

// Uptakes.
const (
	Untold  Uptake = iota // the engine has nothing to take yet, or it judged the stream itself
	Taken                 // the engine takes the video of the session that runs
	Refused               // the camera sends video, or the path is to be added, and the engine leaves that without an answer
)

// SourceUptake is the Uptake of one Source.
type SourceUptake struct {
	Camera CameraID
	Stream Stream
	Uptake Uptake
}

// Track is a stream's video as the engine receives it; zero fields
// are unknown.
type Track struct {
	Codec         string // e.g. "H264"
	Width, Height int
}

// videoCodecs are the engine's names of video codecs; the others in a
// stream's tracks are audio or metadata.
var videoCodecs = map[string]bool{"H264": true, "H265": true, "AV1": true, "VP8": true, "VP9": true,
	"M-JPEG": true, "MPEG-4 Video": true, "MPEG-1/2 Video": true}

// ICEUpdater is implemented by engines that can change their advertised
// STUN/TURN servers at runtime (the cloud pushes per-hive TURN credentials).
type ICEUpdater interface {
	SetICEServers(ctx context.Context, servers []ICEServer) error
}

// SegmentDurationSetter is implemented by engines that can change their
// segment length at runtime: encrypted streams record 2-minute segments so
// that little footage waits in clear before it is sealed (ADR-0019 §2).
type SegmentDurationSetter interface {
	SetSegmentDuration(ctx context.Context, d time.Duration) error
}

// Segment is one recorded archive file.
type Segment struct {
	Start    time.Time
	Duration time.Duration // zero when the engine cannot tell (e.g. file still open)
}

// Sentinel errors.
var (
	ErrNotFound = errors.New("video: source not found")
	ErrNotReady = errors.New("video: engine not running")
)

// Engine is what the Hive needs from a video backend.
type Engine interface {
	// Start launches the backend and blocks until it accepts control calls.
	Start(ctx context.Context) error
	// Stop terminates the backend. Safe to call more than once.
	Stop() error

	// AddSource starts ingesting and recording a stream. Idempotent: adding
	// the same camera/stream again replaces its configuration.
	AddSource(ctx context.Context, src Source) error
	// RemoveSource stops ingest and recording. Removing an unknown source is
	// not an error. Recorded segments are kept.
	RemoveSource(ctx context.Context, cam CameraID, s Stream) error

	// Status reports the live state of a source.
	Status(ctx context.Context, cam CameraID, s Stream) (Status, error)
	// Segments lists recorded segments of a source, oldest first.
	Segments(ctx context.Context, cam CameraID, s Stream) ([]Segment, error)

	// WHEPURL is the WebRTC-HTTP egress endpoint for live viewing.
	WHEPURL(cam CameraID, s Stream) string
}
