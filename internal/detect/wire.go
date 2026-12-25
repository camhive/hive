package detect

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/camhive/hive/internal/pull"
)

// The limits of docs/protocol/detect.md, protocol version 1.
const (
	protocolVersion = 1

	maxAnswer     = 1 << 20
	maxPayload    = 8 << 20
	maxDetections = 100
	maxCropSide   = 320
	maxClasses    = 255 // the crop class is one byte
)

// maxText is how much of the sidecar's own words goes into the log.
const maxText = 200

// Why a sidecar cannot be used, or not any longer.
var (
	errClosed     = errors.New("closed its pipe")
	errMalformed  = errors.New("broke the protocol")
	errProtocol   = errors.New("speaks another protocol version")
	errUnconfined = errors.New("runs without its confinement")
	errSelfTest   = errors.New("failed its self-test")
	errGaveUp     = errors.New("reported an error it does not survive")
	errDeadline   = errors.New("did not answer in time")
	errMemory     = errors.New("used too much memory")
	errEnded      = errors.New("ended by itself")
	errNotStarted = errors.New("did not start")
)

func malformed(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errMalformed, cut(fmt.Sprintf(format, args...)))
}

// codec is how a picture sent to the sidecar is compressed.
type codec byte

const (
	codecH264 codec = 1
	codecH265 codec = 2
	codecJPEG codec = 3
)

// codecNames are the ready message's.
var codecNames = map[codec]string{codecH264: "h264", codecH265: "h265", codecJPEG: "jpeg"}

// JPEG is the codec of a snapshot, for Detector.Decodes.
const JPEG pull.Codec = "jpeg"

// codecs are what a picture for the sidecar may come in.
var codecs = map[pull.Codec]codec{pull.H264: codecH264, pull.H265: codecH265, JPEG: codecJPEG}

// request asks for one picture to be judged; the zero request is the
// self-test.
type request struct {
	codec   codec
	full    bool // the size limit of a full stream instead of a sub stream's
	crop    byte // the class to crop, counted from 1
	payload []byte
}

// keyframeRequest is the request for a keyframe; false when the protocol has
// no room for it.
func keyframeRequest(k pull.Keyframe, full bool) (request, bool) {
	c, ok := codecs[k.Codec]
	if !ok || len(k.Data) == 0 || len(k.Data) > maxPayload {
		return request{}, false
	}
	return request{codec: c, full: full, payload: k.Data}, true
}

// header is everything before the payload, the length included.
func (r request) header(id uint32) []byte {
	kind, limit := byte(1), byte(1)
	switch {
	case r.codec == 0:
		kind, limit = 2, 0
	case r.full:
		limit = 2
	}
	b := binary.BigEndian.AppendUint32(nil, uint32(12+len(r.payload))) //nolint:gosec // at most maxPayload
	b = binary.BigEndian.AppendUint32(b, id)
	return append(b, kind, byte(r.codec), limit, r.crop, 0, 0, 0, 0)
}

// fits reports whether a picture of this size may be the answer's.
func (r request) fits(width, height int) bool {
	long, short := 1920, 1088
	if r.full {
		long, short = 3840, 2160
	}
	return min(width, height) >= 1 && max(width, height) <= long && min(width, height) <= short
}

// readFrame reads one message of the sidecar: its JSON text and what
// follows it.
func readFrame(r io.Reader) (text, rest []byte, err error) {
	var head [8]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errClosed, err)
	}
	size, n := binary.BigEndian.Uint32(head[:4]), binary.BigEndian.Uint32(head[4:])
	if size < 4 || size > maxAnswer || n > size-4 {
		return nil, nil, malformed("an answer of %d bytes with %d of JSON", size, n)
	}
	body := make([]byte, size-4)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, nil, fmt.Errorf("%w inside an answer: %w", errClosed, err)
	}
	return body[:n], body[n:], nil
}

// ready is the sidecar's first message.
type ready struct {
	ID          uint32   `json:"id"`
	Status      string   `json:"status"`
	Protocol    int      `json:"protocol"`
	Version     string   `json:"version"`
	Model       string   `json:"model"`
	Codecs      []string `json:"codecs"`
	Classes     []string `json:"classes"`
	MinScore    float64  `json:"min_score"`
	Confinement struct {
		NoNewPrivs bool `json:"no_new_privs"`
		Landlock   int  `json:"landlock"`
		Seccomp    bool `json:"seccomp"`
	} `json:"confinement"`

	person byte // the crop class of persons
}

func (r ready) confined() bool { return r.Confinement.Seccomp && r.Confinement.NoNewPrivs }

// offers reports whether the sidecar decodes c.
func (r ready) offers(c codec) bool { return slices.Contains(r.Codecs, codecNames[c]) }

// parseReady checks the ready message. A sidecar that is not confined is
// refused unless unconfined allows it.
func parseReady(text, rest []byte, unconfined bool) (ready, error) {
	var r ready
	if err := json.Unmarshal(text, &r); err != nil {
		return r, malformed("ready message: %v", err)
	}
	if r.ID != 0 || r.Status != "ready" || len(rest) > 0 {
		return r, malformed("message %d %q instead of the ready message", r.ID, cut(r.Status))
	}
	if err := r.usable(unconfined); err != nil {
		return r, err
	}
	if len(r.Codecs) == 0 {
		return r, malformed("no codecs")
	}
	person := slices.Index(r.Classes, class)
	if person < 0 || len(r.Classes) > maxClasses {
		return r, malformed("%d classes, person at %d", len(r.Classes), person)
	}
	r.Version, r.Model = cut(r.Version), cut(r.Model)
	r.person = byte(person + 1) //nolint:gosec // at most maxClasses
	return r, nil
}

// usable checks what the sidecar says about itself.
func (r ready) usable(unconfined bool) error {
	if r.Protocol != protocolVersion {
		return fmt.Errorf("%w: %d, want %d", errProtocol, r.Protocol, protocolVersion)
	}
	if !r.confined() && !unconfined {
		return errUnconfined
	}
	if r.MinScore < 0 || r.MinScore > 1 {
		return malformed("scores from %v", r.MinScore)
	}
	return nil
}

// answer is what the sidecar says to one request.
type answer struct {
	best *sighting // the best person; nil: none

	refused string // the code of a refusal; empty: the picture was judged
	message string
}

// sighting is one person in a picture and the raw picture of them.
type sighting struct {
	score         float64
	box           Box
	width, height int
	rgb           []byte
}

// reply is an answer's JSON.
type reply struct {
	ID         uint32      `json:"id"`
	Status     string      `json:"status"`
	Code       string      `json:"code"`
	Message    string      `json:"message"`
	Width      int         `json:"width"`
	Height     int         `json:"height"`
	Detections []detection `json:"detections"`
	Crop       *crop       `json:"crop"`
}

type crop struct {
	Detection int `json:"detection"` // its index
	Width     int `json:"width"`
	Height    int `json:"height"`
}

type detection struct {
	Class string    `json:"class"`
	Score float64   `json:"score"`
	Box   []float64 `json:"box"`
}

// refusals are the codes after which the sidecar serves on, by status.
var refusals = map[string][]string{
	"no_decision": {"not_keyframe", "too_large", "decode_failed", "unsupported"},
	"error":       {"bad_request"},
}

// parse checks the answer to request q with this id. An error means that
// the sidecar cannot be used any longer: it parses untrusted pictures, so
// its answers are not trusted either.
func (r ready) parse(id uint32, q request, text, rest []byte) (answer, error) {
	var a reply
	if err := json.Unmarshal(text, &a); err != nil {
		return answer{}, malformed("%v", err)
	}
	if err := a.answers(id); err != nil {
		return answer{}, err
	}
	switch {
	case q.codec == 0 && a.Status == "ok":
		return answer{}, nil
	case q.codec == 0:
		return answer{}, fmt.Errorf("%w: %s: %s", errSelfTest, cut(a.Code), cut(a.Message))
	case a.Status == "ok":
		return r.judged(q, a, rest)
	case !slices.Contains(refusals[a.Status], a.Code) || len(rest) > 0:
		return answer{}, malformed("status %q, code %q, %d bytes more", cut(a.Status), cut(a.Code), len(rest))
	}
	return answer{refused: a.Code, message: cut(a.Message)}, nil
}

// answers checks that this is the answer to request id, and not one of the
// errors after which the sidecar exits; those may carry id 0.
func (a reply) answers(id uint32) error {
	fatal := a.Status == "error" && (a.Code == "internal" || a.Code == "bad_length")
	if a.ID != id && (!fatal || a.ID != 0) {
		return malformed("an answer to request %d, asked %d", a.ID, id)
	}
	if fatal {
		return fmt.Errorf("%w: %s: %s", errGaveUp, a.Code, cut(a.Message))
	}
	return nil
}

// judged checks an answer with detections.
func (r ready) judged(q request, a reply, rgb []byte) (answer, error) {
	if !q.fits(a.Width, a.Height) {
		return answer{}, malformed("a picture of %dx%d", a.Width, a.Height)
	}
	if err := r.check(a.Detections); err != nil {
		return answer{}, err
	}
	best := slices.IndexFunc(a.Detections, func(d detection) bool { return d.Class == class })
	if best < 0 {
		if a.Crop != nil || len(rgb) > 0 {
			return answer{}, malformed("a crop of nobody, %d bytes", len(rgb))
		}
		return answer{}, nil
	}
	c, d := a.Crop, a.Detections[best]
	if c == nil || c.Detection != best || !c.holds(rgb, a.Width, a.Height) {
		return answer{}, malformed("crop %+v for detection %d with %d bytes", c, best, len(rgb))
	}
	return answer{best: &sighting{score: d.Score, box: Box{d.Box[0], d.Box[1], d.Box[2], d.Box[3]}, width: c.Width, height: c.Height, rgb: rgb}}, nil
}

// holds reports whether rgb is a crop of this size, out of a picture of
// width and height.
func (c crop) holds(rgb []byte, width, height int) bool {
	return min(c.Width, c.Height) >= 1 && c.Width <= min(width, maxCropSide) && c.Height <= min(height, maxCropSide) && c.Width*c.Height*3 == len(rgb)
}

// check goes over all detections: the best first, each of a known class,
// with a score and a box in range.
func (r ready) check(ds []detection) error {
	if len(ds) > maxDetections {
		return malformed("%d detections", len(ds))
	}
	last := 1.0
	for i, d := range ds {
		if !slices.Contains(r.Classes, d.Class) || d.Score < r.MinScore || d.Score > last || !inPicture(d.Box) {
			return malformed("detection %d: class %q, score %v after %v, box %v", i, d.Class, d.Score, last, d.Box)
		}
		last = d.Score
	}
	return nil
}

// inPicture reports whether b is left, top, right, bottom, each 0 to 1. JSON
// has no way to write a number that is not finite.
func inPicture(b []float64) bool {
	return len(b) == 4 && 0 <= b[0] && b[0] <= b[2] && b[2] <= 1 && 0 <= b[1] && b[1] <= b[3] && b[3] <= 1
}

// cut shortens the sidecar's text for the log.
func cut(s string) string { return s[:min(len(s), maxText)] }
