// Package camsim simulates IP cameras for tests and local development: RTSP
// streams (H.264 / H.265, main and sub, optionally with G.711 audio)
// published through MediaMTX by ffmpeg,
// plus an ONVIF mock (device and media services) and a WS-Discovery responder.
// Every integration test of the hive runs against camsim; real cameras are for
// acceptance only.
package camsim

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Codec is a video codec a simulated camera encodes with.
type Codec string

// Supported codecs.
const (
	H264 Codec = "h264"
	H265 Codec = "h265"
)

// Stream names a camera's stream.
type Stream string

// A camera has two streams, as real cameras do.
const (
	Main Stream = "main"
	Sub  Stream = "sub"
)

// Resolution in pixels.
type Resolution struct {
	Width, Height int
}

// Camera describes one simulated camera.
type Camera struct {
	Name  string // URL-path safe, unique
	Codec Codec
	Main  Resolution
	Sub   Resolution
	FPS   int
	Audio bool // a microphone: both streams carry a G.711 µ-law tone
	// Motion, when set, replaces the moving test pattern with a still scene
	// that an object crosses in the last third of every Motion period, and
	// the ONVIF mock reports motion on the same schedule (ADR-0020).
	Motion time.Duration
	// Object, when set, is a picture file that crosses the Motion scene in
	// place of the light box, in its own size on both streams (ADR-0025).
	Object string
	// KeyframeEvery is the interval of its keyframes; default 2 s. A long one
	// is what cameras with a "smart codec" send.
	KeyframeEvery time.Duration
	// IntraRefresh sends keyframes for its first 30 s only, as a camera sends
	// one to a new viewer, and none afterwards: every picture renews a strip of
	// the scene instead (recovery points, no IDR).
	IntraRefresh bool
	// Snapshot offers the current main picture as a JPEG (GetSnapshotUri).
	Snapshot bool
	// StreamMovedTo, when set, is where the camera refers a client to that asks
	// for the path "<name>/moved": an RTSP redirect, after the login.
	StreamMovedTo string
}

// Moving reports whether the object crosses the scene `since` after the
// simulator started.
func (cam Camera) Moving(since time.Duration) bool {
	if cam.Motion <= 0 {
		return false
	}
	return since%cam.Motion >= cam.Motion*2/3
}

// Profile selects how faithfully the ONVIF mock behaves.
type Profile string

// Profiles. Quirky imitates cheap cameras: no Media XAddr in GetCapabilities
// (GetServices still works), stream URIs with a query string, slow replies.
const (
	Normal Profile = "normal"
	Quirky Profile = "quirky"
)

// Redirect makes the SOAP services answer with a redirect.
type Redirect struct {
	Path   string // of the services that do, with what is below it: "/onvif/" is all of them
	To     string // Location; "": no redirect
	Status int
}

// Config describes a simulator instance.
type Config struct {
	Profile      Profile
	Username     string // when set, ONVIF requires a WS-UsernameToken digest
	Password     string
	RTSPLogin    bool          // the streams want Username and Password too, with Digest
	RTSPBasic    bool          // with RTSPLogin: the streams offer Basic alone, as some cheap cameras do
	RTSPBoth     bool          // with RTSPLogin: the streams offer Digest and Basic, as many cameras do
	quirkDelay   time.Duration // response delay for Quirky; default 300ms
	Host         string        // advertised host for RTSP and ONVIF URLs
	RTSPPort     int
	APIPort      int // MediaMTX control API (bound to Host)
	ONVIFPort    int
	Cameras      []Camera
	SnapshotURI  string   // what GetSnapshotUri answers instead of the simulator's own URL, for tests of its use
	Redirect     Redirect // a camera that refers clients elsewhere, for tests of what they follow
	pictures     func(Camera) ([]byte, error)
	NoEvents     bool          // no ONVIF event service, as on cameras without one
	ClockOffset  time.Duration // GetSystemDateAndTime answers the time this far off (camera care, #163)
	WorkDir      string        // generated config and logs; temp dir when empty
	MediaMTXPath string        // binary; looked up in PATH when empty
	FFmpegPath   string        // binary; looked up in PATH when empty
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// Validate reports configuration errors a user can fix.
func (c *Config) Validate() error {
	if len(c.Cameras) == 0 {
		return errors.New("camsim: at least one camera is required")
	}
	if c.Profile != "" && c.Profile != Normal && c.Profile != Quirky {
		return fmt.Errorf("camsim: unknown profile %q", c.Profile)
	}
	if err := c.validateLogin(); err != nil {
		return err
	}
	seen := make(map[string]bool, len(c.Cameras))
	for _, cam := range c.Cameras {
		if err := cam.validate(); err != nil {
			return err
		}
		if seen[cam.Name] {
			return fmt.Errorf("camsim: duplicate camera name %q", cam.Name)
		}
		seen[cam.Name] = true
	}
	return nil
}

func (c Camera) validate() error {
	if !nameRE.MatchString(c.Name) {
		return fmt.Errorf("camsim: camera name %q must match %s", c.Name, nameRE)
	}
	if c.Codec != H264 && c.Codec != H265 {
		return fmt.Errorf("camsim: camera %q: unsupported codec %q", c.Name, c.Codec)
	}
	if strings.ContainsAny(c.Object, `'\,:;[]`) {
		return fmt.Errorf("camsim: camera %q: ffmpeg would misread the path %q", c.Name, c.Object)
	}
	return nil
}

func (c *Config) validateLogin() error {
	if c.RTSPLogin && c.Username == "" {
		return errors.New("camsim: a login for the streams needs a username")
	}
	if (c.RTSPBasic || c.RTSPBoth) && !c.RTSPLogin {
		return errors.New("camsim: Basic for the streams needs a login for them")
	}
	if c.RTSPBasic && c.RTSPBoth {
		return errors.New("camsim: the streams offer Basic alone or both, not the two")
	}
	return nil
}

// applyDefaults fills zero values with sensible defaults.
func (c *Config) applyDefaults() {
	if c.Profile == "" {
		c.Profile = Normal
	}
	if c.quirkDelay == 0 {
		c.quirkDelay = 300 * time.Millisecond
	}
	if c.Host == "" {
		c.Host = "127.0.0.1"
	}
	if c.RTSPPort == 0 {
		c.RTSPPort = 8554
	}
	if c.APIPort == 0 {
		c.APIPort = 9997
	}
	if c.ONVIFPort == 0 {
		c.ONVIFPort = 8080
	}
	for i := range c.Cameras {
		cam := &c.Cameras[i]
		if cam.Codec == "" {
			cam.Codec = H264
		}
		if cam.FPS == 0 {
			cam.FPS = 15
		}
		if cam.Main.Width == 0 {
			cam.Main = Resolution{1280, 720}
		}
		if cam.Sub.Width == 0 {
			cam.Sub = Resolution{640, 360}
		}
	}
}

// StreamPath is the RTSP path of a camera stream, e.g. "front/main".
func (cam Camera) StreamPath(s Stream) string {
	return cam.Name + "/" + string(s)
}

func (cam Camera) resolution(s Stream) Resolution {
	if s == Sub {
		return cam.Sub
	}
	return cam.Main
}

// RTSPURL is the URL a client uses to play a camera stream.
func (c *Config) RTSPURL(cam Camera, s Stream) string {
	return fmt.Sprintf("rtsp://%s:%d/%s", c.Host, c.RTSPPort, cam.StreamPath(s))
}

// DeviceServiceURL is the simulator's ONVIF device service address.
func (c *Config) DeviceServiceURL() string { return c.deviceServiceURL() }

func (c *Config) deviceServiceURL() string {
	return fmt.Sprintf("http://%s:%d/onvif/device_service", c.Host, c.ONVIFPort)
}

func (c *Config) mediaServiceURL() string {
	return fmt.Sprintf("http://%s:%d/onvif/media_service", c.Host, c.ONVIFPort)
}

func (c *Config) eventsServiceURL() string {
	return fmt.Sprintf("http://%s:%d/onvif/events_service", c.Host, c.ONVIFPort)
}

func (c *Config) subscriptionURL(id string) string {
	return fmt.Sprintf("http://%s:%d/onvif/subscription/%s", c.Host, c.ONVIFPort, id)
}

func (c *Config) ptzServiceURL() string {
	return fmt.Sprintf("http://%s:%d/onvif/ptz_service", c.Host, c.ONVIFPort)
}

// mediamtxYAML renders the MediaMTX configuration: one publish-only path per
// stream, everything else disabled.
func (c *Config) mediamtxYAML() string {
	var b strings.Builder
	fmt.Fprintf(&b, "logLevel: warn\napi: yes\napiAddress: %s:%d\n", c.Host, c.APIPort)
	fmt.Fprintf(&b, "rtsp: yes\nrtspAddress: :%d\nrtspTransports: [tcp]\n", c.RTSPPort)
	b.WriteString("rtmp: no\nhls: no\nwebrtc: no\nsrt: no\nmoq: no\nmetrics: no\npprof: no\nplayback: no\n")
	if c.RTSPLogin {
		// The publishers and the simulator come from this computer, without one.
		scheme := "digest"
		switch {
		case c.RTSPBasic:
			scheme = "basic"
		case c.RTSPBoth:
			scheme = "digest, basic"
		}
		fmt.Fprintf(&b, "rtspAuthMethods: [%s]\nauthMethod: internal\nauthInternalUsers:\n", scheme)
		b.WriteString("  - user: any\n    pass: \"\"\n    ips: [127.0.0.1, \"::1\"]\n    permissions:\n      - action: publish\n      - action: api\n")
		fmt.Fprintf(&b, "  - user: %q\n    pass: %q\n    permissions:\n      - action: read\n", c.Username, c.Password)
	}
	b.WriteString("paths:\n")
	for _, cam := range c.Cameras {
		for _, s := range []Stream{Main, Sub} {
			fmt.Fprintf(&b, "  %s:\n    overridePublisher: yes\n", cam.StreamPath(s))
		}
		if cam.StreamMovedTo != "" {
			fmt.Fprintf(&b, "  %s/moved:\n    source: redirect\n    sourceRedirect: %q\n", cam.Name, cam.StreamMovedTo)
		}
	}
	b.WriteString("  all_others:\n") // a path there is not is 404, as at a camera; without this, 400
	return b.String()
}

// ffmpegArgs builds the publisher command line for one stream: a synthetic
// test pattern encoded live at the camera's frame rate and, for a camera
// with a microphone, a G.711 µ-law tone, as most real cameras send.
func (c *Config) ffmpegArgs(cam Camera, s Stream) []string {
	res := cam.resolution(s)
	args := []string{
		"-hide_banner", "-loglevel", "error", "-nostdin",
		"-re", "-f", "lavfi", "-i", cam.scene(res),
	}
	audio := []string{"-an"}
	if cam.Audio {
		args = append(args, "-re", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=8000")
		audio = []string{"-map", "0:v", "-map", "1:a", "-c:a", "pcm_mulaw", "-ar", "8000", "-ac", "1"}
	}
	args = append(args, cam.videoEncoder()...)
	args = append(args, audio...)
	args = append(args, "-f", "rtsp", "-rtsp_transport", "tcp", c.RTSPURL(cam, s))
	if cam.Snapshot && s == Main {
		args = append(args, "-map", "0:v", "-an", "-r", "5", "-c:v", "mjpeg", "-q:v", "3", "-pix_fmt", "yuvj420p",
			"-f", "image2", "-update", "1", "-atomic_writing", "1", "-y", cam.pictureFile())
	}
	return args
}

// pictureFile is the camera's current picture in the simulator's directory.
func (cam Camera) pictureFile() string { return cam.Name + ".jpg" }

// videoEncoder is how every stream is encoded: the camera's codec, fast,
// no B-frames, a keyframe every KeyframeEvery or, with IntraRefresh, the
// whole picture renewed in that time without one.
func (cam Camera) videoEncoder() []string {
	enc := "x264"
	if cam.Codec == H265 {
		enc = "x265"
	}
	args := []string{"-c:v", "lib" + enc, "-preset", "ultrafast", "-tune", "zerolatency",
		"-g", itoa(int(float64(cam.FPS) * cam.keyframeEvery().Seconds())), "-pix_fmt", "yuv420p"}
	if cam.IntraRefresh {
		args = append(args, "-"+enc+"-params", "intra-refresh=1", "-force_key_frames", "expr:lt(t,30)*gte(t,n_forced*2)")
	}
	return args
}

// keyframeEvery is KeyframeEvery with its default, for a Camera that no
// Config completed (ClipArgs).
func (cam Camera) keyframeEvery() time.Duration {
	if cam.KeyframeEvery <= 0 {
		return 2 * time.Second
	}
	return cam.KeyframeEvery
}

// ClipArgs builds the ffmpeg command line that encodes d of the stream's
// test pattern once, as fast as it can, into a raw Annex-B file at out
// with an access unit delimiter before every frame: the live publisher's
// scene and encoder, with temporal noise so the encoder spends the
// bitrate, held at kbps. A source that replays the clip costs
// a fraction of a live encoder, so a benchmark measures the recorder, not
// ffmpeg (tools/sizing, #142).
func (cam Camera) ClipArgs(s Stream, kbps int, d time.Duration, out string) []string {
	rate := strconv.Itoa(kbps) + "k"
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin",
		"-f", "lavfi", "-i", cam.scene(cam.resolution(s)) + ",noise=alls=12:allf=t",
		"-t", strconv.Itoa(int(d.Seconds()))}
	args = append(args, cam.videoEncoder()...)
	raw := "h264"
	if cam.Codec == H265 {
		raw = "hevc"
	}
	return append(args, "-b:v", rate, "-maxrate", rate, "-bufsize", rate, "-an",
		"-bsf:v", raw+"_metadata=aud=insert", "-f", raw, "-y", out)
}

// scene is the lavfi source of a stream. testsrc2 is a moving pattern with a
// frame counter; no fonts needed, so it behaves the same on Linux and Windows
// builds of ffmpeg. A motion camera instead shows a still, textured scene
// with a little sensor noise, crossed by a light box or a picture on its Moving
// schedule.
func (cam Camera) scene(res Resolution) string {
	if cam.Motion <= 0 {
		return fmt.Sprintf("testsrc2=size=%dx%d:rate=%d", res.Width, res.Height, cam.FPS)
	}
	period := int(cam.Motion.Seconds())
	box := fmt.Sprintf("color=c=0xe0e0e0:size=%dx%d:rate=%d", res.Width/10, res.Height/4, cam.FPS)
	if cam.Object != "" {
		box = "movie=" + cam.Object
	}
	third := cam.Motion.Seconds() / 3 // one crossing per moving third
	return fmt.Sprintf("color=c=0x606060:size=%dx%d:rate=%d,format=yuv420p,noise=alls=20:allf=0,noise=alls=2:allf=t[bg];"+
		"%s[box];"+
		"[bg][box]overlay=x='if(gte(mod(t\\,%d)\\,%d)\\,(mod(t\\,%d)-%d)*(W+w)/%.1f-w\\,-w)':y='min(H/3\\,H-h)'",
		res.Width, res.Height, cam.FPS, box,
		period, period*2/3, period, period*2/3, third)
}

func itoa(i int) string { return strconv.Itoa(i) }
