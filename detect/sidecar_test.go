//go:build linux

// Package detect_test checks a built camhive-detect from outside, over the
// protocol of docs/protocol/detect.md. Run it with `task detect:test`;
// without CAMHIVE_DETECT_DIR (a directory tools/build-detect.sh wrote) there
// is nothing to check and the tests skip.
package detect_test

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/camhive/hive/detect/harness"
)

const model = "nanodet_plus_m_320.ncnn"

// build is the directory with the sidecar and its model.
func build(t testing.TB) string {
	t.Helper()
	dir := os.Getenv("CAMHIVE_DETECT_DIR")
	if dir == "" {
		t.Skip("CAMHIVE_DETECT_DIR is not set: no built sidecar (task detect:test)")
	}
	return dir
}

func start(t testing.TB) *harness.Sidecar {
	t.Helper()
	dir := build(t)
	s, err := harness.Start(filepath.Join(dir, "camhive-detect"), filepath.Join(dir, model))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Kill)
	return s
}

func do(t testing.TB, s *harness.Sidecar, r harness.Request) harness.Answer {
	t.Helper()
	a, err := s.Do(r)
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}
	return a
}

func fixture(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name)) //nolint:gosec // our own fixtures
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func detect(id uint32, codec byte, payload []byte) harness.Request {
	return harness.Request{ID: id, Type: harness.TypeDetect, Codec: codec, Limit: harness.SubStream, Payload: payload}
}

var persons = []struct {
	file  string
	codec byte
}{{"person.h264", harness.H264}, {"person.h265", harness.H265}, {"person.jpg", harness.JPEG}}

func TestReadyMessage(t *testing.T) {
	r := start(t).Ready
	if r.ID != 0 || r.Protocol != 1 || r.Model != model || r.Version == "" || r.MinScore != 0.2 {
		t.Errorf("ready message: %+v", r)
	}
	if len(r.Classes) != 80 || r.Classes[0] != "person" || r.Classes[79] != "toothbrush" {
		t.Errorf("classes: %q", r.Classes)
	}
	if strings.Join(r.Codecs, " ") != "h264 h265 jpeg" {
		t.Errorf("codecs: %q", r.Codecs)
	}
}

func TestFindsThePerson(t *testing.T) {
	s := start(t)
	for i, p := range persons {
		a := do(t, s, detect(uint32(i+1), p.codec, fixture(t, p.file)))
		if a.Status != "ok" || a.Width != 640 || a.Height != 360 {
			t.Fatalf("%s: %+v", p.file, a)
		}
		if got := a.Best("person"); got < 0.8 || got > 1 {
			t.Errorf("%s: person at %v, want about 0.856", p.file, got)
		}
		want := [4]float64{0.384, 0.118, 0.549, 0.946} // the figure of testdata/draw.py
		for j, v := range a.Detections[0].Box {
			if math.Abs(v-want[j]) > 0.02 {
				t.Errorf("%s: box %v, want about %v", p.file, a.Detections[0].Box, want)
				break
			}
		}
	}
}

func TestCrop(t *testing.T) {
	s := start(t)
	r := detect(1, harness.JPEG, fixture(t, "person.jpg"))
	a := do(t, s, r)
	if a.Crop == nil || a.Crop.Detection != 0 || len(a.CropRGB) != a.Crop.Width*a.Crop.Height*3 {
		t.Fatalf("crop %+v with %d bytes", a.Crop, len(a.CropRGB))
	}
	if a.Crop.Height != 320 || a.Crop.Width < 100 || a.Crop.Width > 130 {
		t.Errorf("crop of %dx%d, want the box grown by a fifth, 320 high", a.Crop.Width, a.Crop.Height)
	}
	// The figure's shirt is in the middle of the upper half: red, so the
	// bytes are RGB, and rows are not shifted.
	at := (a.Crop.Height*4/10*a.Crop.Width + a.Crop.Width/2) * 3
	if p := a.CropRGB[at : at+3]; p[0] < 120 || p[1] > 90 || p[2] > 90 {
		t.Errorf("the shirt is %v, want red", p)
	}

	r.ID, r.CropClass = 2, 1 // person
	if b := do(t, s, r); b.Crop == nil || !bytes.Equal(b.CropRGB, a.CropRGB) {
		t.Error("asked for the best person, got another crop than for the best box")
	}
	r.ID, r.CropClass = 3, 3 // car
	if b := do(t, s, r); b.Status != "ok" || b.Crop != nil || len(b.CropRGB) != 0 || len(b.Detections) == 0 {
		t.Errorf("asked for a car where there is none: %+v", b)
	}
}

func TestSelfTest(t *testing.T) {
	if a := do(t, start(t), harness.Request{ID: 7, Type: harness.TypeSelfTest}); a.Status != "ok" {
		t.Errorf("self-test: %+v", a)
	}
}

// A request must not see anything of the one before: the same answer after
// another camera's keyframe, and no parameter sets left over from it.
func TestNothingCarriesOver(t *testing.T) {
	s := start(t)
	h264 := fixture(t, "person.h264")
	first := do(t, s, detect(1, harness.H264, h264))
	do(t, s, detect(2, harness.H264, fixture(t, "slices.h264")))
	if again := do(t, s, detect(1, harness.H264, h264)); fmt.Sprint(again.Detections) != fmt.Sprint(first.Detections) {
		t.Errorf("another answer to the same keyframe: %v, then %v", first.Detections, again.Detections)
	}
	bare := join(only(nals(h264), 5))
	if a := do(t, s, detect(3, harness.H264, bare)); a.Code != "not_keyframe" {
		t.Errorf("a slice without parameter sets: %+v", a)
	}
}

func TestSizeLimits(t *testing.T) {
	s := start(t)
	for _, c := range []struct {
		name    string
		codec   byte
		limit   byte
		payload []byte
		want    string // status, or code
	}{
		{"3840x2160 H.264 as a sub stream", harness.H264, harness.SubStream, fixture(t, "3840x2160.h264"), "too_large"},
		{"3840x2160 H.264 in full", harness.H264, harness.Full, fixture(t, "3840x2160.h264"), "ok"},
		{"3840x2160 H.265 as a sub stream", harness.H265, harness.SubStream, fixture(t, "3840x2160.h265"), "too_large"},
		{"3840x2160 H.265 in full", harness.H265, harness.Full, fixture(t, "3840x2160.h265"), "ok"},
		{"an SPS of 1048560x1048560", harness.H264, harness.Full, keyframeWith(t, hugeSPS(t)), "too_large"},
		{"a JPEG header of 65500x65500", harness.JPEG, harness.Full, resizedJPEG(t, 65500, 65500), "too_large"},
		{"a JPEG header of 3840x2161", harness.JPEG, harness.Full, resizedJPEG(t, 3840, 2161), "too_large"},
		{"a JPEG header of 1x1", harness.JPEG, harness.Full, resizedJPEG(t, 1, 1), "unsupported"},
		{"a JPEG of 640x63", harness.JPEG, harness.Full, greyJPEG(t, 640, 63), "unsupported"},
		{"a JPEG of 63x640", harness.JPEG, harness.Full, greyJPEG(t, 63, 640), "unsupported"},
		{"a JPEG of 64x64", harness.JPEG, harness.Full, greyJPEG(t, 64, 64), "ok"},
	} {
		r := detect(1, c.codec, c.payload)
		r.Limit = c.limit
		if a := do(t, s, r); a.Status != c.want && a.Code != c.want {
			t.Errorf("%s: %+v, want %s", c.name, a, c.want)
		}
	}
	// 65500x65500 in RGB would be 12 GB.
	if peak := status(t, s, "VmHWM"); peak > 300<<10 {
		t.Errorf("peak memory %d KiB", peak)
	}
}

// Parameter sets that a reader and libavcodec could take differently. When
// the sidecar's own check is passed, libavcodec allocates its tables for the
// size it reads itself, before it looks at the picture: 70 MiB and more for
// 16000x16000. Each stream gets a new sidecar, so that its peak shows it.
func TestSizeCannotBeHidden(t *testing.T) {
	shipped(t)
	unhex := func(s string) []byte {
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, c := range []struct {
		name string
		sps  []byte
		want string
	}{
		// The old High 4:4:4 profile has the chroma fields of the High ones:
		// 18560x11504, and 16x48 for a reader that does not know it.
		{"profile 144", unhex("67900033ac196e004880059f90"), "too_large"},
		// These two say 640x368 when read by the standard. libavcodec takes
		// two bits less than the standard for a code of 32 zeros (a value
		// that is not allowed), and reads 16000x16000 after it.
		{"a code of 32 zeros", unhex("67420033d000000300025bb42c0408580009d0900012d8680a02fffffffffffffff4007d000fa320"), "decode_failed"},
		// max_num_ref_frames is out of range here. libavcodec then parses the
		// NAL unit again with its emulation prevention bytes left in, and
		// reads 16000x16000.
		{"the second try with the raw bytes", unhex("67420033d000000301659d0e8148a0004f8c0016aa0004f930007f7c1e0280bffffe800fa001f464"), "decode_failed"},
	} {
		s := start(t)
		idle := status(t, s, "VmHWM")
		a := do(t, s, harness.Request{ID: 1, Type: harness.TypeDetect, Codec: harness.H264, Limit: harness.Full, Payload: keyframeWith(t, c.sps)})
		grown := status(t, s, "VmHWM") - idle
		t.Logf("%s: %s %q, %d KiB more at the peak", c.name, a.Code, a.Message, grown)
		if a.Code != c.want {
			t.Errorf("%s: %+v, want %s", c.name, a, c.want)
		}
		if grown > 8<<10 {
			t.Errorf("%s: the peak grew by %d KiB", c.name, grown)
		}
	}
}

func TestDamagedPictures(t *testing.T) {
	s := start(t)
	for _, c := range []struct {
		name    string
		codec   byte
		payload []byte
		want    string
	}{
		{"H.264 cut in half", harness.H264, half(fixture(t, "person.h264")), "decode_failed"},
		{"H.265 cut in half", harness.H265, half(fixture(t, "person.h265")), "decode_failed"},
		{"JPEG cut in half", harness.JPEG, half(fixture(t, "person.jpg")), "decode_failed"},
		{"H.264 without its second slice", harness.H264, withoutSlice(t, "slices.h264", 5, 1), "decode_failed"},
		{"H.264 without its last slice", harness.H264, withoutSlice(t, "slices.h264", 5, 3), "decode_failed"},
		{"H.265 without its second slice", harness.H265, withoutSlice(t, "slices.h265", 20, 1), "decode_failed"},
		{"H.265 without its last slice", harness.H265, withoutSlice(t, "slices.h265", 20, 3), "decode_failed"},
		{"two keyframes", harness.H264, bytes.Repeat(fixture(t, "person.h264"), 2), "decode_failed"},
		{"a JPEG header alone", harness.JPEG, fixture(t, "person.jpg")[:400], "decode_failed"},
		{"a JPEG as H.264", harness.H264, fixture(t, "person.jpg"), "not_keyframe"},
		{"H.264 as a JPEG", harness.JPEG, fixture(t, "person.h264"), "decode_failed"},
		{"H.265 as H.264", harness.H264, fixture(t, "person.h265"), "not_keyframe"},
		{"zeros", harness.H265, make([]byte, 1000), "not_keyframe"},
		{"a million empty NAL units", harness.H264, bytes.Repeat([]byte{0, 0, 1, 0x65, 0x88}, 1<<20), "decode_failed"},
		{"10 bits per sample", harness.H265, fixture(t, "main10.h265"), "unsupported"},
		{"interlaced", harness.H264, fixture(t, "interlaced.h264"), "unsupported"},
		{"a cut SPS", harness.H264, []byte{0, 0, 1, 0x67, 100, 0, 30, 0, 0, 1, 0x68, 1, 1, 0, 0, 1, 0x65, 1, 1}, "decode_failed"},
	} {
		if a := do(t, s, detect(1, c.codec, c.payload)); a.Status != "no_decision" || a.Code != c.want {
			t.Errorf("%s: %s %s %q %v, want %s", c.name, a.Status, a.Code, a.Message, a.Detections, c.want)
		}
	}
	for i, whole := range []string{"slices.h264", "slices.h265"} {
		if a := do(t, s, detect(1, byte(i+1), fixture(t, whole))); a.Best("person") < 0.8 {
			t.Errorf("%s with all its slices: %+v", whole, a)
		}
	}
}

func TestBadRequests(t *testing.T) {
	s := start(t)
	good := detect(5, harness.JPEG, fixture(t, "person.jpg"))
	for name, change := range map[string]func(*harness.Request){
		"id 0":                   func(r *harness.Request) { r.ID = 0 },
		"type 3":                 func(r *harness.Request) { r.Type = 3 },
		"codec 0":                func(r *harness.Request) { r.Codec = 0 },
		"codec 4":                func(r *harness.Request) { r.Codec = 4 },
		"limit 0":                func(r *harness.Request) { r.Limit = 0 },
		"limit 3":                func(r *harness.Request) { r.Limit = 3 },
		"crop class 81":          func(r *harness.Request) { r.CropClass = 81 },
		"reserved bytes":         func(r *harness.Request) { r.Reserved = 1 },
		"no payload":             func(r *harness.Request) { r.Payload = nil },
		"self-test with payload": func(r *harness.Request) { *r = harness.Request{ID: 5, Type: 2, Payload: []byte{1}} },
	} {
		r := good
		change(&r)
		if a := do(t, s, r); a.Status != "error" || a.Code != "bad_request" {
			t.Errorf("%s: %+v", name, a)
		}
	}
	if a := do(t, s, good); a.Status != "ok" {
		t.Errorf("the good request after them: %+v", a)
	}
}

func TestBrokenStream(t *testing.T) {
	for name, length := range map[string]uint32{"4 GiB": math.MaxUint32, "one byte too many": 8<<20 + 13, "shorter than a header": 11} {
		s := start(t)
		if err := s.Write(binary.BigEndian.AppendUint32(nil, length)); err != nil {
			t.Fatal(err)
		}
		a, err := s.Read()
		if err != nil || a.ID != 0 || a.Status != "error" || a.Code != "bad_length" {
			t.Errorf("%s: %+v, %v", name, a, err)
		}
		if code, err := s.Close(); code != 2 || err != nil {
			t.Errorf("%s: exit code %d, %v", name, code, err)
		}
	}
	for _, c := range []struct {
		name string
		sent []byte
		want int
	}{
		{"nothing", nil, 0},
		{"half a length", []byte{0, 0}, 2},
		{"half a request", half(detect(1, harness.JPEG, fixture(t, "person.jpg")).Bytes()), 2},
	} {
		s := start(t)
		if err := s.Write(c.sent); err != nil {
			t.Fatal(err)
		}
		if code, err := s.Close(); code != c.want || err != nil {
			t.Errorf("end after %s: exit code %d, %v, want %d", c.name, code, err, c.want)
		}
	}
}

func TestNoModel(t *testing.T) {
	cmd := exec.Command(filepath.Join(build(t), "camhive-detect"), filepath.Join(t.TempDir(), "none")) //nolint:gosec,noctx // our own build
	out, err := cmd.Output()
	if cmd.ProcessState.ExitCode() != 1 || len(out) != 0 {
		t.Errorf("without a model: %v, stdout %q", err, out)
	}
}

// Damages the fixtures at random (the same way in every run): whatever comes,
// the answer is one of the three and the process lives.
func TestRandomDamage(t *testing.T) {
	s := start(t)
	rng := rand.New(rand.NewPCG(198, 25)) //nolint:gosec // repeatable, not secret
	seen := map[string]int{}
	for i := range 1500 {
		p := persons[i%len(persons)]
		b := bytes.Clone(fixture(t, p.file))
		for range 1 + rng.IntN(8) {
			b[rng.IntN(len(b))] = byte(rng.IntN(256))
		}
		if rng.IntN(4) == 0 {
			b = b[:1+rng.IntN(len(b))]
		}
		r := detect(uint32(i+1), p.codec, b)
		r.Limit = harness.Full
		a, err := s.Do(r)
		if err != nil {
			name := filepath.Join(t.TempDir(), "crash")
			_ = os.WriteFile(name, b, 0o600)
			t.Fatalf("round %d, %s: %v (input in %s)", i, p.file, err, name)
		}
		seen[a.Status]++
	}
	t.Logf("answers: %v, peak memory %d KiB", seen, status(t, s, "VmHWM"))
	if seen["ok"]+seen["no_decision"] != 1500 || seen["no_decision"] < 300 {
		t.Errorf("answers: %v", seen)
	}
}

// FuzzDetect: go test -fuzz over the protocol, best with the
// AddressSanitizer build (task detect:fuzz). It mutates blindly: the coverage
// Go steers by is this process's, not the sidecar's.
func FuzzDetect(f *testing.F) {
	s := start(f)
	for _, p := range persons {
		f.Add(p.codec, fixture(f, p.file))
	}
	f.Add(byte(harness.H264), fixture(f, "slices.h264"))
	f.Add(byte(harness.H265), fixture(f, "slices.h265"))
	f.Fuzz(func(t *testing.T, codec byte, payload []byte) {
		r := detect(1, codec, payload)
		r.Limit = harness.Full
		if _, err := s.Do(r); err != nil {
			code, _ := s.Close()
			t.Fatalf("%v, exit code %d: %s", err, code, s.Stderr.String())
		}
	})
}

// shipped skips a test of what the AddressSanitizer build does not have: the
// confinement, and memory use worth measuring.
func shipped(t *testing.T) {
	t.Helper()
	if strings.HasSuffix(build(t), "asan") {
		t.Skip("not for the AddressSanitizer build")
	}
}

// The sidecar as it serves: the kernel says it is confined, and it still
// finds the person (TestFindsThePerson runs under the same filter).
func TestServesConfined(t *testing.T) {
	shipped(t)
	s := start(t)
	c := s.Ready.Confinement
	if !c.NoNewPrivs || !c.Seccomp {
		t.Errorf("confinement: %+v", c)
	}
	if got := status(t, s, "NoNewPrivs"); got != 1 {
		t.Errorf("NoNewPrivs %d", got)
	}
	if got := status(t, s, "Seccomp"); got != 2 {
		t.Errorf("Seccomp %d, want 2 (a filter)", got)
	}
	if got := status(t, s, "Threads"); got != 1 {
		t.Errorf("%d threads", got)
	}
	if a := do(t, s, detect(1, harness.H264, fixture(t, "person.h264"))); a.Best("person") < 0.8 {
		t.Errorf("confined: %+v", a)
	}
	t.Logf("Landlock ABI %d", c.Landlock)
}

// The steps that a whole detection hides: colours, scaling, input, boxes.
func TestSteps(t *testing.T) {
	out, err := exec.Command(filepath.Join(build(t), "test", "unit_test"), "testdata").CombinedOutput() //nolint:gosec,noctx // our own build
	if err != nil {
		t.Errorf("%v", err)
	}
	t.Logf("\n%s", out)
}

// confine_test applies the sidecar's own confinement to itself and tries what
// must fail.
func TestConfinementDenies(t *testing.T) {
	shipped(t)
	binary := filepath.Join(build(t), "test", "confine_test")
	for _, args := range [][]string{nil, {"files"}} {
		out, err := exec.Command(binary, args...).CombinedOutput() //nolint:gosec,noctx // our own build
		if err != nil {
			t.Errorf("%v: %v\n%s", args, err, out)
		}
		t.Logf("%v\n%s", args, out)
	}
}

// status reads one number of the sidecar's /proc/<pid>/status.
func status(t testing.TB, s *harness.Sidecar, field string) int {
	t.Helper()
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", s.PID()))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^` + field + `:\s*(\d+)`).FindSubmatch(b)
	if m == nil {
		t.Fatalf("no %s in status", field)
	}
	n, err := strconv.Atoi(string(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// The calls that end the process, each in one of its own.
func TestConfinementKills(t *testing.T) {
	shipped(t)
	binary := filepath.Join(build(t), "test", "confine_test")
	names, err := exec.Command(binary, "deadly").Output() //nolint:gosec,noctx // our own build
	if err != nil || len(strings.Fields(string(names))) < 20 {
		t.Fatalf("%v, calls %q", err, names)
	}
	for _, name := range strings.Fields(string(names)) {
		cmd := exec.Command(binary, name) //nolint:gosec,noctx // our own build
		out, _ := cmd.CombinedOutput()
		end, _ := cmd.ProcessState.Sys().(syscall.WaitStatus)
		if name == "int80" && end.Signal() == syscall.SIGSEGV {
			t.Log("int80: this kernel has no 32-bit system calls")
			continue
		}
		if !end.Signaled() || end.Signal() != syscall.SIGSYS {
			t.Errorf("%s: %v, want SIGSYS\n%s", name, cmd.ProcessState, out)
		}
	}
}

// What the sidecar takes, idle and at work, for docs/dev/sizing.md: run it
// with -v. The 300 MiB are ADR-0025's budget.
func TestFootprint(t *testing.T) {
	shipped(t)
	s := start(t)
	report := func(when string) {
		t.Logf("%-34s RSS %6.1f MiB, peak %6.1f MiB, virtual %6.1f MiB, peak %6.1f MiB", when,
			mib(status(t, s, "VmRSS")), mib(status(t, s, "VmHWM")), mib(status(t, s, "VmSize")), mib(status(t, s, "VmPeak")))
	}
	report("idle, after the start")

	const rounds = 40
	for _, p := range persons {
		r := detect(1, p.codec, fixture(t, p.file))
		before, began := cpuTicks(t, s), time.Now()
		for range rounds {
			do(t, s, r)
		}
		t.Logf("%s: %.1f ms of CPU, %.1f ms per request", p.file,
			float64(cpuTicks(t, s)-before)*10/rounds, float64(time.Since(began).Microseconds())/1000/rounds)
	}
	report("after 640x360 keyframes and JPEGs")

	for _, r := range []harness.Request{
		detect(1, harness.H264, fixture(t, "3840x2160.h264")),
		detect(2, harness.H265, fixture(t, "3840x2160.h265")),
		detect(3, harness.JPEG, greyJPEG(t, 3840, 2160)),
	} {
		r.Limit = harness.Full
		if a := do(t, s, r); a.Status != "ok" || a.Width != 3840 {
			t.Errorf("3840x2160, codec %d: %+v", r.Codec, a)
		}
	}
	report("after 3840x2160 of each codec")
	if peak := mib(status(t, s, "VmHWM")); peak > 300 {
		t.Errorf("peak memory %.1f MiB, the budget is 300", peak)
	}
}

func mib(kib int) float64 { return float64(kib) / 1024 }

// cpuTicks is the sidecar's CPU time in clock ticks of 10 ms.
func cpuTicks(t testing.TB, s *harness.Sidecar) int {
	t.Helper()
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", s.PID()))
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+2:])) // from field 3, the state
	user, err1 := strconv.Atoi(fields[11])
	system, err2 := strconv.Atoi(fields[12])
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	return user + system
}

func half(b []byte) []byte { return b[:len(b)/2] }

// nals splits an Annex-B stream; join puts it together again.
func nals(stream []byte) [][]byte {
	var out [][]byte
	for _, p := range bytes.Split(stream, []byte{0, 0, 1}) {
		if p = bytes.TrimRight(p, "\x00"); len(p) > 0 {
			out = append(out, p)
		}
	}
	return out
}

func join(parts [][]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(append(out, 0, 0, 0, 1), p...)
	}
	return out
}

// only keeps the H.264 NAL units of one type.
func only(parts [][]byte, kind byte) [][]byte {
	var out [][]byte
	for _, p := range parts {
		if p[0]&0x1F == kind {
			out = append(out, p)
		}
	}
	return out
}

// withoutSlice is a fixture of four slices without the n-th; kind is the
// slices' NAL unit type.
func withoutSlice(t testing.TB, file string, kind byte, n int) []byte {
	t.Helper()
	var kept [][]byte
	slices := 0
	for _, p := range nals(fixture(t, file)) {
		got := p[0] & 0x1F
		if strings.HasSuffix(file, "h265") {
			got = p[0] >> 1 & 0x3F
		}
		if got == kind {
			slices++
			if slices == n+1 {
				continue
			}
		}
		kept = append(kept, p)
	}
	if slices != 4 {
		t.Fatalf("%s has %d slices of type %d, want 4", file, slices, kind)
	}
	return join(kept)
}

// hugeSPS announces 65535 macroblocks in each direction.
func hugeSPS(t testing.TB) []byte {
	t.Helper()
	var bits strings.Builder
	ue := func(v uint64) {
		b := strconv.FormatUint(v+1, 2)
		bits.WriteString(strings.Repeat("0", len(b)-1) + b)
	}
	ue(0)                 // seq_parameter_set_id
	ue(0)                 // log2_max_frame_num_minus4
	ue(2)                 // pic_order_cnt_type
	ue(1)                 // max_num_ref_frames
	bits.WriteString("0") // gaps_in_frame_num_value_allowed_flag
	ue(65534)             // pic_width_in_mbs_minus1; 65535 would need emulation prevention
	ue(65534)             // pic_height_in_map_units_minus1
	bits.WriteString("11001")
	for bits.Len()%8 != 0 {
		bits.WriteString("0")
	}
	sps := []byte{0x67, 66, 0, 51} // baseline, level 5.1
	for s := bits.String(); s != ""; s = s[8:] {
		v, err := strconv.ParseUint(s[:8], 2, 8)
		if err != nil {
			t.Fatal(err)
		}
		sps = append(sps, byte(v))
	}
	return sps
}

// keyframeWith is person.h264 with another SPS.
func keyframeWith(t testing.TB, sps []byte) []byte {
	t.Helper()
	parts := nals(fixture(t, "person.h264"))
	return join(append([][]byte{sps}, append(only(parts, 8), only(parts, 5)...)...))
}

func greyJPEG(t testing.TB, width, height int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewYCbCr(image.Rect(0, 0, width, height), image.YCbCrSubsampleRatio420), nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// resizedJPEG is person.jpg with another size in its frame header.
func resizedJPEG(t testing.TB, width, height uint16) []byte {
	t.Helper()
	b := bytes.Clone(fixture(t, "person.jpg"))
	at := bytes.Index(b, []byte{0xFF, 0xC0})
	if at < 0 {
		t.Fatal("no baseline frame header in person.jpg")
	}
	binary.BigEndian.PutUint16(b[at+5:], height)
	binary.BigEndian.PutUint16(b[at+7:], width)
	return b
}
