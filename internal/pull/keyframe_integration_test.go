package pull

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"

	"github.com/camhive/hive/internal/camsim"
	"github.com/camhive/hive/internal/testports"
)

func skipOrFail(t *testing.T, err error) {
	t.Helper()
	if os.Getenv("CAMSIM_REQUIRE_TOOLS") != "" {
		t.Fatalf("CI requires tools: %v", err)
	}
	t.Skipf("skipping: %v", err)
}

// ADR-0025 with real encoders: the sub streams of an H.264 and an H.265
// camera leave keyframes in the ring that decode on their own.
func TestKeyframesOfCamsimDecodeOnTheirOwn(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ports := testports.Get(t, 4)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	sim, err := camsim.New(camsim.Config{
		Host: "127.0.0.1", RTSPPort: ports[0], APIPort: ports[1], ONVIFPort: ports[2],
		Cameras: []camsim.Camera{{Name: "front", Codec: camsim.H264, FPS: 10}, {Name: "yard", Codec: camsim.H265, FPS: 10}},
		WorkDir: t.TempDir(),
	})
	if errors.Is(err, camsim.ErrMissingTool) {
		skipOrFail(t, err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sim.Stop)
	if err := sim.Start(ctx); err != nil {
		t.Fatal(err)
	}
	startTarget(t, ports[3])
	for name, codec := range map[string]Codec{"front": H264, "yard": H265} {
		t.Run(string(codec), func(t *testing.T) {
			ring, reported, stop := pullInto(ctx, t, ports[0], ports[3], name)
			waitFor(t, 30*time.Second, func() bool { return ring.Cadence().Interval > 0 && len(ring.kept(time.Time{})) >= 2 }, "two keyframes")
			for _, k := range ring.kept(time.Time{}) {
				if k.Codec != codec {
					t.Fatalf("codec %s, want %s", k.Codec, codec)
				}
				checkHeaders(t, k)
			}
			// camsim sends one every 2 s, later when a busy machine encodes slower
			// than real time; the exact states are tested on a fake clock.
			if c := ring.Cadence(); c.Interval < time.Second || c.State != CadenceRegular && c.State != CadenceSparse {
				t.Errorf("cadence %+v", c)
			}
			kept := ring.kept(time.Time{})
			stop()
			if *reported < 2 || ring.count != *reported { // none is lost on the loopback
				t.Errorf("%d keyframes kept of %d the camera sent", ring.count, *reported)
			}
			checkPictures(ctx, t, kept)
		})
	}
}

// pullInto pulls a simulated camera's sub stream until stop or the end of
// the test. After stop, reported is how many keyframes the frame callback
// was told of.
func pullInto(ctx context.Context, t *testing.T, from, to int, name string) (ring *Ring, reported *uint64, stop func()) {
	t.Helper()
	ring, reported = NewRing(), new(uint64)
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, Config{Source: fmt.Sprintf("rtsp://127.0.0.1:%d/%s/sub", from, name),
			Target: fmt.Sprintf("rtsp://hive:secret@127.0.0.1:%d/%s/sub", to, name), Keyframes: ring,
			OnFrame: func(_ time.Time, _ int, key bool) {
				if key {
					*reported++
				}
			}})
	}()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return ring, reported, stop
}

// checkHeaders reads a keyframe's NAL units: the parameter sets first, a
// SPS of camsim's 640×360 sub stream, then only IDR or CRA slices.
func checkHeaders(t *testing.T, k Keyframe) {
	t.Helper()
	var au h264.AnnexB // the start codes are the same for both codecs
	if err := au.Unmarshal(k.Data); err != nil {
		t.Fatal(err)
	}
	read, sets, width, height := h264Role, 2, 0, 0
	if k.Codec == H265 {
		read, sets = h265Role, 3
		var sps h265.SPS
		if err := sps.Unmarshal(au[1]); err != nil {
			t.Fatal(err)
		}
		width, height = sps.Width(), sps.Height()
	} else {
		var sps h264.SPS
		if err := sps.Unmarshal(au[0]); err != nil {
			t.Fatal(err)
		}
		width, height = sps.Width(), sps.Height()
	}
	if width != 640 || height != 360 || len(au) <= sets {
		t.Fatalf("%d×%d, %d NAL units", width, height, len(au))
	}
	for i, nalu := range au {
		want := roleSlice
		if i < sets {
			want = role(i)
		}
		if got := read(nalu); got != want {
			t.Fatalf("NAL unit %d has role %d, want %d", i, got, want)
		}
	}
}

// checkPictures decodes each keyframe alone, any error fatal, as the
// detector will.
func checkPictures(ctx context.Context, t *testing.T, ks []Keyframe) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		skipOrFail(t, err)
	}
	format := map[Codec]string{H264: "h264", H265: "hevc"}
	for i, k := range ks {
		cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-xerror", "-err_detect", "explode",
			"-f", format[k.Codec], "-i", "pipe:0", "-f", "rawvideo", "-pix_fmt", "yuv420p", "pipe:1")
		var out, errs bytes.Buffer
		cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(k.Data), &out, &errs
		if err := cmd.Run(); err != nil || errs.Len() > 0 {
			t.Fatalf("keyframe %d: %v\n%s", i, err, errs.String())
		}
		if want := 640 * 360 * 3 / 2; out.Len() != want {
			t.Fatalf("keyframe %d: %d bytes of picture, want one picture of %d", i, out.Len(), want)
		}
	}
}
