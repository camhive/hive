// Package health watches camera streams through the video engine and turns
// raw status into something a person can act on: online/offline per stream
// and per camera with hysteresis (one bad poll is noise), bitrate from byte
// deltas, and camera.online / camera.offline events for the timeline and
// the cloud.
package health

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/logging"
	"github.com/camhive/hive/internal/pull"
	"github.com/camhive/hive/internal/video"
)

// CameraLister is the part of the store health needs.
type CameraLister interface {
	List(ctx context.Context) ([]camera.Camera, error)
}

// Event is a status change.
type Event struct {
	Kind   string // camera.online | camera.offline
	Camera string
	At     time.Time
	Data   json.RawMessage // {"stream": "main"} for the stream that flipped
}

// Retired is a camera the hive stopped watching while it was offline, or
// before it was seen online since the start: the owner disabled or removed
// it (ADR-0021 amendment 2026-12-22). It carries the camera id only, so
// the cloud can end the camera's Outage without learning anything else.
type Retired struct {
	Camera string
	At     time.Time
	Reason string // disabled | removed
}

// StreamHealth is the state of one stream.
type StreamHealth struct {
	Stream        string    `json:"stream"`
	Online        bool      `json:"online"`
	Since         time.Time `json:"since"` // when the current state began
	BitrateKbps   int64     `json:"bitrate_kbps"`
	BytesReceived int64     `json:"bytes_received"`
	Tracks        []string  `json:"tracks"`
	Readers       int       `json:"readers"`
	LastError     string    `json:"last_error,omitempty"`
	// NotConnected is why the stream has no video and when that was last
	// tried (ADR-0015, decision 5); nil while online and until an attempt
	// has ended.
	NotConnected *pull.Failure `json:"not_connected,omitempty"`
	// LoginInClear: the camera took its login in clear in the last session
	// that it answered (ADR-0017, decision 10). The API shows it to the owner.
	LoginInClear bool `json:"login_in_clear,omitempty"`
}

// CameraHealth is the state of one camera: online when its main stream is.
type CameraHealth struct {
	Camera  string                  `json:"camera"`
	Enabled bool                    `json:"enabled"`
	Online  bool                    `json:"online"`
	Streams map[string]StreamHealth `json:"streams"`
	Care    *CareSummary            `json:"care,omitempty"` // camera care (#163), filled by the API
}

// FirstConnectGrace is how long a stream not yet seen online in this run
// may fail before it is told offline: at a start or an enable the engine
// is still connecting, which takes a few seconds and longer on a small
// computer with several cameras (#184 review 2).
const FirstConnectGrace = 30 * time.Second

// Options tune the monitor.
type Options struct {
	Interval     time.Duration // poll period; default 5s
	OfflineAfter int           // consecutive bad polls before offline; default 2
	Now          func() time.Time
	OnEvent      func(Event)
	// OnSample sees every poll of every stream (camera care, #163). It
	// runs under the Monitor's lock: keep it short, never call back.
	OnSample func(Sample)
	// OnRetired sees a camera disabled or removed while not online; it runs
	// after the poll, outside the Monitor's lock.
	OnRetired func(Retired)
	// OfflineTold says whether the last run told the cloud that a camera
	// was offline and never told it back online (the last stored camera
	// event). It is asked once per camera, the first time this run sees it
	// enabled, under the Monitor's lock; nil: never.
	OfflineTold func(camera string) bool
	// Step hears that the Monitor moves (#283): at every poll, and at every
	// stream of it.
	Step   func()
	Logger *slog.Logger
}

// Monitor polls and remembers.
type Monitor struct {
	store  CameraLister
	engine video.Engine
	opts   Options

	mu   sync.RWMutex
	cams map[string]*camState
}

type camState struct {
	enabled bool
	streams map[string]*streamState
	// toldAtStart: the last run told this camera offline (OfflineTold);
	// its main stream starts as told, once.
	toldAtStart bool
}

type streamState struct {
	StreamHealth
	failures int
	// told: the stream's being offline is told (camera.offline for the
	// main stream) until it is online again. A new stream is not told: a
	// camera enabled again, added, or down since the start is told offline
	// once it fails OfflineAfter polls, as one that went down (#184 review).
	told bool
	// seen: online at least once since this run made it; until then a
	// failure counts only after FirstConnectGrace from Since (its start).
	seen       bool
	lastBytes  int64
	lastSample time.Time
}

// New creates a Monitor.
func New(store CameraLister, engine video.Engine, opts Options) *Monitor {
	if opts.Interval == 0 {
		opts.Interval = 5 * time.Second
	}
	if opts.OfflineAfter == 0 {
		opts.OfflineAfter = 2
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.OnEvent == nil {
		opts.OnEvent = func(Event) {}
	}
	if opts.OnSample == nil {
		opts.OnSample = func(Sample) {}
	}
	if opts.OnRetired == nil {
		opts.OnRetired = func(Retired) {}
	}
	if opts.Step == nil {
		opts.Step = func() {}
	}
	if opts.OfflineTold == nil {
		opts.OfflineTold = func(string) bool { return false }
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Monitor{store: store, engine: engine, opts: opts, cams: map[string]*camState{}}
}

// Run polls every Interval until ctx is cancelled.
func (m *Monitor) Run(ctx context.Context) {
	t := time.NewTicker(m.opts.Interval)
	defer t.Stop()
	for {
		if err := m.Poll(ctx); err != nil {
			m.opts.Logger.Warn("health poll", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Poll reads every enabled camera's streams once and updates state.
func (m *Monitor) Poll(ctx context.Context) error {
	cams, err := m.store.List(ctx)
	m.opts.Step()
	if err != nil {
		return err
	}
	now := m.opts.Now()
	answers := m.ask(ctx, cams)
	var events []Event
	var retired []Retired
	m.mu.Lock()
	seen := map[string]bool{}
	for _, c := range cams {
		id := string(c.ID)
		seen[id] = true
		cs := m.cams[id]
		if cs == nil {
			cs = &camState{streams: map[string]*streamState{}, toldAtStart: c.Enabled && m.opts.OfflineTold(id)}
			m.cams[id] = cs
		}
		if cs.enabled && !c.Enabled && !cs.mainOnline() {
			retired = append(retired, Retired{Camera: id, At: now, Reason: "disabled"})
		}
		cs.enabled = c.Enabled
		if !c.Enabled {
			cs.streams = map[string]*streamState{} // silent: disabling is not an outage
			cs.toldAtStart = false
			continue
		}
		for name := range c.Streams {
			events = append(events, m.update(cs, id, string(name), answers[streamKey{c.ID, name}], now)...)
		}
	}
	retired = append(retired, m.forget(seen, now)...)
	m.mu.Unlock()
	for _, e := range events {
		m.opts.OnEvent(e)
	}
	for _, r := range retired {
		m.opts.OnRetired(r)
	}
	return nil
}

type streamKey struct {
	camera camera.ID
	stream camera.Stream
}

type answer struct {
	status video.Status
	err    error
}

// ask reads every enabled camera's streams from the engine, without the lock: an
// engine that hangs takes seconds for each, and who reads the Monitor must not wait
// for it (#290).
func (m *Monitor) ask(ctx context.Context, cams []camera.Camera) map[streamKey]answer {
	out := map[streamKey]answer{}
	for _, c := range cams {
		if !c.Enabled {
			continue
		}
		for name := range c.Streams {
			st, err := m.engine.Status(ctx, video.CameraID(c.ID), video.Stream(name))
			out[streamKey{c.ID, name}] = answer{st, err}
			m.opts.Step()
		}
	}
	return out
}

// forget drops the cameras the store no longer lists and returns those
// removed while enabled and not online. The caller holds the lock.
func (m *Monitor) forget(seen map[string]bool, now time.Time) []Retired {
	var out []Retired
	for id, cs := range m.cams {
		if seen[id] {
			continue
		}
		if cs.enabled && !cs.mainOnline() {
			out = append(out, Retired{Camera: id, At: now, Reason: "removed"})
		}
		delete(m.cams, id)
	}
	return out
}

// mainOnline reports whether the camera's main stream is online: a camera
// that is not may have an open camera.offline Outage in the cloud.
func (cs *camState) mainOnline() bool {
	ss := cs.streams["main"]
	return ss != nil && ss.Online
}

// update takes one stream's answer in and returns the events it caused. The caller
// holds the lock.
func (m *Monitor) update(cs *camState, cam, stream string, a answer, now time.Time) []Event {
	ss := cs.stream(stream, now)
	st, err := a.status, a.err
	ok := err == nil && st.Ready
	m.opts.OnSample(Sample{Camera: cam, Stream: stream, At: now, Ready: ok, Status: st, Err: err})
	if err != nil {
		ss.LastError = logging.RedactText(err.Error())
	} else {
		ss.LastError, ss.LoginInClear = "", st.LoginInClear
	}
	// Camera-level events follow the main stream; sub streams change silently.
	if ok {
		ss.failures, ss.told, ss.seen = 0, false, true
		ss.NotConnected = nil
		ss.updateCounters(st, now)
		if !ss.Online {
			ss.Online, ss.Since = true, now
			if stream == "main" {
				return []Event{{Kind: "camera.online", Camera: cam, At: now, Data: streamData(stream)}}
			}
		}
		return nil
	}
	events := ss.failed(cam, m.opts.OfflineAfter, now)
	if !ss.Online {
		ss.NotConnected = failureOf(st, err, now)
	}
	return events
}

// failureOf is why a stream has no video. An engine that does not answer
// says nothing about the camera; one that does not know the stream yet has
// not tried it.
func failureOf(st video.Status, err error, now time.Time) *pull.Failure {
	switch {
	case err == nil:
		return st.Failure
	case errors.Is(err, video.ErrNotFound):
		return nil
	}
	return &pull.Failure{Reason: pull.Engine, At: now}
}

// stream returns the camera's state of a stream, new when there is none.
func (cs *camState) stream(name string, now time.Time) *streamState {
	ss := cs.streams[name]
	if ss == nil {
		ss = &streamState{StreamHealth: StreamHealth{Stream: name, Since: now}}
		if name == "main" {
			ss.told, cs.toldAtStart = cs.toldAtStart, false
		}
		cs.streams[name] = ss
	}
	return ss
}

// failed counts a bad poll: after `after` in a row the stream is offline,
// told once (camera.offline for the main stream); a stream never seen
// online not before FirstConnectGrace from its start.
func (ss *streamState) failed(cam string, after int, now time.Time) []Event {
	ss.failures++
	if ss.told || ss.failures < after || !ss.seen && now.Sub(ss.Since) < FirstConnectGrace {
		return nil
	}
	if ss.Online {
		ss.Online, ss.Since = false, now
	}
	ss.told, ss.BitrateKbps = true, 0
	if ss.Stream != "main" {
		return nil
	}
	return []Event{{Kind: "camera.offline", Camera: cam, At: now, Data: streamData(ss.Stream)}}
}

func (ss *streamState) updateCounters(st video.Status, now time.Time) {
	if !ss.lastSample.IsZero() && st.BytesReceived >= ss.lastBytes {
		if dt := now.Sub(ss.lastSample).Seconds(); dt > 0 {
			ss.BitrateKbps = int64(float64(st.BytesReceived-ss.lastBytes) * 8 / 1000 / dt)
		}
	}
	ss.lastBytes, ss.lastSample = st.BytesReceived, now
	ss.BytesReceived, ss.Tracks, ss.Readers = st.BytesReceived, st.Tracks, st.Readers
}

func streamData(stream string) json.RawMessage {
	d, _ := json.Marshal(map[string]string{"stream": stream})
	return d
}

// Camera returns a camera's health; zero value when unknown.
func (m *Monitor) Camera(id string) CameraHealth {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cs, ok := m.cams[id]
	if !ok {
		return CameraHealth{}
	}
	return cs.health(id)
}

// All returns every known camera's health, sorted by id.
func (m *Monitor) All() []CameraHealth {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]CameraHealth, 0, len(m.cams))
	for id, cs := range m.cams {
		out = append(out, cs.health(id))
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Camera < out[b].Camera })
	return out
}

func (cs *camState) health(id string) CameraHealth {
	h := CameraHealth{Camera: id, Enabled: cs.enabled, Streams: make(map[string]StreamHealth, len(cs.streams))}
	for name, ss := range cs.streams {
		h.Streams[name] = ss.StreamHealth
	}
	if main, ok := cs.streams["main"]; ok {
		h.Online = main.Online
	}
	return h
}
