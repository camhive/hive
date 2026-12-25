//go:build linux

package detect

import (
	"bytes"
	"errors"
	"image/jpeg"
	"math"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/camhive/hive/internal/pull"
)

func newJudge(t *testing.T, mode string) *Judge {
	t.Helper()
	j, err := NewJudge(t.Context(), Config{Binary: self(t), Model: "/fake-" + mode, addressSpace: math.MaxUint64, Deadline: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j.Close)
	return j
}

func says(command string) pull.Keyframe {
	return pull.Keyframe{Codec: pull.H264, Data: []byte(command)}
}

// #231: a Judge says what the sidecar says, below the threshold too.
func TestAJudgeGivesEveryScore(t *testing.T) {
	j := newJudge(t, "well")
	for command, want := range map[string]Look{
		"person 0.31":         {Score: 0.31, Box: Box{0.1, 0.2, 0.3, 0.9}},
		"person 0.9":          {Score: 0.9, Box: Box{0.1, 0.2, 0.3, 0.9}},
		"nobody":              {},
		"refuse not_keyframe": {Refused: "not_keyframe"},
	} {
		got, err := j.Look(says(command), false)
		if err != nil || got.Score != want.Score || got.Box != want.Box || got.Refused != want.Refused {
			t.Errorf("%s: %+v, %v", command, got, err)
		}
		if _, err := jpeg.Decode(bytes.NewReader(got.Picture)); (err == nil) != (want.Score > 0) {
			t.Errorf("%s: picture of %d bytes, %v", command, len(got.Picture), err)
		}
	}
	if m := j.Model(); m.MinScore != 0.2 || m.Name == "" || m.Version == "" {
		t.Errorf("model %+v", m)
	}
	if got, err := j.Look(pull.Keyframe{Codec: "av1", Data: []byte{1}}, false); err != nil || got.Refused == "" {
		t.Errorf("a codec that the protocol does not have: %+v, %v", got, err)
	}
}

func TestAJudgeWhoseSidecarFailsSaysWhy(t *testing.T) {
	for command, want := range map[string]error{"exit 3": errEnded, "garbage": errMalformed, "signal SEGV": errEnded} {
		j := newJudge(t, "well")
		if _, err := j.Look(says(command), false); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", command, err, want)
		}
		if _, err := j.Look(says("nobody"), false); !errors.Is(err, want) {
			t.Errorf("%s: afterwards %v, want %v again", command, err, want)
		}
	}
}

func TestAJudgeStartsOnlyASoundSidecar(t *testing.T) {
	for mode, want := range map[string]error{"unconfined": errUnconfined, "selftest": errSelfTest, "exit1": errEnded} {
		if j, err := NewJudge(t.Context(), Config{Binary: self(t), Model: "/fake-" + mode, addressSpace: math.MaxUint64}); !errors.Is(err, want) {
			t.Errorf("%s: %v, %v, want %v", mode, j, err, want)
		}
	}
	if _, err := NewJudge(t.Context(), Config{Binary: filepath.Join(t.TempDir(), "none")}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no sidecar: %v", err)
	}
	if _, err := NewJudge(t.Context(), Config{Binary: self(t), euid: func() int { return 0 }}); !errors.Is(err, ErrRoot) {
		t.Errorf("as root: %v", err)
	}
}

// The live detector and a Judge give the same picture the same score.
func TestAJudgeWithTheBuiltSidecar(t *testing.T) {
	binary, model := builtSidecar(t)
	j, err := NewJudge(t.Context(), Config{Binary: binary, Model: model, Deadline: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	raw, err := os.ReadFile("../../detect/testdata/person.h265")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := j.Look(pull.Keyframe{Codec: pull.H265, Data: raw}, false); err != nil || got.Score < 0.8 || len(got.Picture) == 0 {
		t.Fatalf("%+v, %v", got.Score, err)
	}
}

// A sidecar built without a decoder is not asked for it.
func TestAJudgeKnowsWhatItsSidecarDecodes(t *testing.T) {
	l := &lab{lacks: codecH265}
	s, _ := l.spawn(t.Context())
	j := &Judge{s: s}
	if got, err := j.Look(pull.Keyframe{Codec: pull.H265, Data: []byte("person 0.9")}, false); err != nil || got.Refused == "" || len(l.asked) != 0 {
		t.Errorf("%+v, %v, asked %v", got, err, l.asked)
	}
}

// Whatever a sidecar still says after it failed is no answer: it is ended
// once and never asked again.
func TestAJudgeIsDoneAfterAFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lab{}
		s, _ := l.spawn(t.Context())
		j := &Judge{s: s}
		for range 2 {
			if _, err := j.Look(says("hang"), false); !errors.Is(err, errDeadline) {
				t.Errorf("%v", err)
			}
		}
		j.Close()
		if len(l.asked) != 1 || l.alive.Load() != 0 {
			t.Errorf("asked %v, %d alive", l.asked, l.alive.Load())
		}
	})
}
