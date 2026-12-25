package detect

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/pion/rtp"

	"github.com/camhive/hive/internal/pull"
	"github.com/camhive/hive/internal/testports"
)

// stream is a camera whose every packet the test sends, pulled by the
// Hive's own client (internal/pull) into a Ring and on to an engine that
// notes when each packet arrives: the real packet path, without ffmpeg.
type stream struct {
	ring  *pull.Ring
	media *description.Media
	out   *gortsplib.ServerStream
	seq   uint16

	mu      sync.Mutex
	playing bool
	arrived map[uint16]time.Time // at the engine
}

func newStream(t *testing.T) *stream {
	t.Helper()
	ports := testports.Get(t, 2)
	raw, err := os.ReadFile("../../detect/testdata/person.h264")
	if err != nil {
		t.Fatal(err)
	}
	var au h264.AnnexB
	if err := au.Unmarshal(raw); err != nil {
		t.Fatal(err)
	}
	s := &stream{ring: pull.NewRing(), arrived: map[uint16]time.Time{}}
	s.media = &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{
		&format.H264{PayloadTyp: 96, PacketizationMode: 1, SPS: au[0], PPS: au[1]},
	}}
	camera := &gortsplib.Server{Handler: &cameraSide{s}, RTSPAddress: fmt.Sprintf("127.0.0.1:%d", ports[0])}
	engine := &gortsplib.Server{Handler: &engineSide{s}, RTSPAddress: fmt.Sprintf("127.0.0.1:%d", ports[1])}
	for _, srv := range []*gortsplib.Server{camera, engine} {
		if err := srv.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(srv.Close)
	}
	s.out = &gortsplib.ServerStream{Server: camera, Desc: &description.Session{Medias: []*description.Media{s.media}}}
	if err := s.out.Initialize(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.out.Close)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		pull.Run(ctx, pull.Config{Source: fmt.Sprintf("rtsp://127.0.0.1:%d/gate", ports[0]), Target: fmt.Sprintf("rtsp://127.0.0.1:%d/gate", ports[1]), Keyframes: s.ring})
	}()
	t.Cleanup(func() { cancel(); <-done })
	until(t, 10*time.Second, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.playing }, "the pull plays the camera")
	for i := 0; s.at(0).IsZero(); i++ { // the first packets of a session are not of interest
		if i > 1000 {
			t.Fatal("nothing arrives at the engine")
		}
		s.seq = 0
		s.send(t, "\x41")
		time.Sleep(10 * time.Millisecond)
	}
	return s
}

func until(t testing.TB, d time.Duration, cond func() bool, what string) {
	t.Helper()
	for end := time.Now().Add(d); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within %v: %s", d, what)
		}
	}
}

// send sends one NAL unit as a packet and a frame of its own.
func (s *stream) send(t *testing.T, nalu string) uint16 {
	t.Helper()
	seq := s.seq
	s.seq++
	pkt := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: seq, Timestamp: uint32(seq) * 6000, Marker: true}, Payload: []byte(nalu)}
	if err := s.out.WritePacketRTP(s.media, pkt); err != nil {
		t.Fatal(err)
	}
	return seq
}

// key sends a keyframe that shows picture, and waits until it is in the
// ring's reach.
func (s *stream) key(t *testing.T, picture string) time.Time {
	t.Helper()
	seq := s.send(t, "\x65"+picture)
	until(t, 5*time.Second, func() bool { return !s.at(seq).IsZero() }, "the keyframe arrives")
	time.Sleep(20 * time.Millisecond) // the reader looks at it after it was forwarded
	return s.at(seq)
}

func (s *stream) at(seq uint16) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.arrived[seq]
}

type cameraSide struct{ s *stream }

func (c *cameraSide) OnDescribe(*gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{StatusCode: base.StatusOK}, c.s.out, nil
}

func (c *cameraSide) OnSetup(*gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{StatusCode: base.StatusOK}, c.s.out, nil
}

func (c *cameraSide) OnPlay(*gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	c.s.playing = true
	return &base.Response{StatusCode: base.StatusOK}, nil
}

type engineSide struct{ s *stream }

func (*engineSide) OnAnnounce(*gortsplib.ServerHandlerOnAnnounceCtx) (*base.Response, error) {
	return &base.Response{StatusCode: base.StatusOK}, nil
}

func (*engineSide) OnSetup(*gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{StatusCode: base.StatusOK}, nil, nil
}

func (e *engineSide) OnRecord(ctx *gortsplib.ServerHandlerOnRecordCtx) (*base.Response, error) {
	ctx.Session.OnPacketRTPAny(func(_ *description.Media, _ format.Format, pkt *rtp.Packet) {
		now := time.Now()
		e.s.mu.Lock()
		defer e.s.mu.Unlock()
		e.s.arrived[pkt.SequenceNumber] = now
	})
	return &base.Response{StatusCode: base.StatusOK}, nil
}
