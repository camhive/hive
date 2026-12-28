package video

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/camhive/hive/internal/pull"
)

// MediaMTXConfig configures the MediaMTX-backed engine.
type MediaMTXConfig struct {
	Host            string // bind/advertise address for control and WebRTC; default 127.0.0.1
	APIPort         int    // MediaMTX control API; default 9997
	WebRTCPort      int    // WHEP endpoint; default 8889
	WebRTCUDPPort   int    // WebRTC media (ICE over UDP) on every interface; default WebRTCPort+1
	RTSPPort        int    // loopback RTSP port the Hive publishes camera streams to; a free one at every Start when 0
	ArchiveDir      string // where fMP4 segments are written (required)
	SegmentDuration time.Duration
	WorkDir         string // generated config and logs; temp dir when empty
	Binary          string // mediamtx executable; looked up in PATH when empty
	ICEServers      []ICEServer
	StartLimit      time.Duration // how long a started engine may take to open its API before it is ended; default startLimit
	StopGrace       time.Duration // how long a stopped engine may take to close its segments before it is killed; default stopGrace
}

// ICEServer is a STUN or TURN server handed to WebRTC peers so that live
// video reaches viewers behind NAT; TURN relays when direct paths fail.
type ICEServer struct {
	URL      string // stun:host:port, turn:host:port[?transport=udp|tcp], turns:...
	Username string
	Password string
}

// ErrMissingTool is returned when the mediamtx binary cannot be found.
var ErrMissingTool = errors.New("video: mediamtx binary not found")

func (c *MediaMTXConfig) applyDefaults() {
	if c.Host == "" {
		c.Host = "127.0.0.1"
	}
	if c.APIPort == 0 {
		c.APIPort = 9997
	}
	if c.WebRTCPort == 0 {
		c.WebRTCPort = 8889
	}
	if c.WebRTCUDPPort == 0 {
		c.WebRTCUDPPort = c.WebRTCPort + 1
	}
	if c.SegmentDuration == 0 {
		c.SegmentDuration = 10 * time.Minute
	}
	if c.StartLimit == 0 {
		c.StartLimit = startLimit
	}
	if c.StopGrace == 0 {
		c.StopGrace = stopGrace
	}
}

func (c MediaMTXConfig) validate() error {
	if c.ArchiveDir == "" {
		return errors.New("video: ArchiveDir is required")
	}
	return nil
}

// pathName maps a camera stream to a MediaMTX path.
func pathName(cam CameraID, s Stream) string {
	return string(cam) + "/" + string(s)
}

// publisher is how the Hive reaches the engine's loopback RTSP server to
// publish camera streams (ADR-0015). The password is random per engine
// start, so other local users cannot publish into a camera's path.
type publisher struct {
	port       int
	user, pass string
}

// newPublisher returns credentials for one engine start, on port or, when
// port is 0, on a free loopback port.
func newPublisher(port int) (publisher, error) {
	if port == 0 {
		var err error
		if port, err = freeLoopbackPort(); err != nil {
			return publisher{}, fmt.Errorf("video: rtsp port: %w", err)
		}
	}
	secret := make([]byte, 24)
	if _, err := rand.Read(secret); err != nil {
		return publisher{}, err
	}
	return publisher{port: port, user: "hive", pass: hex.EncodeToString(secret)}, nil
}

// url is where the Hive publishes one engine path.
func (p publisher) url(path string) string {
	u := url.URL{Scheme: "rtsp", User: url.UserPassword(p.user, p.pass), Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(p.port)), Path: "/" + path}
	return u.String()
}

func freeLoopbackPort() (int, error) {
	lc := net.ListenConfig{}
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// baseYAML is the static server configuration; paths are added at runtime
// through the API so sources can change without a restart.
func (c MediaMTXConfig) baseYAML(pub publisher) string {
	var b strings.Builder
	fmt.Fprintf(&b, "logLevel: warn\napi: yes\napiAddress: %s:%d\n", c.Host, c.APIPort)
	// WHEP signalling answers the Hive only (it checks access tokens and
	// forwards the offer); ICE media over UDP must reach browsers on the LAN.
	fmt.Fprintf(&b, "webrtc: yes\nwebrtcAddress: %s:%d\nwebrtcLocalUDPAddress: :%d\nwebrtcIPsFromInterfaces: yes\n", c.Host, c.WebRTCPort, c.WebRTCUDPPort)
	if len(c.ICEServers) > 0 {
		b.WriteString("webrtcICEServers2:\n")
		for _, s := range c.ICEServers {
			fmt.Fprintf(&b, "  - url: %q\n", s.URL) // quoted: they come from the cloud
			if s.Username != "" {
				fmt.Fprintf(&b, "    username: %q\n    password: %q\n", s.Username, s.Password)
			}
		}
	}
	fmt.Fprintf(&b, "rtsp: yes\nrtspAddress: 127.0.0.1:%d\nrtspTransports: [tcp]\nrtspEncryption: \"no\"\n", pub.port)
	// The Hive reads the archive itself (ADR-0019 §6): no playback server.
	b.WriteString("rtmp: no\nhls: no\nsrt: no\nmoq: no\nmetrics: no\npprof: no\nplayback: no\n")
	writeAuth(&b, pub)
	fmt.Fprintf(&b, "paths:\n  %s:\n    source: publisher\n    record: no\n", alive)
	return b.String()
}

// writeAuth renders MediaMTX's defaults minus publishing and playback for
// anyone: anyone who reaches the WHEP listener (bound to Host, loopback by
// default) may read, the API answers loopback only, and only the Hive may
// publish.
func writeAuth(b *strings.Builder, pub publisher) {
	const loopback = "    ips: [127.0.0.1, \"::1\"]\n"
	b.WriteString("authMethod: internal\nauthInternalUsers:\n")
	b.WriteString("  - user: any\n    pass: \"\"\n    ips: []\n    permissions:\n      - action: read\n")
	b.WriteString("  - user: any\n    pass: \"\"\n" + loopback + "    permissions:\n      - action: api\n")
	fmt.Fprintf(b, "  - user: %q\n    pass: %q\n"+loopback+"    permissions:\n      - action: publish\n", pub.user, pub.pass)
}

// RecordPart is how much the engine puts in one fragment of a recording. The
// archive refuses a fragment of more samples than archive.maxFragmentSamples
// as damaged: raise that bound with it.
const RecordPart = time.Second

// pathConfig is the per-source MediaMTX path configuration: the Hive
// publishes the camera stream (ADR-0015) and the engine records fMP4
// segments under ArchiveDir. Deletion is disabled; retention belongs to the
// Hive.
func (c MediaMTXConfig) pathConfig() []byte {
	// %z carries the UTC offset: MediaMTX formats the name in local time and
	// the archive index must recover the instant exactly (ADR-0009).
	recordPath := filepath.ToSlash(filepath.Join(c.ArchiveDir, "%path", "%Y-%m-%d_%H-%M-%S-%f_%z"))
	body, _ := json.Marshal(map[string]any{
		"source":                "publisher",
		"overridePublisher":     true,
		"record":                true,
		"recordPath":            recordPath,
		"recordFormat":          "fmp4",
		"recordPartDuration":    RecordPart.String(),
		"recordSegmentDuration": c.SegmentDuration.String(),
		"recordDeleteAfter":     "0s",
	})
	return body
}

// WHEPURL implements Engine.
func (c MediaMTXConfig) WHEPURL(cam CameraID, s Stream) string {
	return fmt.Sprintf("http://%s:%d/%s/whep", c.Host, c.WebRTCPort, pathName(cam, s))
}

func parseStatus(raw []byte) (Status, error) {
	var p struct {
		Ready         bool     `json:"ready"`
		Tracks        []string `json:"tracks"`
		Readers       []any    `json:"readers"`
		BytesReceived int64    `json:"bytesReceived"`
		Tracks2       []struct {
			Codec string `json:"codec"`
			Props struct {
				Width  int `json:"width"`
				Height int `json:"height"`
			} `json:"codecProps"`
		} `json:"tracks2"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return Status{}, fmt.Errorf("video: parse path status: %w", err)
	}
	st := Status{Ready: p.Ready, Tracks: p.Tracks, Readers: len(p.Readers), BytesReceived: p.BytesReceived}
	for _, t := range p.Tracks2 {
		if videoCodecs[t.Codec] {
			st.Video = Track{Codec: t.Codec, Width: t.Props.Width, Height: t.Props.Height}
			return st, nil
		}
	}
	for _, name := range p.Tracks { // engines before tracks2
		if videoCodecs[name] {
			st.Video = Track{Codec: name}
			break
		}
	}
	return st, nil
}

func parseSegments(raw []byte) ([]Segment, error) {
	var p struct {
		Segments []struct {
			Start    time.Time `json:"start"`
			Duration *float64  `json:"duration"`
		} `json:"segments"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("video: parse recordings: %w", err)
	}
	segs := make([]Segment, 0, len(p.Segments))
	for _, s := range p.Segments {
		seg := Segment{Start: s.Start}
		if s.Duration != nil {
			seg.Duration = time.Duration(*s.Duration * float64(time.Second))
		}
		segs = append(segs, seg)
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].Start.Before(segs[j].Start) })
	return segs, nil
}

func isAlreadyExists(body []byte) bool {
	return bytes.Contains(body, []byte("already exists"))
}

// MediaMTX runs MediaMTX as a supervised sidecar and implements Engine.
type MediaMTX struct {
	MediaMTXConfig
	log    *slog.Logger
	client *http.Client
	// patient has no limit of its own: the one who asks sets it.
	patient *http.Client

	life sync.Mutex // one Start or Stop at a time; taken before mu
	mu   sync.Mutex
	proc *process  // the engine that takes calls; nil before Start and once Stop has begun
	last *process  // the one started last, for Exited
	pub  publisher // this start's loopback RTSP credentials

	output *engineLog // of every start; nil before the first

	changing sync.Mutex             // one change of the pulls at a time; taken before pullsMu, for a pull may take 10 s to end
	pullsMu  sync.Mutex             // never held for long
	pulls    map[string]*pullHandle // by path name
	refused  map[string]refusal     // Sources that the engine did not add, by path name

	askingMu sync.Mutex
	asking   map[string]*asking // the questions about paths without an answer yet, by API path

	frames   FrameSink     // nil: frames are not reported
	leftover func(pid int) // hears of an ended leftover
	logins   Logins        // nil: nothing is remembered
}

// Logins tells how a camera has taken the Camera's login so far, and takes
// note when it does so with Digest (ADR-0017, decision 10).
type Logins func(cam CameraID) (pull.Login, error)

// FrameSink receives the frames of analysed Sources (ADR-0020). It is called
// on the packet path and must not block.
type FrameSink func(cam CameraID, s Stream, f Frame)

// pullHandle is one running camera pull (internal/pull).
type pullHandle struct {
	src       Source
	keyframes *pull.Ring                   // of an analysed Source; nil otherwise
	failure   atomic.Pointer[pull.Failure] // of the last attempt; nil while video flows
	uptake    atomic.Int32                 // Uptake, by the last attempt
	inClear   atomic.Bool                  // how the camera took the login last
	cancel    context.CancelFunc
	done      chan struct{}
}

// refusal is a Source that the engine did not add.
type refusal struct {
	src Source
	at  time.Time
}

func (h *pullHandle) stop() {
	h.cancel()
	<-h.done
}

// told notes what the pull tells: the Failure of an attempt, or nil once video flows.
func (h *pullHandle) told(f *pull.Failure) {
	h.failure.Store(f)
	u := Untold
	switch {
	case f == nil:
		u = Taken
	case f.Unanswered:
		u = Refused
	}
	h.uptake.Store(int32(u))
}

// Option customises a MediaMTX engine.
type Option func(*MediaMTX)

// WithLogger sets the logger; the default discards.
func WithLogger(l *slog.Logger) Option { return func(m *MediaMTX) { m.log = l } }

// WithFrames reports the frames of every Source marked Analyse to sink.
func WithFrames(sink FrameSink) Option { return func(m *MediaMTX) { m.frames = sink } }

// WithLeftover tells f of each engine of an earlier Hive of the same data
// directory that Start found running and ended.
func WithLeftover(f func(pid int)) Option { return func(m *MediaMTX) { m.leftover = f } }

// WithLogins asks l before each session with a camera.
func WithLogins(l Logins) Option { return func(m *MediaMTX) { m.logins = l } }

// NewMediaMTX validates cfg, applies defaults and locates the binary.
func NewMediaMTX(cfg MediaMTXConfig, opts ...Option) (*MediaMTX, error) {
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if cfg.Binary == "" {
		p, err := exec.LookPath("mediamtx")
		if err != nil {
			return nil, fmt.Errorf("%w: not in PATH", ErrMissingTool)
		}
		cfg.Binary = p
	} else if _, err := os.Stat(cfg.Binary); err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrMissingTool, cfg.Binary, err)
	}
	m := &MediaMTX{MediaMTXConfig: cfg, log: slog.New(slog.DiscardHandler), client: &http.Client{Timeout: 5 * time.Second}, patient: &http.Client{},
		pulls: map[string]*pullHandle{}, refused: map[string]refusal{}, asking: map[string]*asking{}, leftover: func(int) {}}
	for _, o := range opts {
		o(m)
	}
	return m, nil
}

// Start implements Engine. When it fails, no engine is left.
func (m *MediaMTX) Start(ctx context.Context) error {
	m.life.Lock()
	defer m.life.Unlock()
	m.mu.Lock() // calls to the engine wait for its start
	defer m.mu.Unlock()
	if m.proc != nil {
		return nil
	}
	if err := m.clearTheWay(ctx); err != nil {
		return err
	}
	confPath, pub, err := m.writeConfig()
	if err != nil {
		return err
	}
	if m.output == nil { // one for all starts
		m.output = newEngineLog(filepath.Join(m.WorkDir, "mediamtx.log"), m.log)
	}
	p, err := startProcess(m.Binary, confPath, m.WorkDir, m.output, m.StopGrace, m.log)
	if err != nil {
		return fmt.Errorf("video: start mediamtx: %w", err)
	}
	m.log.Info("mediamtx started", "pid", p.cmd.Process.Pid, "config", confPath)
	m.last, m.pub = p, pub
	if err := waitForAPI(ctx, net.JoinHostPort(m.Host, strconv.Itoa(m.APIPort)), p.exited, m.StartLimit); err != nil {
		p.end() // it would hold the ports of the next start
		return fmt.Errorf("video: mediamtx API did not come up: %w", err)
	}
	m.proc = p
	return nil
}

// configPath is the engine's configuration in the work directory.
func (m *MediaMTX) configPath() string { return filepath.Join(m.WorkDir, "mediamtx.yml") }

// clearTheWay ends what an earlier Hive left running and makes sure that the
// ports are free: the engine would end at once without them, and the Hive
// would talk to whoever holds them.
func (m *MediaMTX) clearTheWay(ctx context.Context) error {
	if m.WorkDir != "" { // before writeConfig: a leftover would load the new file
		if err := m.endLeftovers(ctx, m.configPath()); err != nil {
			return err
		}
	}
	lc := net.ListenConfig{}
	for _, port := range []int{m.APIPort, m.WebRTCPort} {
		ln, err := lc.Listen(ctx, "tcp", net.JoinHostPort(m.Host, strconv.Itoa(port)))
		if err != nil {
			return errNotFree(port, "tcp", err)
		}
		_ = ln.Close()
	}
	udp, err := lc.ListenPacket(ctx, "udp", ":"+strconv.Itoa(m.WebRTCUDPPort))
	if err != nil {
		return errNotFree(m.WebRTCUDPPort, "udp", err)
	}
	return udp.Close()
}

func errNotFree(port int, network string, err error) error {
	return fmt.Errorf("video: port %d/%s is not free: %w", port, network, err)
}

// writeConfig prepares the work and archive directories and writes this
// start's configuration with fresh publisher credentials.
func (m *MediaMTX) writeConfig() (string, publisher, error) {
	if m.WorkDir == "" {
		dir, err := os.MkdirTemp("", "camhive-video-")
		if err != nil {
			return "", publisher{}, err
		}
		m.WorkDir = dir
	} else if err := os.MkdirAll(m.WorkDir, 0o750); err != nil {
		return "", publisher{}, fmt.Errorf("video: workdir: %w", err)
	}
	if err := os.MkdirAll(m.ArchiveDir, 0o750); err != nil {
		return "", publisher{}, fmt.Errorf("video: archive dir: %w", err)
	}
	pub, err := newPublisher(m.RTSPPort)
	if err != nil {
		return "", publisher{}, err
	}
	confPath := m.configPath()
	return confPath, pub, os.WriteFile(confPath, []byte(m.baseYAML(pub)), 0o600)
}

// Exited returns a channel closed when the current MediaMTX process exits
// (ingest.Supervised). Before Start it returns a closed channel.
func (m *MediaMTX) Exited() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.last == nil {
		closed := make(chan struct{})
		close(closed)
		return closed
	}
	return m.last.exited
}

// PID returns the MediaMTX process id, or 0 when not running.
func (m *MediaMTX) PID() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.proc == nil {
		return 0
	}
	return m.proc.cmd.Process.Pid
}

// Stop implements Engine: camera pulls end with the process; a restarted
// engine gets its sources again through AddSource. It returns once the
// process is gone. Calls to the engine fail meanwhile and do not wait.
func (m *MediaMTX) Stop() error {
	m.life.Lock()
	defer m.life.Unlock()
	m.mu.Lock()
	p := m.proc
	m.proc = nil
	m.mu.Unlock()
	m.stopPulls()
	if p != nil {
		p.end()
	}
	return nil
}

// AddSource implements Engine: add the path, or replace it when it exists,
// and pull the camera into it. A changed source (URL, audio) restarts the
// pull; the same source again leaves it running.
func (m *MediaMTX) AddSource(ctx context.Context, src Source) error {
	name := pathName(src.Camera, src.Stream)
	err := m.putPath(ctx, name)
	m.noteAdded(ctx, name, src, err)
	if err != nil {
		return err
	}
	m.startPull(name, src)
	return nil
}

// noteAdded remembers a Source that the engine did not add. That the Hive ended the call,
// has no socket or no engine is no refusal.
func (m *MediaMTX) noteAdded(ctx context.Context, name string, src Source, err error) {
	m.pullsMu.Lock()
	defer m.pullsMu.Unlock()
	switch {
	case err == nil:
		delete(m.refused, name)
	case ctx.Err() == nil && !errors.Is(err, ErrNotAsked) && !errors.Is(err, ErrNotReady):
		m.refused[name] = refusal{src: src, at: time.Now().UTC()}
	}
}

// Uptakes tells of every Source what the engine does with it (ingest.Taking), from
// memory: the engine is not asked.
func (m *MediaMTX) Uptakes() []SourceUptake {
	m.pullsMu.Lock()
	defer m.pullsMu.Unlock()
	out := make([]SourceUptake, 0, len(m.pulls)+len(m.refused))
	for name, h := range m.pulls {
		u := Uptake(h.uptake.Load())
		if _, no := m.refused[name]; no && u == Untold {
			u = Refused
		}
		out = append(out, SourceUptake{Camera: h.src.Camera, Stream: h.src.Stream, Uptake: u})
	}
	for name, r := range m.refused {
		if m.pulls[name] == nil {
			out = append(out, SourceUptake{Camera: r.src.Camera, Stream: r.src.Stream, Uptake: Refused})
		}
	}
	return out
}

// putPath creates or replaces an engine path that waits for a publisher.
func (m *MediaMTX) putPath(ctx context.Context, name string) error {
	m.mu.Lock()
	body := m.pathConfig() // SetSegmentDuration may change it
	m.mu.Unlock()
	status, resp, err := m.api(ctx, http.MethodPost, "/v3/config/paths/add/"+name, body)
	if err != nil {
		return err
	}
	if status == http.StatusBadRequest && isAlreadyExists(resp) {
		status, resp, err = m.api(ctx, http.MethodPost, "/v3/config/paths/replace/"+name, body)
		if err != nil {
			return err
		}
	}
	if status != http.StatusOK {
		return fmt.Errorf("video: add source %s: %s", name, resp)
	}
	return nil
}

// startPull runs the camera pull for a path unless the same source is
// already being pulled.
func (m *MediaMTX) startPull(name string, src Source) {
	m.mu.Lock()
	target := m.pub.url(name)
	m.mu.Unlock()

	m.changing.Lock()
	defer m.changing.Unlock()
	var ring *pull.Ring
	if h := m.pullInto(name); h != nil {
		if h.src == src {
			return
		}
		h.stop()
		ring = h.keyframes // an episode may be reading it
	}
	switch {
	case !src.Analyse:
		ring = nil
	case ring == nil:
		ring = pull.NewRing()
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &pullHandle{src: src, keyframes: ring, cancel: cancel, done: make(chan struct{})}
	m.pullsMu.Lock()
	m.pulls[name] = h
	m.pullsMu.Unlock()
	go func() {
		defer close(h.done)
		pull.Run(ctx, pull.Config{Source: src.URL, Target: target, Audio: src.Audio, OnFrame: m.frameFunc(src), Keyframes: ring,
			OnFailure: h.told, Login: m.login(src.Camera), OnLogin: h.inClear.Store, Logger: m.log.With("camera", src.Camera, "stream", src.Stream)})
	}()
}

// login is what a pull asks of Logins; nil without.
func (m *MediaMTX) login(cam CameraID) func() (pull.Login, error) {
	if m.logins == nil {
		return nil
	}
	return func() (pull.Login, error) { return m.logins(cam) }
}

// Keyframes returns the last keyframes of a Camera's analysed Stream
// (ADR-0025), kept in memory, and which Stream that is; false when none of
// its Streams is pulled for analysis. While the analysed Stream changes, two
// of them may be pulled for a moment: it returns either one's, so ask again
// for each episode.
func (m *MediaMTX) Keyframes(cam CameraID) (*pull.Ring, Stream, bool) {
	m.pullsMu.Lock()
	defer m.pullsMu.Unlock()
	for _, h := range m.pulls {
		if h.src.Camera == cam && h.keyframes != nil {
			return h.keyframes, h.src.Stream, true
		}
	}
	return nil, "", false
}

// frameFunc forwards an analysed Source's frames to the sink; nil otherwise.
func (m *MediaMTX) frameFunc(src Source) pull.FrameFunc {
	if !src.Analyse || m.frames == nil {
		return nil
	}
	sink, cam, stream := m.frames, src.Camera, src.Stream
	return func(at time.Time, size int, key bool) { sink(cam, stream, Frame{At: at, Size: size, Key: key}) }
}

// stopPull ends a path's pull and forgets the Source.
func (m *MediaMTX) stopPull(name string) {
	m.changing.Lock()
	defer m.changing.Unlock()
	if h := m.pullInto(name); h != nil {
		h.stop()
	}
	m.pullsMu.Lock()
	defer m.pullsMu.Unlock()
	delete(m.pulls, name)
	delete(m.refused, name)
}

func (m *MediaMTX) stopPulls() {
	m.changing.Lock()
	defer m.changing.Unlock()
	m.pullsMu.Lock()
	all := slices.Collect(maps.Values(m.pulls))
	m.pullsMu.Unlock()
	for _, h := range all {
		h.cancel() // all at once: one that hangs costs its time once
	}
	for _, h := range all {
		<-h.done
	}
	m.pullsMu.Lock()
	defer m.pullsMu.Unlock()
	clear(m.pulls)
	clear(m.refused)
}

// pullInto returns the pull that publishes to a path; nil when there is none.
func (m *MediaMTX) pullInto(name string) *pullHandle {
	m.pullsMu.Lock()
	defer m.pullsMu.Unlock()
	return m.pulls[name]
}

// notAdded is why the Source of a path that the engine does not know has no video; nil for
// one that the engine did not refuse.
func (m *MediaMTX) notAdded(name string) *pull.Failure {
	m.pullsMu.Lock()
	defer m.pullsMu.Unlock()
	if r, ok := m.refused[name]; ok {
		return &pull.Failure{Reason: pull.Engine, At: r.at}
	}
	return nil
}

// RemoveSource implements Engine. It fails while the path still closes its recording; the
// pull has ended all the same.
func (m *MediaMTX) RemoveSource(ctx context.Context, cam CameraID, s Stream) error {
	name := pathName(cam, s)
	m.stopPull(name)
	if err := m.released(ctx, name); err != nil {
		return err
	}
	status, resp, err := m.api(ctx, http.MethodDelete, "/v3/config/paths/delete/"+name, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK && status != http.StatusNotFound {
		return fmt.Errorf("video: remove source: %s", resp)
	}
	return nil
}

// released waits until a path has let go of its stream, whose pull has ended. A path that
// is deleted before keeps the engine's path manager waiting for as long as its recorder
// waits for the disk, and with it every other Camera's reconnect and the question whether
// the engine lives: the Hive would end an engine that records (ADR-0002, #294). This only
// keeps the one who asks waiting: the path answers when it has closed the recording.
func (m *MediaMTX) released(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, releaseLimit)
	defer cancel()
	for {
		code, resp, err := m.ask(ctx, "/v3/paths/get/"+name)
		if err != nil {
			return fmt.Errorf("video: %s is not deleted while it closes its recording: %w", name, err)
		}
		if st, err := parseStatus(resp); code != http.StatusOK || err == nil && !st.Ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("video: %s is not deleted: it keeps its stream", name)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// asking is a question about paths; the answer is there once done is closed.
type asking struct {
	done chan struct{}
	code int
	body []byte
	err  error
}

// ask asks the engine about paths, with a GET of one or of the list of all, and waits as
// long as for any call. A path whose recorder waits for the disk does not answer, and
// MediaMTX keeps each question, with its connection, until it does, though nobody waits
// for it any more. So each question is there once at a time, and who comes meanwhile waits
// for it, too. Its answer may be older than they are: then they ask anew.
func (m *MediaMTX) ask(ctx context.Context, path string) (int, []byte, error) {
	limit, cancel := context.WithTimeout(ctx, m.client.Timeout)
	defer cancel()
	for first := true; ; first = false {
		a, mine := m.pending(ctx, path)
		select {
		case <-a.done:
			if mine || !first {
				return a.code, a.body, a.err
			}
		case <-limit.Done():
			return 0, nil, fmt.Errorf("video: the engine does not answer %s: %w", path, limit.Err())
		}
	}
}

// pending returns the question that has no answer yet, or a new one, which is the
// caller's.
func (m *MediaMTX) pending(ctx context.Context, path string) (a *asking, mine bool) {
	m.askingMu.Lock()
	defer m.askingMu.Unlock()
	if a := m.asking[path]; a != nil {
		return a, false
	}
	a = &asking{done: make(chan struct{})}
	m.asking[path] = a
	open := context.WithoutCancel(ctx) // it ends with the answer or with the engine
	go func() {
		a.code, a.body, a.err = m.call(open, m.patient, http.MethodGet, path, nil)
		m.askingMu.Lock()
		delete(m.asking, path)
		m.askingMu.Unlock()
		close(a.done)
	}()
	return a, true
}

// releaseLimit is for a path to let go of its stream.
const releaseLimit = 5 * time.Second

// Status implements Engine. A source whose camera sends no video (yet) is
// not ready, whether the engine lists its path or not, and says why.
func (m *MediaMTX) Status(ctx context.Context, cam CameraID, s Stream) (Status, error) {
	name := pathName(cam, s)
	code, resp, err := m.ask(ctx, "/v3/paths/get/"+name)
	if err != nil {
		return Status{}, err
	}
	h := m.pullInto(name)
	var st Status
	switch {
	case code == http.StatusNotFound && h == nil:
		if st.Failure = m.notAdded(name); st.Failure == nil {
			return Status{}, ErrNotFound
		}
	case code == http.StatusNotFound:
	case code != http.StatusOK:
		return Status{}, fmt.Errorf("video: status: %s", resp)
	default:
		if st, err = parseStatus(resp); err != nil {
			return Status{}, err
		}
	}
	if h != nil {
		st.Failure, st.LoginInClear = h.failure.Load(), h.inClear.Load()
	}
	return st, nil
}

// Segments implements Engine.
func (m *MediaMTX) Segments(ctx context.Context, cam CameraID, s Stream) ([]Segment, error) {
	status, resp, err := m.api(ctx, http.MethodGet, "/v3/recordings/get/"+pathName(cam, s), nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("video: segments: %s", resp)
	}
	return parseSegments(resp)
}

// alive is a path in the configuration of every start that no Camera has: nobody
// publishes to it, and it records nothing.
const alive = "hive/alive"

// question is what Answers asks for. The engine's one path manager has to answer it;
// without the manager no Camera is recorded. A Camera's path, and so the list of all,
// would wait for a slow disk; a path that is not there would be a line in the engine's
// log each time, and that may be on a slow disk too (#294).
const question = "/v3/paths/get/" + alive

// ErrNotAsked is a question that never left the Hive, which has no socket for it: it
// says nothing about the engine.
var ErrNotAsked = errors.New("video: the engine could not be asked")

// Answers asks the engine whether it lives (#290); any answer says so. It waits as long
// as ctx lets it.
func (m *MediaMTX) Answers(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.apiURL(question), nil)
	if err != nil {
		return err
	}
	resp, err := m.patient.Do(req)
	if err != nil {
		if pull.NoSocket(err) {
			return fmt.Errorf("%w: %w", ErrNotAsked, err)
		}
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16)) // for the connection's next use
	_ = resp.Body.Close()
	return nil
}

// iceEntry is MediaMTX's webrtcICEServers2 item.
type iceEntry struct {
	URL      string `json:"url"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

// iceSchemes are those MediaMTX takes. With another one it does not start, and the
// Hive would not record for what the cloud sent.
var iceSchemes = []string{"stun:", "turn:", "turns:"}

// errPathWaits is an engine that must not be given new servers now.
var errPathWaits = errors.New("video: the engine keeps its ICE servers while a path does not answer")

// pathsLimit is for all paths to answer; a remote viewer's offer waits for it.
const pathsLimit = time.Second

// pathsAnswer asks the engine for its paths, each of which has to answer.
func (m *MediaMTX) pathsAnswer(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, pathsLimit)
	defer cancel()
	_, _, err := m.ask(ctx, "/v3/paths/list")
	if err != nil {
		return fmt.Errorf("%w: %w", errPathWaits, err)
	}
	return nil
}

// SetICEServers replaces the ICE servers the engine advertises to WebRTC viewers
// (STUN/TURN), in the running one without a restart and in every one started later
// (#290); it implements ICEUpdater.
//
// For new servers MediaMTX closes its WebRTC server and its API and opens them again. The
// closing waits for every viewer, a viewer for its path, a path for its disk: without an
// API the Hive would end an engine that records (ADR-0002, #294). So while a path does not
// answer this fails and the engine goes on with the servers it has; the cloud pushes again
// before the next remote viewer's offer.
func (m *MediaMTX) SetICEServers(ctx context.Context, servers []ICEServer) error {
	list := make([]iceEntry, 0, len(servers))
	for n, s := range servers {
		if !slices.ContainsFunc(iceSchemes, func(scheme string) bool { return strings.HasPrefix(s.URL, scheme) }) {
			return fmt.Errorf("video: ICE server %d of %d is neither STUN nor TURN", n+1, len(servers))
		}
		list = append(list, iceEntry(s))
	}
	m.mu.Lock()
	m.ICEServers = slices.Clone(servers)
	m.mu.Unlock()
	err := m.pathsAnswer(ctx)
	if err == nil {
		err = m.patchICEServers(ctx, list)
	}
	if errors.Is(err, ErrNotReady) {
		return nil // not running: it starts with them
	}
	return err
}

func (m *MediaMTX) patchICEServers(ctx context.Context, list []iceEntry) error {
	body, _ := json.Marshal(map[string]any{"webrtcICEServers2": list})
	status, out, err := m.api(ctx, http.MethodPatch, "/v3/config/global/patch", body)
	if err == nil && status/100 != 2 {
		return fmt.Errorf("video: set ICE servers: %d: %s", status, strings.TrimSpace(string(out)))
	}
	return err
}

// SetSegmentDuration changes how long recording segments are, for the
// paths there are and those added later; it implements
// SegmentDurationSetter. MediaMTX closes each path's current segment and
// starts the next one with the new length.
func (m *MediaMTX) SetSegmentDuration(ctx context.Context, d time.Duration) error {
	m.mu.Lock()
	m.SegmentDuration = d
	m.mu.Unlock()
	body, _ := json.Marshal(map[string]any{"recordSegmentDuration": d.String()})
	for _, name := range m.pathNames() {
		status, out, err := m.api(ctx, http.MethodPatch, "/v3/config/paths/patch/"+name, body)
		if errors.Is(err, ErrNotReady) {
			return nil // not running: the paths get it when they are added again
		}
		if err != nil {
			return err
		}
		if status/100 != 2 {
			return fmt.Errorf("video: segment duration of %s: %d: %s", name, status, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// pathNames lists the paths being pulled into, sorted.
func (m *MediaMTX) pathNames() []string {
	m.pullsMu.Lock()
	defer m.pullsMu.Unlock()
	names := make([]string, 0, len(m.pulls))
	for name := range m.pulls {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (m *MediaMTX) apiURL(path string) string {
	return fmt.Sprintf("http://%s:%d%s", m.Host, m.APIPort, path)
}

// api performs one control-API call and returns status code and body.
func (m *MediaMTX) api(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	return m.call(ctx, m.client, method, path, body)
}

func (m *MediaMTX) call(ctx context.Context, client *http.Client, method, path string, body []byte) (int, []byte, error) {
	m.mu.Lock()
	running := m.proc != nil
	m.mu.Unlock()
	if !running {
		return 0, nil, ErrNotReady
	}
	req, err := http.NewRequestWithContext(ctx, method, m.apiURL(path), bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if pull.NoSocket(err) {
		return 0, nil, fmt.Errorf("%w: %w", ErrNotAsked, err)
	}
	if err != nil {
		return 0, nil, fmt.Errorf("video: mediamtx api %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, b, err
}

// errEnded is an engine that ended before its API answered.
var errEnded = errors.New("it ended at once; engine/mediamtx.log says why")

// waitForAPI returns once addr takes connections, limit is over, ctx ends or
// exited closes.
func waitForAPI(ctx context.Context, addr string, exited <-chan struct{}, limit time.Duration) error {
	ctx, cancel := context.WithTimeoutCause(ctx, limit, fmt.Errorf("not within %v; engine/mediamtx.log may say why", limit))
	defer cancel()
	d := net.Dialer{Timeout: 500 * time.Millisecond}
	for {
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-exited:
			return errEnded
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Compile-time check.
var _ Engine = (*MediaMTX)(nil)
