package pull

import (
	"context"
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"
)

// session is one connection with a camera. The Stream is published to the
// engine with the first video packet, so that a camera that takes the login
// and sends nothing never looks connected (ADR-0015, decision 5).
type session struct {
	cfg    Config
	pub    *gortsplib.Client
	medias []*description.Media // the camera's, as published
	errc   chan error           // the first one ends the session

	mu      sync.Mutex
	playing time.Time // the first video packet; zero before
	closed  bool      // the engine refused the Stream, or it is too late for video
}

func newSession(cfg Config) *session {
	s := &session{cfg: cfg, errc: make(chan error, 2)} // the reader's and the engine's
	s.pub = &gortsplib.Client{Protocol: ptr(gortsplib.ProtocolTCP), ReadTimeout: cfg.ReadTimeout}
	quiet(s.pub, cfg.Logger)
	return s
}

// run describes the camera, sets up the allowed media and forwards packets
// until either side fails or ctx ends.
func (s *session) run(ctx context.Context) error {
	src, err := base.ParseURL(s.cfg.Source)
	if err != nil {
		return errBadURL // the error's own text has the URL, and the login in it
	}
	reader := &gortsplib.Client{Scheme: src.Scheme, Host: src.Host, ReadTimeout: s.cfg.ReadTimeout}
	quiet(reader, s.cfg.Logger)
	newCameraHost(src).guard(reader)
	l := newLogin(reader, s.cfg)
	l.guard()
	return l.cause(s.forward(ctx, reader, src))
}

// forward runs the session with a client that has its guards.
func (s *session) forward(ctx context.Context, reader *gortsplib.Client, src *base.URL) error {
	if err := reader.Start(); err != nil {
		return err
	}
	defer s.unpublish() // after the reader: no packet comes any more
	defer reader.Close()
	stop := context.AfterFunc(ctx, reader.Close)
	defer stop()

	var err error
	if s.medias, err = setup(reader, src, s.cfg.Audio); err != nil {
		return err
	}
	analysed, frames := videoFrames(s.medias, s.cfg.OnFrame, s.cfg.Keyframes)
	reader.OnPacketRTPAny(func(m *description.Media, _ format.Format, pkt *rtp.Packet) {
		if !s.published(m) {
			return
		}
		_ = s.pub.WritePacketRTP(m, pkt) // a dead publisher ends the session through errc
		if m == analysed {
			frames.packet(pkt)
		}
	})
	if _, err := reader.Play(nil); err != nil {
		return err
	}
	go func() { s.errc <- reader.Wait() }()
	return s.wait()
}

// wait returns why the session ends. One without video ends too: reports
// (RTCP) or sound would keep it for ever, and a new session is what brings
// many a stuck camera back.
func (s *session) wait() error {
	late := time.NewTimer(s.cfg.SilentAfter)
	defer late.Stop()
	select {
	case err := <-s.errc:
		return err
	case <-late.C:
	}
	if s.tooLate() {
		return errSilent
	}
	return <-s.errc
}

// tooLate reports a session without video, and takes none from then on.
func (s *session) tooLate() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.playing.IsZero() || s.closed {
		return false
	}
	s.closed = true
	return true
}

// published reports whether the engine takes the Stream, and publishes it
// with the first video packet. Announcing rewrites the media (Control), which
// the reader needs no more: it changes from UDP to TCP only before a packet.
func (s *session) published(m *description.Media) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.playing.IsZero() {
		return true
	}
	if s.closed || m.Type != description.MediaTypeVideo {
		return false
	}
	if err := s.pub.StartRecording(s.cfg.Target, &description.Session{Medias: s.medias}); err != nil {
		s.closed = true
		s.errc <- engineError{err}
		return false
	}
	go func() { s.errc <- engineError{s.pub.Wait()} }()
	s.playing = time.Now()
	s.cfg.OnFailure(nil)
	s.cfg.Logger.Info("camera stream connected", "audio", s.cfg.Audio)
	return true
}

func (s *session) unpublish() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.playing.IsZero() { // else it was never started, or closed itself
		s.pub.Close()
	}
}

// end tells why the session ended and returns how long it had video.
func (s *session) end(err error) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	hadVideo := !s.playing.IsZero()
	s.cfg.OnFailure(&Failure{Reason: reasonOf(err, hadVideo), At: time.Now().UTC(), Unanswered: !hadVideo && unanswered(err)})
	if !hadVideo {
		return 0
	}
	return time.Since(s.playing)
}
