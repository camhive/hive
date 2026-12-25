package source

import (
	"bytes"
	"context"
	"errors"
	"image/color"
	"image/jpeg"
	"time"

	"github.com/camhive/hive/internal/detect"
	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/onvif"
)

// Why a Camera has no snapshot.
const (
	notONVIF     = "not_onvif"
	unsupported  = "unsupported"
	noJPEG       = "no_jpeg" // the detector's lack, not the camera's
	refused      = "address_refused"
	redirect     = "redirect"
	unauthorized = "unauthorized"
	downgrade    = "login_downgrade"
	tooLarge     = "too_large"
	notAPicture  = "not_a_picture"
	noAnswer     = "no_answer"
)

// lasting are those of a camera that was asked that do not pass by themselves.
var lasting = map[string]bool{unsupported: true, refused: true, redirect: true, unauthorized: true, downgrade: true, tooLarge: true}

// trial is what is known of the snapshot of a Camera as it was updated then,
// for one profile. Sources.mu guards what changes.
type trial struct {
	camera  string
	updated time.Time
	profile string
	fetcher fetcher // nil: nothing to ask

	works   bool
	problem string // the last one while it does not work; "" before the first trial
	fails   int    // in a row
	trials  int    // that failed since it last worked
	next    time.Time
	running bool // a trial is under way
}

func (t *trial) close() {
	if t.fetcher != nil {
		t.fetcher.Close()
	}
}

// try starts a trial of the Camera's snapshot if one is due.
func (s *Sources) try(ctx context.Context, c camera.Camera, stream camera.Stream) {
	profile := c.Streams[stream].ProfileToken
	if profile == "" { // a sub stream that the owner typed in
		profile = c.Streams[camera.Main].ProfileToken
	}
	id := string(c.ID)
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.trials[id]
	if t == nil || t.profile != profile {
		if t != nil {
			t.close()
		}
		t = &trial{camera: id, updated: c.UpdatedAt, profile: profile}
		s.trials[id] = t
		if why := s.nothingToAsk(c, profile); why != "" {
			s.failed(t, why)
			return
		}
		t.fetcher = s.open(c, profile)
	}
	if t.fetcher == nil || t.works || t.running || time.Now().Before(t.next) {
		return
	}
	t.running = true
	s.wg.Go(func() {
		_, _ = s.fetch(ctx, t) // the picture is dropped
		s.mu.Lock()
		defer s.mu.Unlock()
		t.running = false
	})
}

func (s *Sources) nothingToAsk(c camera.Camera, profile string) string {
	switch {
	case !s.o.Decodes(detect.JPEG): // first: then nothing done to the camera helps
		return noJPEG
	case c.Source.Kind != camera.SourceONVIF:
		return notONVIF
	case profile == "":
		return unsupported
	}
	return ""
}

var errPicture = errors.New("not a picture for the object detector")

// fetch gets a picture and notes how that went.
func (s *Sources) fetch(ctx context.Context, t *trial) ([]byte, error) {
	picture, err := t.fetcher.Fetch(ctx)
	if err != nil && ctx.Err() != nil {
		return nil, err // the episode or the Hive ended, which says nothing of the camera
	}
	why := ""
	if err != nil {
		why = problem(err)
	} else if why = check(picture); why != "" {
		err = errPicture
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trials[t.camera] != t {
		return nil, errNotNow // the Camera was changed meanwhile: it says nothing of the new one
	}
	if err != nil {
		s.failed(t, why)
		return nil, err
	}
	if !t.works {
		s.log.Info("the object detector uses the camera's snapshots", "camera", t.camera)
	}
	t.works, t.problem, t.fails, t.trials = true, "", 0, 0
	return picture, nil
}

// failed notes a failure; one that counts for a Camera without a snapshot
// sets when it is asked again.
func (s *Sources) failed(t *trial, why string) {
	t.fails++
	if t.works && t.fails < failLimit && why != unauthorized && why != downgrade {
		return
	}
	if t.problem != why {
		s.log.Warn("the object detector has no snapshot of the camera, and its keyframes do not serve", "camera", t.camera, "reason", why)
	}
	t.works, t.problem = false, why
	t.trials++
	t.next = time.Now().Add(retryIn(why, t.trials))
}

func retryIn(why string, trials int) time.Duration {
	if lasting[why] || trials > 6 {
		return lastRetry
	}
	return min(firstRetry<<(trials-1), lastRetry)
}

// problem names a failure of Fetch.
func problem(err error) string {
	for _, k := range []struct {
		err error
		why string
	}{
		{onvif.ErrUnauthorized, unauthorized}, {onvif.ErrSnapshotBasic, downgrade}, {onvif.ErrNoSnapshot, unsupported},
		{onvif.ErrSnapshotAddress, refused}, {onvif.ErrRedirect, redirect}, {onvif.ErrSnapshotSize, tooLarge},
	} {
		if errors.Is(err, k.err) {
			return k.why
		}
	}
	return noAnswer
}

// The pictures that the sidecar takes (docs/protocol/detect.md).
const longSide, shortSide, leastSide = 3840, 2160, 64

// check reads the header of a picture and says what is wrong with it; "" when
// the sidecar takes it.
func check(picture []byte) string {
	c, err := jpeg.DecodeConfig(bytes.NewReader(picture))
	switch long, short := max(c.Width, c.Height), min(c.Width, c.Height); {
	case err != nil || short < leastSide || !ours(c.ColorModel):
		return notAPicture
	case long > longSide || short > shortSide:
		return tooLarge
	}
	return ""
}

// ours: grey or YCbCr, not RGB or CMYK.
func ours(m color.Model) bool { return m == color.YCbCrModel || m == color.GrayModel }
