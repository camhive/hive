package video_test

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"testing"
	"time"

	"github.com/camhive/hive/internal/camsim"
	"github.com/camhive/hive/internal/pull"
	"github.com/camhive/hive/internal/testports"
	"github.com/camhive/hive/internal/video"
)

// The status of a source that is not ready says why (ADR-0015, decision 5):
// a refused login, a path that is not there, an address nobody answers at, a
// camera that refers to another host, where the hive does not go (ADR-0017);
// once the camera sends video the reason is gone, and a stream taken away
// while it runs has one again.
func TestStatusSaysWhyASourceIsNotReady(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ports := testports.Get(t, 6)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	other, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.2:0") // another host than the camera's
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	sim, err := camsim.New(camsim.Config{
		Host: "127.0.0.1", RTSPPort: ports[0], APIPort: ports[1], ONVIFPort: ports[2],
		Cameras:  []camsim.Camera{{Name: "front", Codec: camsim.H264, FPS: 10, Main: camsim.Resolution{Width: 320, Height: 180}, StreamMovedTo: "rtsp://" + other.Addr().String() + "/x"}},
		Username: "admin", Password: "secret", RTSPLogin: true, WorkDir: t.TempDir(),
	})
	requireTools(t, err)
	t.Cleanup(sim.Stop)
	if err := sim.Start(ctx); err != nil {
		t.Fatal(err)
	}
	eng, err := video.NewMediaMTX(video.MediaMTXConfig{Host: "127.0.0.1", APIPort: ports[3], WebRTCPort: ports[4], ArchiveDir: t.TempDir(), WorkDir: t.TempDir()}, video.WithLogger(slog.New(slog.NewTextHandler(os.Stderr, nil))))
	requireTools(t, err)
	t.Cleanup(func() { _ = eng.Stop() })
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	add := func(cam video.CameraID, url string) {
		t.Helper()
		if err := eng.AddSource(ctx, video.Source{Camera: cam, Stream: video.Main, URL: url}); err != nil {
			t.Fatal(err)
		}
	}
	status := func(cam video.CameraID) video.Status {
		t.Helper()
		st, err := eng.Status(ctx, cam, video.Main)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	wantReason := func(cam video.CameraID, want pull.Reason) {
		t.Helper()
		waitFor(t, ctx, 20*time.Second, func() bool {
			st := status(cam)
			return !st.Ready && st.Failure != nil && st.Failure.Reason == want
		}, fmt.Sprintf("%s: %s", cam, want))
		if at := status(cam).Failure.At; time.Since(at) > time.Minute || time.Since(at) < 0 {
			t.Fatalf("%s: last attempt at %v", cam, at)
		}
	}

	add("login", fmt.Sprintf("rtsp://admin:wrong@127.0.0.1:%d/front/main", ports[0]))
	add("path", fmt.Sprintf("rtsp://admin:secret@127.0.0.1:%d/gone", ports[0]))
	add("away", fmt.Sprintf("rtsp://admin:secret@127.0.0.1:%d/front/main", ports[5]))
	add("moved", fmt.Sprintf("rtsp://admin:secret@127.0.0.1:%d/front/moved", ports[0]))
	wantReason("login", pull.LoginRefused)
	wantReason("path", pull.StreamMissing)
	wantReason("away", pull.Unreachable)
	wantReason("moved", pull.Redirect)
	_ = other.(*net.TCPListener).SetDeadline(time.Now().Add(100 * time.Millisecond))
	if c, err := other.Accept(); err == nil {
		_ = c.Close()
		t.Fatal("the hive connected to the host that the camera referred it to")
	}

	add("login", fmt.Sprintf("rtsp://admin:secret@127.0.0.1:%d/front/main", ports[0])) // the owner enters the login again
	waitFor(t, ctx, 20*time.Second, func() bool { st := status("login"); return st.Ready && st.Failure == nil && st.BytesReceived > 0 }, "video with the right login")

	if err := sim.DropStream("front", camsim.Main); err != nil {
		t.Fatal(err)
	}
	wantReason("login", pull.StreamMissing)
}
