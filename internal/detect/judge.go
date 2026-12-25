package detect

import (
	"context"
	"fmt"

	"github.com/camhive/hive/internal/pull"
)

// Judge has the sidecar look at one keyframe after the other, for a program
// that has them from a recording (tools/detectscore). The sidecar, its box,
// the requests and the checks of its answers are a Detector's; there is no
// queue, no CPU budget and no second start. The Hive itself does not use it.
type Judge struct {
	s    sidecar
	gone error // why the sidecar cannot be asked any longer
}

// Look is what the sidecar says of one keyframe.
type Look struct {
	Refused string  // the code of a refusal: no decision
	Score   float64 // of the best person, whatever the Threshold; 0: none at Model.MinScore or above
	Box     Box
	Picture []byte // as a Decision's; nil without a person
}

// Model is what looks at the pictures.
type Model struct {
	Name     string  `json:"model"`
	Version  string  `json:"version"`   // the sidecar's
	MinScore float64 `json:"min_score"` // the sidecar does not report a lower one
}

// NewJudge starts the sidecar of cfg, which ends with ctx; of cfg it uses
// what says how to run it. It fails as New does, and when the start does.
func NewJudge(ctx context.Context, cfg Config) (*Judge, error) {
	cfg.applyDefaults()
	spawn, err := newSpawner(cfg)
	if err != nil {
		return nil, err
	}
	s, err := spawn(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNotStarted, err)
	}
	if err := s.handshake(); err != nil {
		return nil, fmt.Errorf("%w: %w", errNotStarted, s.end(err))
	}
	return &Judge{s: s}, nil
}

// Model says what this Judge runs.
func (j *Judge) Model() Model { return j.s.model() }

// Look has the sidecar look at a keyframe; full allows the larger pictures of
// a main stream, as Episode.Full. After an error the Judge is done: the
// sidecar crashed, hung or broke the protocol, and is gone.
func (j *Judge) Look(k pull.Keyframe, full bool) (Look, error) {
	if j.gone != nil {
		return Look{}, j.gone
	}
	r, ok := keyframeRequest(k, full)
	if !ok || !j.s.offers(r.codec) {
		return Look{Refused: "unsupported"}, nil
	}
	a, err := j.s.judge(r)
	if err != nil {
		j.gone = j.s.end(err)
		return Look{}, j.gone
	}
	if a.best == nil {
		return Look{Refused: a.refused}, nil
	}
	return Look{Score: a.best.score, Box: a.best.box, Picture: encodeCrop(a.best.rgb, a.best.width, a.best.height, maxPicture)}, nil
}

// Close ends the sidecar.
func (j *Judge) Close() {
	if j.gone == nil {
		j.gone = j.s.end(context.Canceled)
	}
}
