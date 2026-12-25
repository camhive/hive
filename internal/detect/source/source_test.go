package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/camhive/hive/internal/detect"
	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/onvif"
	"github.com/camhive/hive/internal/pull"
)

// ring is a Stream's keyframes as the engine tells of them.
type ring struct {
	codec   pull.Codec
	cadence pull.Cadence
}

func (r ring) Codec() pull.Codec                             { return r.codec }
func (r ring) Cadence() pull.Cadence                         { return r.cadence }
func (ring) Serve(context.Context, time.Time, pull.Consumer) {}

var (
	regular = ring{pull.H264, pull.Cadence{State: pull.CadenceRegular, Interval: 2 * time.Second}}
	seldom  = ring{pull.H264, pull.Cadence{State: pull.CadenceSparse, Interval: 20 * time.Second}}
	unknown = ring{pull.H264, pull.Cadence{State: pull.CadenceUnknown}}
)

func picture(w, h int) []byte {
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420), nil); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// yard is a Hive with one Camera, on the test's clock.
type yard struct {
	*Sources
	t   *testing.T
	log bytes.Buffer

	mu     sync.Mutex
	cam    camera.Camera
	gone   bool
	ring   ring
	stream camera.Stream
	idle   bool // no detector runs
	lacks  pull.Codec
	answer func(ctx context.Context) ([]byte, error)
	asked  []string // the profile and the minute since began
	opened []camera.Camera
	began  time.Time
}

func (y *yard) set(f func()) { y.mu.Lock(); defer y.mu.Unlock(); f() }

func (y *yard) List(context.Context) ([]camera.Camera, error) {
	y.mu.Lock()
	defer y.mu.Unlock()
	if y.gone {
		return nil, nil
	}
	return []camera.Camera{y.cam}, nil
}

func (y *yard) Get(_ context.Context, id camera.ID) (camera.Camera, error) {
	cams, _ := y.List(context.Background())
	for _, c := range cams {
		if c.ID == id {
			return c, nil
		}
	}
	return camera.Camera{}, errors.New("gone")
}

type fetches struct {
	y       *yard
	profile string
}

func (f fetches) Close() {}
func (f fetches) Fetch(ctx context.Context) ([]byte, error) {
	f.y.mu.Lock()
	f.y.asked = append(f.y.asked, fmt.Sprintf("%s@%v", f.profile, time.Since(f.y.began).Round(time.Minute).Minutes()))
	answer := f.y.answer
	f.y.mu.Unlock()
	return answer(ctx)
}

func answers(picture []byte, err error) func(context.Context) ([]byte, error) {
	return func(context.Context) ([]byte, error) { return picture, err }
}

func newYard(t *testing.T, change func(*yard)) *yard {
	cam, err := camera.New(camera.Spec{
		Name: "Gate", Source: camera.Source{Kind: camera.SourceONVIF, Address: "http://10.0.0.9/onvif/device_service"},
		Streams: map[camera.Stream]camera.StreamSpec{
			camera.Main: {URL: "rtsp://10.0.0.9/main", ProfileToken: "big"},
			camera.Sub:  {URL: "rtsp://10.0.0.9/sub", ProfileToken: "small"},
		},
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cam.Enabled = true
	y := &yard{t: t, cam: cam, ring: seldom, stream: camera.Sub, answer: answers(picture(640, 360), nil), began: time.Now()}
	if change != nil {
		change(y)
	}
	y.Sources = New(Options{
		Cameras: y,
		Keyframes: func(string) (Ring, camera.Stream, bool) {
			y.mu.Lock()
			defer y.mu.Unlock()
			return y.ring, y.stream, y.stream != ""
		},
		Runs:    func() bool { y.mu.Lock(); defer y.mu.Unlock(); return !y.idle },
		Decodes: func(c pull.Codec) bool { y.mu.Lock(); defer y.mu.Unlock(); return c != y.lacks },
		Logger:  slog.New(slog.NewTextHandler(&y.log, nil)),
	})
	y.open = func(c camera.Camera, profile string) fetcher {
		y.set(func() { y.opened = append(y.opened, c) })
		return fetches{y, profile}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { y.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	synctest.Wait()
	return y
}

func pass(d time.Duration) { time.Sleep(d); synctest.Wait() }

func (y *yard) id() string { return string(y.cam.ID) }

// wantView: the Camera's page says this, as source/keyframes/snapshot.
func (y *yard) wantView(want string) {
	y.t.Helper()
	got := "nothing"
	if v := y.View(y.id()); v != nil {
		got = strings.TrimRight(fmt.Sprintf("%s/%s/%s", v.Source, v.Keyframes, v.Snapshot), "/")
	}
	if got != want {
		y.t.Fatalf("the page says %q, want %q", got, want)
	}
	switch s, ok := y.Of(y.id()); {
	case ok != (want != "nothing" && !strings.HasPrefix(want, "none") || want == "nothing" && y.usable()):
		y.t.Fatalf("a source for an episode: %v, with the page %q", ok, want)
	case ok && (s.Snapshot != nil) != strings.HasPrefix(want, "snapshots"), ok && (s.Snapshot != nil) == (s.Keyframes != nil):
		y.t.Fatalf("source %+v with the page %q", s, want)
	}
}

// usable: nothing is known against the keyframes.
func (y *yard) usable() bool {
	y.mu.Lock()
	defer y.mu.Unlock()
	return y.stream != "" && y.ring.cadence.State == pull.CadenceUnknown
}

func (y *yard) wantAsked(want ...string) {
	y.t.Helper()
	y.mu.Lock()
	defer y.mu.Unlock()
	if fmt.Sprint(y.asked) != fmt.Sprint(want) {
		y.t.Fatalf("the camera was asked %v, want %v", y.asked, want)
	}
}

// ADR-0025, decision 2: keyframes unless they are known not to serve, then
// the snapshot, which was tried beforehand.
func TestWhichSourceACameraUses(t *testing.T) {
	state := func(s pull.CadenceState) ring { return ring{pull.H265, pull.Cadence{State: s}} }
	for name, c := range map[string]struct {
		change func(*yard)
		want   string
		asked  []string
	}{
		"regular keyframes":     {func(y *yard) { y.ring = regular }, "keyframes", nil},
		"not known yet":         {func(y *yard) { y.ring = unknown }, "nothing", nil},
		"not connected yet":     {func(y *yard) { y.ring = ring{"", unknown.cadence}; y.lacks = "" }, "nothing", nil},
		"keyframes far apart":   {nil, "snapshots/keyframes_sparse", []string{"small@0"}},
		"no keyframes":          {func(y *yard) { y.ring = state(pull.CadenceNone) }, "snapshots/keyframes_none", []string{"small@0"}},
		"unusable keyframes":    {func(y *yard) { y.ring = state(pull.CadenceUndecodable) }, "snapshots/keyframes_undecodable", []string{"small@0"}},
		"a codec it lacks":      {func(y *yard) { y.ring = regular; y.lacks = pull.H264 }, "snapshots/codec", []string{"small@0"}},
		"the main stream":       {func(y *yard) { y.stream = camera.Main }, "snapshots/keyframes_sparse", []string{"big@0"}},
		"a sub stream by hand":  {func(y *yard) { y.cam.Streams[camera.Sub] = camera.StreamSpec{URL: "rtsp://10.0.0.9/x"} }, "snapshots/keyframes_sparse", []string{"big@0"}},
		"no profile at all":     {func(y *yard) { clear(y.cam.Streams) }, "none/keyframes_sparse/unsupported", nil},
		"added by RTSP address": {func(y *yard) { y.cam.Source.Kind = camera.SourceRTSP }, "none/keyframes_sparse/not_onvif", nil},
		"no JPEG decoder":       {func(y *yard) { y.lacks = detect.JPEG }, "none/keyframes_sparse/no_jpeg", nil},
		"nor would ONVIF help":  {func(y *yard) { y.lacks = detect.JPEG; y.cam.Source.Kind = camera.SourceRTSP }, "none/keyframes_sparse/no_jpeg", nil},
		"nothing is analysed":   {func(y *yard) { y.stream = "" }, "nothing", nil},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				y := newYard(t, c.change)
				pass(5 * time.Minute)
				y.wantView(c.want)
				y.wantAsked(c.asked...)
			})
		})
	}
}

// Nobody asks the camera of a Hive whose detector does not run, or one that
// is switched off.
func TestACameraIsNotAskedInVain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		y := newYard(t, func(y *yard) { y.idle = true })
		pass(5 * time.Minute)
		y.wantAsked()
		y.wantView("nothing")
		y.set(func() { y.idle = false; y.cam.Enabled = false })
		pass(5 * time.Minute)
		y.wantAsked()
		y.set(func() { y.cam.Enabled = true })
		pass(time.Minute)
		y.wantAsked("small@10")
		y.set(func() { y.idle = true }) // a pause: the page still knows
		pass(time.Minute)
		y.wantView("snapshots/keyframes_sparse")
		if v := y.View(y.id()); v.KeyframeInterval != 20 {
			t.Errorf("interval %v", v.KeyframeInterval)
		}
		y.set(func() { y.gone = true; y.idle = false })
		pass(time.Minute)
		y.wantView("nothing")
	})
}

// The analysed Stream may change without a change of the Camera; its snapshot
// is another one then.
func TestAnotherAnalysedStreamIsTriedAnew(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		y := newYard(t, nil)
		y.set(func() { y.stream = camera.Main })
		pass(time.Minute)
		y.wantAsked("small@0", "big@0")
	})
}

// Keyframes that stopped had an interval once; it is no reason any more.
func TestTheIntervalIsSaidOnlyOfSparseKeyframes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		y := newYard(t, func(y *yard) {
			y.ring = ring{pull.H264, pull.Cadence{State: pull.CadenceNone, Interval: 2 * time.Second}}
		})
		if v := y.View(y.id()); v == nil || v.Keyframes != none || v.KeyframeInterval != 0 {
			t.Errorf("%+v", v)
		}
	})
}

// A camera that worked in between begins again with the short waits, and one
// that never does is asked every hour for good.
func TestTheWaitsBeginAnewOnceItWorked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		y := newYard(t, failing(onvif.ErrSnapshotSlow))
		pass(10 * time.Minute)
		y.set(func() { y.answer = answers(picture(64, 64), nil) })
		pass(10 * time.Minute)
		s, ok := y.Of(y.id())
		if !ok {
			t.Fatal("it does not work again")
		}
		y.set(func() { y.answer = answers(nil, onvif.ErrSnapshotSlow) })
		for range failLimit {
			_, _ = s.Snapshot(t.Context())
		}
		pass(70 * time.Second)
		y.wantAsked("small@0", "small@1", "small@3", "small@7", "small@15", "small@20", "small@20", "small@20", "small@21")
	})
	if got := retryIn(noAnswer, 1000); got != time.Hour {
		t.Errorf("after 1000 trials: %v", got)
	}
}

func failing(err error) func(*yard) { return func(y *yard) { y.answer = answers(nil, err) } }

// The reasons of the page, and when the camera is asked again: what may pass
// by itself after 1, 2, 4 minutes and so on up to an hour, the rest after one.
func TestWhyThereIsNoSnapshot(t *testing.T) {
	soon := []string{"small@0", "small@1", "small@3", "small@7", "small@15", "small@31", "small@63", "small@123", "small@183"}
	late := []string{"small@0", "small@60", "small@120", "small@180"}
	shows := func(b []byte) func(*yard) { return func(y *yard) { y.answer = answers(b, nil) } }
	for name, c := range map[string]struct {
		change func(*yard)
		want   string
		asked  []string
	}{
		"slow":           {failing(onvif.ErrSnapshotSlow), "no_answer", soon},
		"unreachable":    {failing(errors.New("connection refused")), "no_answer", soon},
		"not a picture":  {shows([]byte("<html>")), "not_a_picture", soon},
		"an empty body":  {shows(nil), "not_a_picture", soon},
		"too low":        {shows(picture(640, 63)), "not_a_picture", soon},
		"wrong login":    {failing(fmt.Errorf("x: %w", onvif.ErrUnauthorized)), "unauthorized", late},
		"basic":          {failing(onvif.ErrSnapshotBasic), "login_downgrade", late},
		"no such call":   {failing(onvif.ErrNoSnapshot), "unsupported", late},
		"another port":   {failing(onvif.ErrSnapshotAddress), "address_refused", late},
		"a redirect":     {failing(fmt.Errorf("x: %w", onvif.ErrRedirect)), "redirect", late},
		"too many bytes": {failing(onvif.ErrSnapshotSize), "too_large", late},
		"too wide":       {shows(picture(3841, 100)), "too_large", late},
		"too high":       {shows(picture(2161, 2200)), "too_large", late},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				y := newYard(t, c.change)
				pass(200 * time.Minute)
				y.wantView("none/keyframes_sparse/" + c.want)
				y.wantAsked(c.asked...)
				if n := strings.Count(y.log.String(), "level="); n != 1 || !strings.Contains(y.log.String(), c.want) || strings.Contains(y.log.String(), "http") {
					t.Errorf("want one line in the log:\n%s", y.log.String())
				}
			})
		})
	}
}

// ADR-0017, decision 10: what the Hive remembers of the camera's login counts
// at the moment of asking, also for a trial from before; what it cannot read
// counts as Digest.
func TestSnapshotsFollowTheMemoryOfDigest(t *testing.T) {
	var logins []string
	var mu sync.Mutex
	cam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_, _ = io.WriteString(w, `<e:Envelope xmlns:e="http://www.w3.org/2003/05/soap-envelope"><e:Body><GetServicesResponse><Service><Namespace>http://www.onvif.org/ver10/media/wsdl</Namespace><XAddr>http://x/media</XAddr></Service></GetServicesResponse>`+
				`<GetSnapshotUriResponse><MediaUri><Uri>http://`+r.Host+`/snap</Uri></MediaUri></GetSnapshotUriResponse></e:Body></e:Envelope>`)
			return
		}
		if a := r.Header.Get("Authorization"); a != "" {
			mu.Lock()
			logins = append(logins, a)
			mu.Unlock()
			_, _ = w.Write(picture(640, 360))
			return
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="cam"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer cam.Close()
	y := &yard{}
	c, err := camera.New(camera.Spec{Name: "Gate", Source: camera.Source{Kind: camera.SourceONVIF, Address: cam.URL + "/onvif/device_service"},
		Credentials: camera.Credentials{Username: "admin", Password: "pw"}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	y.cam = c
	f := New(Options{Cameras: y}).open(c, "small")
	defer f.Close()
	for _, step := range []struct {
		name   string
		change func()
		want   error
		logins int
	}{
		{"never did Digest", func() {}, nil, 1},
		{"has done Digest", func() { y.cam.DigestLogin = true }, onvif.ErrSnapshotBasic, 1},
		{"the owner entered a login", func() { y.cam = y.cam.ForgetDigest() }, nil, 2},
		{"not to be read", func() { y.gone = true }, onvif.ErrSnapshotBasic, 2},
	} {
		y.set(step.change)
		if _, err := f.Fetch(t.Context()); !errors.Is(err, step.want) {
			t.Fatalf("%s: %v, want %v", step.name, err, step.want)
		}
		if len(logins) != step.logins {
			t.Fatalf("%s: logins %q, want %d", step.name, logins, step.logins)
		}
	}
}

func TestTheLargestPictureServesEitherWayUp(t *testing.T) {
	for _, size := range [][2]int{{3840, 2160}, {2160, 3840}, {64, 64}} {
		if p := check(picture(size[0], size[1])); p != "" {
			t.Errorf("%v: %s", size, p)
		}
	}
	var grey bytes.Buffer
	_ = jpeg.Encode(&grey, image.NewGray(image.Rect(0, 0, 64, 64)), nil)
	if p := check(grey.Bytes()); p != "" {
		t.Errorf("grey: %s", p)
	}
	// The names of the components in the frame header (SOF0) say that it is RGB.
	rgb := picture(64, 64)
	sof := bytes.Index(rgb, []byte{0xff, 0xc0})
	for i, name := range []byte("RGB") {
		rgb[sof+10+3*i] = name
	}
	if p := check(rgb); p != notAPicture {
		t.Errorf("RGB: %q", p)
	}
}

// During an episode: three failures in a row, or one wrong login, and the
// camera is left alone until its next trial, which the running episode sees.
func TestASnapshotThatStopsWorking(t *testing.T) {
	for name, c := range map[string]struct {
		err   error
		tries int
		again string
	}{
		"no answer":   {onvif.ErrSnapshotSlow, 3, "small@2"},
		"wrong login": {onvif.ErrUnauthorized, 1, "small@61"},
		"only Basic":  {onvif.ErrSnapshotBasic, 1, "small@61"},
		"too large":   {onvif.ErrSnapshotSize, 3, "small@61"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				y := newYard(t, nil)
				pass(time.Minute)
				s, _ := y.Of(y.id())
				look := func() bool { _, err := s.Snapshot(t.Context()); return err == nil }
				if !look() {
					t.Fatal("no picture")
				}
				y.set(func() { y.answer = answers(nil, c.err) })
				for range c.tries {
					y.wantView("snapshots/keyframes_sparse")
					look()
				}
				want := append([]string{"small@0"}, slices.Repeat([]string{"small@1"}, 1+c.tries)...)
				if _, ok := y.Of(y.id()); ok {
					t.Error("still a source for the next episode")
				}
				for range 5 {
					if look() {
						t.Error("a picture out of nowhere")
					}
				}
				y.wantAsked(want...)
				y.set(func() { y.answer = answers(picture(64, 64), nil) })
				pass(61 * time.Minute)
				y.wantAsked(append(want, c.again)...)
				if !look() {
					t.Error("the episode does not see that it works again")
				}
			})
		})
	}
}

// Two failures between good ones are nothing; nor is a question that the
// end of the episode cut off.
func TestASnapshotThatStumbles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		y := newYard(t, nil)
		s, _ := y.Of(y.id())
		ended, cancel := context.WithCancel(context.Background())
		cancel()
		for range 3 {
			y.set(func() { y.answer = answers(nil, onvif.ErrSnapshotSlow) })
			_, _ = s.Snapshot(t.Context())
			_, _ = s.Snapshot(t.Context())
			_, _ = s.Snapshot(ended)
			y.wantView("snapshots/keyframes_sparse")
			y.set(func() { y.answer = answers(picture(64, 64), nil) })
			if p, err := s.Snapshot(t.Context()); err != nil || len(p) == 0 {
				t.Fatal(err)
			}
		}
	})
}

// A change of the Camera is a new trial at once, with its new address and login.
func TestAChangedCameraIsAskedAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		y := newYard(t, failing(onvif.ErrUnauthorized))
		pass(5 * time.Minute)
		y.Notify() // nothing changed
		synctest.Wait()
		y.wantAsked("small@0")
		moved, err := y.cam.MoveTo("10.0.0.10", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		moved.Credentials = camera.Credentials{Username: "u", Password: "p"}
		y.set(func() { y.cam = moved; y.answer = answers(picture(64, 64), nil) })
		y.Notify()
		synctest.Wait()
		y.wantAsked("small@0", "small@5")
		y.wantView("snapshots/keyframes_sparse")
		if got := y.opened[1]; got.Host() != "10.0.0.10" || got.Credentials != moved.Credentials {
			t.Errorf("opened %v", got)
		}
	})
}

// An open episode does not go on asking the old address with the old login,
// also when nothing is known of the keyframes since the camera reconnected,
// and when the detector paused meanwhile.
func TestAnEpisodeEndsItsQuestionsWhenTheCameraChanges(t *testing.T) {
	for name, meanwhile := range map[string]func(*yard){
		"still sparse": func(*yard) {},
		"reconnected":  func(y *yard) { y.ring = unknown },
		"a pause":      func(y *yard) { y.idle = true },
		"switched off": func(y *yard) { y.cam.Enabled = false },
		"removed":      func(y *yard) { y.gone = true },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				y := newYard(t, nil)
				s, _ := y.Of(y.id())
				moved, err := y.cam.MoveTo("10.0.0.10", time.Now().Add(time.Second))
				if err != nil {
					t.Fatal(err)
				}
				y.set(func() { y.cam = moved; meanwhile(y) })
				y.Notify()
				synctest.Wait()
				y.set(func() { y.asked = nil })
				if _, err := s.Snapshot(t.Context()); err == nil {
					t.Error("a picture from the old address")
				}
				y.wantAsked()
			})
		})
	}
}

// Nor does an answer that was under way count, for the picture or the log.
func TestAnAnswerOfTheCameraBeforeItsChangeIsDropped(t *testing.T) {
	for name, late := range map[string]error{"a picture": nil, "a failure": onvif.ErrUnauthorized} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				y := newYard(t, nil)
				s, _ := y.Of(y.id())
				lines := strings.Count(y.log.String(), "level=")
				y.set(func() {
					y.answer = func(context.Context) ([]byte, error) { time.Sleep(3 * time.Second); return picture(64, 64), late }
				})
				go func() {
					time.Sleep(time.Second)
					y.set(func() { y.cam.UpdatedAt = time.Now(); y.ring = unknown })
					y.Notify()
				}()
				if p, err := s.Snapshot(t.Context()); !errors.Is(err, errNotNow) || p != nil {
					t.Errorf("%d bytes, %v", len(p), err)
				}
				if got := strings.Count(y.log.String(), "level="); got != lines {
					t.Errorf("logged:\n%s", y.log.String())
				}
			})
		})
	}
}

// One camera that does not answer holds up neither the others nor the end.
func TestASlowCameraHoldsUpNobody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		y := newYard(t, func(y *yard) {
			y.answer = func(ctx context.Context) ([]byte, error) { <-ctx.Done(); return nil, ctx.Err() }
		})
		pass(5 * time.Minute)
		y.wantAsked("small@0") // one question at a time
		y.wantView("nothing")  // not known yet
	})
}
