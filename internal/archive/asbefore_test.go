package archive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/camhive/hive/internal/camsim"
	"github.com/camhive/hive/internal/testports"
	"github.com/camhive/hive/internal/video"
)

// measureWhole is how the index filled a row until #293: with the whole
// recording in memory, or what of a seal comes before its damage.
func measureWhole(f SegmentFile) (measured, error) {
	data := make([]byte, f.Size())
	n, readErr := f.ReadAt(data, 0)
	m, err := measure(memory{bytes.NewReader(data[:n])})
	if n < len(data) {
		return m, readErr
	}
	return m, err
}

// sameRow compares what the index makes of a recording with what it made of
// it before: length, activity, and whether it is damaged.
func sameRow(t *testing.T, what string, f SegmentFile) measured {
	t.Helper()
	was, wasErr := measureWhole(f)
	is, isErr := measure(inChunks(f, f.Size(), f))
	if !reflect.DeepEqual(is, was) || (isErr == nil) != (wasErr == nil) || errors.Is(isErr, ErrDamaged) != errors.Is(wasErr, ErrDamaged) {
		t.Errorf("%s: %v %+v, %v; before: %v %+v, %v", what, is.duration, is.activity, isErr, was.duration, was.activity, wasErr)
	}
	return is
}

// sealedBytes is data sealed to id.
func sealedBytes(t *testing.T, id *age.X25519Identity, data []byte) []byte {
	t.Helper()
	var seal bytes.Buffer
	if err := SealTo(&seal, bytes.NewReader(data), id.Recipient()); err != nil {
		t.Fatal(err)
	}
	return seal.Bytes()
}

// sameRowSealed is sameRow of data, sealed.
func sameRowSealed(t *testing.T, what string, id *age.X25519Identity, seal []byte) {
	t.Helper()
	r, size, err := age.DecryptReaderAt(bytes.NewReader(seal), int64(len(seal)), id)
	if err != nil {
		t.Fatal(err)
	}
	sameRow(t, what, inChunks(checked{r}, size, io.NopCloser(nil)))
}

// recorded are the engine's recordings in testdata.
func recorded(t *testing.T) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	files, err := filepath.Glob("testdata/recording/*/*/*.mp4")
	if err != nil || len(files) == 0 {
		t.Fatalf("no recordings, %v", err)
	}
	for _, f := range files {
		if out[f], err = os.ReadFile(f); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// Reading a recording a fragment at a time gives the row that reading it
// whole gave: of the engine's recordings, of those that are odd or damaged,
// cut off anywhere, and sealed with a chunk that does not decrypt.
func TestTheRowIsTheOneOfTheWholeFile(t *testing.T) {
	id := newKey(t)
	all := recorded(t)
	for name, m := range map[string]map[string][]byte{"odd": oddities(t), "broken": broken(t)} {
		for what, data := range m {
			all[name+", "+what] = data
		}
	}
	all["of many chunks"] = buildSegment(t, segmentSpec{seconds: 10, gop: 1, sound: true, payload: 50_000})
	growing := buildSegment(t, segmentSpec{seconds: 1, gop: 1})
	for k := range 10 {
		growing = with(t, growing, run(uint64(k+1)*90000, 1, 90000, make([]byte, 1000+k)))
	}
	all["with fragments that grow by a byte"] = growing
	for name, data := range all {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			whole := sameRow(t, "plain", memFile{bytes.NewReader(data)})
			if whole.duration == 0 || whole.activity == nil {
				t.Errorf("%+v: the test compares nothing", whole)
			}
			for k := range 40 {
				cut := len(data) * k / 40
				sameRow(t, fmt.Sprintf("cut at byte %d", cut), memFile{bytes.NewReader(data[:cut])})
			}
			seal := sealedBytes(t, id, data)
			sameRowSealed(t, "sealed", id, seal)
			const head, stored = 200, chunkBytes + 16
			for at := head + 100; at < len(seal)-stored; at += stored { // the last chunk is read when it is opened
				seal[at] ^= 1
				sameRowSealed(t, fmt.Sprintf("sealed, byte %d changed", at), id, seal)
				seal[at] ^= 1
			}
		})
	}
}

// recordCameras has the engine record two cameras with sound, H.264 and H.265,
// in recordings of 12 seconds under root. The test is skipped without the
// tools for that.
func recordCameras(ctx context.Context, t *testing.T) (root string, names []string) {
	t.Helper()
	ports := testports.Get(t, 6)
	tools := func(err error) {
		t.Helper()
		if missing := errors.Is(err, camsim.ErrMissingTool) || errors.Is(err, video.ErrMissingTool); missing && os.Getenv("CAMSIM_REQUIRE_TOOLS") == "" {
			t.Skipf("skipping: %v", err)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	size := camsim.Resolution{Width: 320, Height: 180}
	cameras := []camsim.Camera{{Name: "h264", Codec: camsim.H264, FPS: 10, Audio: true, Main: size}, {Name: "h265", Codec: camsim.H265, FPS: 10, Audio: true, Main: size}}
	sim, err := camsim.New(camsim.Config{Host: "127.0.0.1", RTSPPort: ports[0], APIPort: ports[1], ONVIFPort: ports[2], Cameras: cameras, WorkDir: t.TempDir()})
	tools(err)
	t.Cleanup(sim.Stop)
	tools(sim.Start(ctx))
	root = t.TempDir()
	eng, err := video.NewMediaMTX(video.MediaMTXConfig{Host: "127.0.0.1", APIPort: ports[3], WebRTCPort: ports[5],
		ArchiveDir: root, SegmentDuration: 12 * time.Second, WorkDir: t.TempDir()})
	tools(err)
	t.Cleanup(func() { _ = eng.Stop() })
	tools(eng.Start(ctx))
	for _, c := range cameras {
		tools(eng.AddSource(ctx, video.Source{Camera: video.CameraID(c.Name), Stream: video.Main, Audio: true, URL: fmt.Sprintf("rtsp://127.0.0.1:%d/%s/main", ports[0], c.Name)}))
		names = append(names, c.Name)
	}
	return root, names
}

// The same of what the engine records now, H.264 and H.265 with sound.
func TestTheRowOfACameraIsTheOneOfTheWholeFile(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	root, cameras := recordCameras(ctx, t)
	id := newKey(t)
	for _, c := range cameras {
		var files []string
		for ctx.Err() == nil && len(files) < 2 { // the second is being written
			time.Sleep(250 * time.Millisecond)
			files, _ = filepath.Glob(filepath.Join(root, c, "main", "*.mp4"))
		}
		for k, path := range files {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			m := sameRow(t, path, memFile{bytes.NewReader(data)})
			if k == 0 && (m.duration < 10*time.Second || len(m.activity.VideoKbps) < 2 || len(m.activity.SoundDB) < 2 || m.activity.SoundDB[0] == SilenceDB) {
				t.Errorf("%s: %+v, %+v: not a recording with sound", path, m, m.activity)
			}
			sameRowSealed(t, path+", sealed", id, sealedBytes(t, id, data))
		}
	}
}

// failsAt is a segment on a disk that does not read the byte at at.
type failsAt struct {
	SegmentFile
	at int64
}

func (f failsAt) ReadAt(p []byte, off int64) (int, error) {
	if off <= f.at && f.at < off+int64(len(p)) {
		n, _ := f.SegmentFile.ReadAt(p[:f.at-off], off) // up to there it reads
		return n, &os.PathError{Op: "read", Path: "a.mp4", Err: errors.New("input/output error")}
	}
	return f.SegmentFile.ReadAt(p, off)
}

// A disk that fails anywhere in a recording leaves its row unread, also where
// the size of a box goes on: that is no end of the footage.
func TestADiskThatFailsAnywhereIsNoEnd(t *testing.T) {
	data := buildSegment(t, segmentSpec{seconds: 3, gop: 1, sound: true, payload: 60_000})
	moofs, _ := layout(t, data)
	data = insert(data, moofs[1], append(large("free", 24), make([]byte, 8)...))
	f := memFile{bytes.NewReader(data)}
	for at := int64(0); at < f.Size(); at += 997 {
		broken := failsAt{f, at}
		if m, err := measure(inChunks(broken, f.Size(), f)); err == nil || errors.Is(err, ErrDamaged) {
			t.Errorf("byte %d of %d: %v, %v", at, len(data), m.duration, err)
		}
	}
	if m, err := measure(failsAt{f, int64(moofs[1] + 8)}); err == nil { // the second half of the large box's header
		t.Errorf("the row ends after %v without an error", m.duration)
	}
	for what, at := range map[string]int{"first box": 0, "moov": inside(data, 0, "moov"), "second fragment": moofs[1] + 24, "second fragment's samples": moofs[1] + 24 + 100} {
		_, err := measure(failsAt{f, int64(at)})
		samples, serr := FMP4SampleDurations(failsAt{f, int64(at)})
		if !errors.As(err, new(*os.PathError)) || !errors.As(serr, new(*os.PathError)) {
			t.Errorf("in its %s: %v; %d samples, %v", what, err, len(samples), serr)
		}
	}
}

// What begins with something else is no recording, as playback says.
func TestARecordingBeginsWithItsType(t *testing.T) {
	data := buildSegment(t, segmentSpec{seconds: 1, gop: 1})
	copy(data[4:], "free")
	if m, err := measure(memFile{bytes.NewReader(data)}); err == nil {
		t.Errorf("a row of %v", m.duration)
	}
}
