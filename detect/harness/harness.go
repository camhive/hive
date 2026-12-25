// Package harness talks to camhive-detect for its tests and for the parity
// check (tools/detectparity). It follows docs/protocol/detect.md and has
// none of what a client in a hive needs: deadlines, restarts, queues.
package harness

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
)

// The request header's values.
const (
	TypeDetect   = 1
	TypeSelfTest = 2

	H264 = 1
	H265 = 2
	JPEG = 3

	SubStream = 1
	Full      = 2
)

const (
	headerSize = 12
	maxAnswer  = 1 << 20
)

// Request is one request; the zero ID is sent as it is, and refused.
type Request struct {
	ID        uint32
	Type      byte
	Codec     byte
	Limit     byte
	CropClass byte
	Reserved  uint32
	Payload   []byte
}

// Bytes is the request as it goes over the pipe, its length in front.
func (r Request) Bytes() []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(headerSize+len(r.Payload))) //nolint:gosec // test payloads are small
	b = binary.BigEndian.AppendUint32(b, r.ID)
	b = append(b, r.Type, r.Codec, r.Limit, r.CropClass)
	b = binary.BigEndian.AppendUint32(b, r.Reserved)
	return append(b, r.Payload...)
}

// Answer is any message of the sidecar, the ready message included.
type Answer struct {
	ID         uint32      `json:"id"`
	Status     string      `json:"status"`
	Code       string      `json:"code"`
	Message    string      `json:"message"`
	Width      int         `json:"width"`
	Height     int         `json:"height"`
	Detections []Detection `json:"detections"`
	Crop       *Crop       `json:"crop"`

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

	// CropRGB is what follows the JSON.
	CropRGB []byte `json:"-"`
}

// Detection is one object found.
type Detection struct {
	Class string     `json:"class"`
	Score float64    `json:"score"`
	Box   [4]float64 `json:"box"`
}

// Crop describes the bytes after the JSON.
type Crop struct {
	Detection int `json:"detection"`
	Width     int `json:"width"`
	Height    int `json:"height"`
}

// Best is the highest score of class, 0 without one.
func (a Answer) Best(class string) float64 {
	for _, d := range a.Detections { // sorted by score
		if d.Class == class {
			return d.Score
		}
	}
	return 0
}

// Sidecar is one running camhive-detect.
type Sidecar struct {
	Ready  Answer
	Stderr bytes.Buffer // read it after Wait
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    io.Reader
}

// Start runs binary with the model and reads the ready message.
func Start(binary, model string) (*Sidecar, error) {
	s := &Sidecar{cmd: exec.Command(binary, model)} //nolint:gosec,noctx // the caller's own build; ends when stdin does
	s.cmd.Stderr = &s.Stderr
	var err error
	if s.in, err = s.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	if s.out, err = s.cmd.StdoutPipe(); err != nil {
		return nil, err
	}
	if err = s.cmd.Start(); err != nil {
		return nil, err
	}
	if s.Ready, err = s.Read(); err != nil || s.Ready.Status != "ready" {
		_ = s.cmd.Process.Kill()
		_ = s.cmd.Wait()
		return nil, fmt.Errorf("no ready message: %w: %s", err, s.Stderr.String())
	}
	return s, nil
}

// PID is the sidecar's process id.
func (s *Sidecar) PID() int { return s.cmd.Process.Pid }

// Write sends raw bytes.
func (s *Sidecar) Write(b []byte) error {
	_, err := s.in.Write(b)
	return err
}

// Read reads one answer.
func (s *Sidecar) Read() (Answer, error) {
	var a Answer
	var head [8]byte
	if _, err := io.ReadFull(s.out, head[:]); err != nil {
		return a, err
	}
	size, text := binary.BigEndian.Uint32(head[:4]), binary.BigEndian.Uint32(head[4:])
	if size < 4 || size > maxAnswer || text > size-4 {
		return a, fmt.Errorf("answer of %d bytes with %d of JSON", size, text)
	}
	body := make([]byte, size-4)
	if _, err := io.ReadFull(s.out, body); err != nil {
		return a, err
	}
	if err := json.Unmarshal(body[:text], &a); err != nil {
		return a, fmt.Errorf("%w in %q", err, body[:text])
	}
	a.CropRGB = body[text:]
	return a, nil
}

// Do sends one request and reads its answer.
func (s *Sidecar) Do(r Request) (Answer, error) {
	if err := s.Write(r.Bytes()); err != nil {
		return Answer{}, err
	}
	a, err := s.Read()
	if err == nil && a.ID != r.ID {
		err = fmt.Errorf("answer to %d, asked %d: %+v", a.ID, r.ID, a)
	}
	return a, err
}

// Kill ends the sidecar at once.
func (s *Sidecar) Kill() {
	_ = s.cmd.Process.Kill()
	_ = s.cmd.Wait()
}

// Close ends stdin and waits; the exit code, or -1 after a signal.
func (s *Sidecar) Close() (int, error) {
	_ = s.in.Close()
	if _, err := io.Copy(io.Discard, s.out); err != nil {
		return -1, err
	}
	err := s.cmd.Wait()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	return 0, err
}
