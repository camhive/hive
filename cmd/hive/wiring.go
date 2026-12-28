package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/archivekey"
	"github.com/camhive/hive/internal/auth"
	"github.com/camhive/hive/internal/datamove"
	"github.com/camhive/hive/internal/detect/source"
	"github.com/camhive/hive/internal/diag"
	"github.com/camhive/hive/internal/diskhealth"
	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/entitlements"
	"github.com/camhive/hive/internal/events"
	"github.com/camhive/hive/internal/export"
	"github.com/camhive/hive/internal/health"
	"github.com/camhive/hive/internal/hiveagent"
	"github.com/camhive/hive/internal/hiveapp"
	"github.com/camhive/hive/internal/hiveconfig"
	"github.com/camhive/hive/internal/ingest"
	"github.com/camhive/hive/internal/locate"
	"github.com/camhive/hive/internal/motion"
	"github.com/camhive/hive/internal/objects"
	"github.com/camhive/hive/internal/ptz"
	"github.com/camhive/hive/internal/pulse"
	"github.com/camhive/hive/internal/recording"
	"github.com/camhive/hive/internal/retention"
	"github.com/camhive/hive/internal/store"
	"github.com/camhive/hive/internal/update/journal"
	"github.com/camhive/hive/internal/video"
)

// filingAfter is how long a hive runs before it files closed segments
// into their day directories (ADR-0009 addendum, #173): the updater's
// health check (5 minutes, ADR-0018 §4) is long over, so a version it
// rolls back leaves the archive as the previous version knew it.
const filingAfter = 15 * time.Minute

// runtimeParts are the long-lived components the service starts and stops.
type runtimeParts struct {
	handler http.Handler
	agent   *hiveagent.Agent // cloud command handler and event source
	ingest  *ingest.Ingest   // nil when the video engine is unavailable
	index   *archive.Index   // nil when the video engine is unavailable
	logins  *logins          // how the cameras take their login (#248)
	sweeper *retention.Sweeper
	disk    *diskhealth.Monitor // nil when the video engine is unavailable; the archive disk's health (#155)
	// recording judges whether the hive records (#172); its alarm goes to
	// the cloud on the agent's alarm lane, never through the store.
	recording *recording.Watchdog
	pulse     *pulse.Pulse // whether the loops that keep the hive recording move (#283)
	health    *health.Monitor
	care      *health.Care    // camera care (#163); nil when the video engine is unavailable
	locator   *locate.Locator // nil when the video engine is unavailable
	motion    *motion.Hub     // turns frame sizes and camera events into motion Events
	cameras   *motion.Watcher // nil when the video engine is unavailable; the cameras' own motion events
	objects   *objects.Watch  // object detection (ADR-0025); nil without the video engine or the sidecar
	sources   *source.Sources // what objects looks at; nil with it
	stopping  func() bool     // the hive is shutting down; runMotion sets it for objects
	store     *store.Store
	archive   string
	vault     *archivekey.Vault // the archive key (ADR-0019)
	deps      hiveapp.Deps      // what the API serves; the automatic lock runs over it
	exports   *export.Manager   // nil when the video engine is unavailable
	close     func()
}

// camerasChanged has everything that talks to cameras look at them again.
func (p *runtimeParts) camerasChanged() {
	p.ingest.Notify()
	p.cameras.Notify()
	if p.sources != nil {
		p.sources.Notify()
	}
}

// assemble opens the store, builds the verifier, the video engine, the
// ingest loop and the HTTP API from config and the hive key.
func assemble(ctx context.Context, cfg hiveconfig.Config, paths hiveconfig.Paths, key ed25519.PrivateKey, hiveID string, version string, log *slog.Logger) (*runtimeParts, error) {
	storeKey, err := hiveconfig.StoreKey(key)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(ctx, paths.DB, storeKey)
	if err != nil {
		return nil, err
	}

	keys, err := cloudKeys(cfg, log)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	if pushed, ok := hiveagent.LoadKeys(ctx, st); ok {
		keys = pushed // keys the cloud pushed over the channel win over hive.yaml
	}
	licensing := hiveagent.NewLicensing(nil)
	verifier := auth.NewVerifier(hiveID, keys, auth.WithLicenseValid(licensing.Usable))

	vault := openArchiveKey(paths, log.With("component", "archivekey"))
	parts := &runtimeParts{close: func() { vault.Lock(); _ = st.Close() }, store: st, vault: vault, pulse: pulse.New()} // Lock wipes the key
	closeOpenEvents(ctx, st, log)
	parts.motion = motion.NewHub(st.Events(), motion.Options{Logger: log.With("component", "motion"),
		Observe: parts.observeMotion,
		OnCalm:  func(c motion.Calming) { recordCalm(st, log, c) }}) // #157
	cfg.SegmentMinutes = segmentMinutes(cfg.SegmentMinutes, vault.State())
	parts.logins = newLogins(st.Cameras(), log)
	eng, err := engineUnlessMoving(cfg, paths, log, video.WithFrames(parts.motion.Frame),
		video.WithLeftover(func(int) { recordLeftover(st, log) }), // #233
		video.WithLogins(parts.logins.of))                         // #248
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	autolock := openAutolock(ctx, st, vault, log.With("component", "archivekey")) // #147
	parts.agent = hiveagent.New(hiveagent.Deps{Store: st, Verifier: verifier, License: licensing, Version: version, Logger: log.With("component", "agent"),
		AtHome:       autolock.AtHome, // #157: motion while someone is at home is sent quiet
		Capabilities: parts.capabilities,
		Free:         func() (int64, error) { return retention.FreeSpace(cfg.ArchiveDir) },
		Diag: func(ctx context.Context) (string, []string, error) {
			return diag.Build(ctx, diag.Inputs{Paths: paths, Store: st, Version: version, Free: retention.FreeSpace})
		}})
	parts.agent.Restore(ctx) // stored revocations, then the license: before anything admits a token (#187)
	parts.recording = recording.New(recording.Options{ArchiveDir: cfg.ArchiveDir, MountPoint: archiveMountPoint(cfg.ArchiveDir),
		Stall: stallFor(cfg), Store: st.Probe, Newest: archive.Newest,
		Online: parts.camerasOnline, Engine: parts.engineDown, OnChange: recordingAlarm(parts.agent, st, log), Step: parts.pulse.Part("recording").Step, Logger: log.With("component", "recording")})
	deps := hiveapp.Deps{Store: st, Verifier: verifier, Version: version, Notify: func() {}, Logger: log.With("component", "api"), Location: time.Local, PTZ: ptz.New(),
		Licensed: licensing.Effective, Discovery: hiveapp.ONVIFDiscoverer{},
		Local:   auth.NewLocalSessions(hiveID, time.Now),    // the owner's emergency login (#57), LAN listener only
		Updates: updateControl(paths, journal.DefaultDir()), // update settings and "Update now" (#82)
		Vault:   keyWithEngine{Vault: vault, log: log}, Emit: parts.agent.Emit,
		Autolock: autolock, Motion: parts.motion, Recording: parts.recording.State, Pulse: parts.pulse.State, Capabilities: parts.capabilities}
	if eng != nil {
		deps.Vault = keyWithEngine{Vault: vault, eng: eng, log: log}
		// Segments only get shorter at run time (encryption, ADR-0019), which
		// leaves care's late-segment check more tolerant, never alarmed.
		episodes := newDegradedEpisodes(st.Events(), parts.agent.EmitEvent, log.With("component", "care"))
		parts.care = health.NewCare(health.CareSources{Cameras: st.Cameras(), Segments: st.Segments(), Events: st.Events(), Clock: cameraClock},
			health.CareOptions{Location: time.Local, Segment: time.Duration(cfg.SegmentMinutes) * time.Minute, Logger: log.With("component", "care"),
				OnDegraded: episodes.begin, OnRecovered: episodes.end})
		deps.Care = parts.care
		parts.ingest = ingest.New(st.Cameras(), eng, ingest.Options{Logger: log.With("component", "ingest"), OnStart: parts.care.EngineStarted,
			OnHung: recordHungEngine(st, log), Step: parts.pulse.Part("ingest").Step})
		deps.EngineHangs = parts.ingest.Hangs
		parts.index = archive.NewIndex(st, archive.WithLogger(log.With("component", "archive")), archive.WithOpener(vault.OpenSegment),
			archive.WithRecipient(vault.MustSealTo),
			archive.WithFailed(parts.failedWrite), // parts.disk is made below, before Run
			archive.WithFiling(filingAfter))
		parts.archive = cfg.ArchiveDir
		reader := archive.NewReader(cfg.ArchiveDir, vault.OpenSegment, archive.WithReaderLogger(log.With("component", "archive")))
		deps.Playback, deps.Thumbnails = hiveapp.ArchiveFetch(reader), reader.Thumbnail
		parts.objects = parts.newObjects(eng, licensing.Effective, log.With("component", "objects"))
		deps.Detection = parts.detection
		deps.Exports = export.NewManager(filepath.Join(paths.Data, "exports"), deps.Playback, st.Exports(), export.WithVault(vault),
			export.WithTask(func() func() { return parts.pulse.Task("export") }),
			export.WithKeep(export.Keep{MaxAge: time.Duration(cfg.ExportDays) * 24 * time.Hour, MaxBytes: int64(cfg.ExportMaxGB) << 30}),
			export.WithOnDone(func(j export.Job) {
				details, _ := json.Marshal(map[string]any{"camera": j.Request.Camera, "stream": j.Request.Stream, "start": j.Request.Start, "duration_s": int(j.Request.Duration.Seconds()), "status": j.Status, "bytes": j.Bytes, "error": j.Error})
				if err := st.Actions().Append(context.Background(), store.Action{Actor: j.Request.Owner, Action: "export." + string(j.Status), Target: j.ID, Details: details}); err != nil {
					log.Error("action log", "err", err)
				}
			}))
		if err := deps.Exports.Recover(ctx); err != nil { // jobs cut off by the last stop
			log.Error("export recovery", "err", err)
		}
		parts.exports = deps.Exports
		storageLow := newStorageWatch(ctx, st, parts.agent.EmitEpisode(hiveagent.EventStorageOK), storageHold, log)
		parts.sweeper = retention.New(parts.index, st.Segments(),
			retention.Policy{DefaultDays: cfg.RetentionDays, CameraDays: st.Cameras().RetentionDays, MinFreeBytes: int64(cfg.MinFreeGB) << 30,
				MaxDays: func() int { return licensing.Effective().Int(entitlements.RetentionDaysMax) }},
			storageHooks(retention.Options{ArchiveDir: cfg.ArchiveDir, Logger: log.With("component", "retention"), Exports: deps.Exports,
				OnOwnerDeletion: recordOwnerDeletion(st, log)},
				storageLow, parts.recording.ArchivePresent, func() int64 { return parts.sweeper.Limits().MinFreeBytes >> 30 }, time.Now, log))
		deps.Deletions = parts.sweeper
		parts.disk = diskhealth.New(diskhealth.Options{ArchiveDir: cfg.ArchiveDir, EngineLog: filepath.Join(paths.Data, "engine", "mediamtx.log"),
			// disk.failed stays on the timeline; the cloud hears recording.stopped instead (#172).
			Failing: diskEpisode(st, parts.agent, hiveagent.EventDiskFailing, true, log), Failed: diskEpisode(st, parts.agent, hiveagent.EventDiskFailed, false, log),
			Logger: log.With("component", "diskhealth")})
		// The overview and the owner's retention and floor (#150): hive.yaml and the running sweeper.
		deps.Storage = &hiveapp.StorageControl{Paths: paths, ArchiveDir: cfg.ArchiveDir, Rules: parts.sweeper, ExportMaxBytes: int64(cfg.ExportMaxGB) << 30, Health: parts.disk.Report,
			Strays: parts.index.Strays}
		parts.cameras = motion.NewWatcher(st.Cameras(), parts.motion, motion.WatchOptions{Logger: log.With("component", "motion")})
		deps.Notify = parts.camerasChanged
		deps.Index = parts.index
		deps.Engine = eng
		watched := healthOptions(st, parts.agent, parts.care.Observe, log)
		watched.Step = parts.pulse.Part("health").Step
		parts.health = health.New(st.Cameras(), eng, watched)
		deps.Health = parts.health
		parts.locator = newLocator(st, parts, log)
		deps.Locator = parts.locator
		parts.agent.SetHealth(parts.health)
		parts.agent.SetEngine(eng)
	}
	moving := datamove.Moving(paths.Data)
	if moving {
		parts.pulse.Task("move") // until hive move-data starts the hive again
	}
	deps.Move = &hiveapp.MoveInfo{Paths: paths, ArchiveDir: cfg.ArchiveDir, Moving: moving,
		Supported: asInstalledService(systemdUnit, paths.Data)} // also under hive-updater (#172 review 2)
	parts.handler = hiveapp.NewAPI(deps)
	parts.deps = deps
	return parts, nil
}

// recordCalm writes auto-calm to the action log (#157): the hive calmed a
// camera with the episodes of the last hour, or stepped it back.
func recordCalm(st *store.Store, log *slog.Logger, c motion.Calming) {
	action, details := "motion.calm_ended", map[string]any{"sensitivity": c.Sensitivity.String()}
	if c.Calmed {
		action, details["episodes"] = "motion.calmed", c.Episodes
	}
	raw, _ := json.Marshal(details)
	if err := st.Actions().Append(context.Background(), store.Action{Actor: "hive", Action: action, Target: c.Camera, At: c.At, Details: raw}); err != nil {
		log.Error("action log", "err", err)
	}
}

// recordOwnerDeletion writes to the action log what became of an owner's
// deletion that had to wait (ADR-0016, #281): archive.delete_pending is what
// a sweep removed of it and how many files are "pending" still, 0 once
// nothing is; archive.delete_gave_up is that those "left" stay.
func recordOwnerDeletion(st *store.Store, log *slog.Logger) func(retention.OwnerDeletion) {
	return func(d retention.OwnerDeletion) {
		action, rest := "archive.delete_pending", "pending"
		if d.GaveUp {
			action, rest = "archive.delete_gave_up", "left"
		}
		details := map[string]any{"to": d.To, "segments": d.Segments, "bytes": d.Bytes, rest: d.Pending}
		if !d.From.IsZero() {
			details["from"] = d.From
		}
		raw, _ := json.Marshal(details) // plain values: cannot fail
		if err := st.Actions().Append(context.Background(), store.Action{Actor: "hive", Action: action, Target: d.Camera, Details: raw}); err != nil {
			log.Error("action log", "err", err)
		}
	}
}

// recordLeftover writes to the action log that the hive ended a video engine
// which an earlier hive had left behind (#233): nothing was recorded since.
func recordLeftover(st *store.Store, log *slog.Logger) {
	if err := st.Actions().Append(context.Background(), store.Action{Actor: "hive", Action: "engine.leftover_ended", Target: "archive"}); err != nil {
		log.Error("action log", "err", err)
	}
}

// recordHungEngine writes to the action log that the video engine did not answer (#290) or
// took no camera (#294) and is started again, best effort and off the loop's path: that
// must not wait for the store.
func recordHungEngine(st *store.Store, log *slog.Logger) func(ingest.Hung) {
	return func(h ingest.Hung) {
		action := "engine.hung_restarted"
		if h.Why == ingest.NoCamera {
			action = "engine.refused_restarted"
		}
		raw, _ := json.Marshal(map[string]any{"silent_s": int(h.Silent.Seconds())})
		go func() {
			if err := st.Actions().Append(context.Background(), store.Action{Actor: "hive", Action: action, Target: "archive", At: h.At, Details: raw}); err != nil {
				log.Warn("action log", "action", action, "err", err)
			}
		}()
	}
}

// diskEpisode is disk.failing or disk.failed (#155): an Event on the
// hive's timeline, sent to the cloud when send says so (without the
// evidence's detail lines) and written to the action log when it begins,
// as storage.low is.
func diskEpisode(st *store.Store, agent *hiveagent.Agent, kind string, send bool, log *slog.Logger) *events.Condition {
	return events.NewCondition(st.Events(), "", kind, events.WithLogger(log), events.Observe(func(e store.Event) {
		if send {
			cloud := e
			cloud.Data = diskhealth.ForCloud(e.Data) // the detail lines (paths, log text) stay on the hive
			agent.EmitStart(cloud)
		}
		if !e.End.IsZero() {
			return
		}
		if err := st.Actions().Append(context.Background(), store.Action{Actor: "hive", Action: kind, Target: "archive", Details: e.Data}); err != nil {
			log.Error("action log", "err", err)
		}
	}))
}

// healthOptions wires the health monitor: samples to camera care, camera
// events stored on the timeline and queued for the cloud with their row
// id, retired cameras to the cloud, and at a start the last run's word on
// a camera (offlineTold).
func healthOptions(st *store.Store, agent *hiveagent.Agent, sample func(health.Sample), log *slog.Logger) health.Options {
	return health.Options{
		Logger:      log.With("component", "health"),
		OnSample:    sample,
		OnRetired:   retiredEvent(agent),
		OfflineTold: offlineTold(st, log),
		OnEvent: func(e health.Event) {
			log.Info("camera event", "kind", e.Kind, "camera", e.Camera)
			ev := store.Event{Camera: e.Camera, Kind: e.Kind, At: e.At, Data: e.Data}
			id, err := st.Events().Append(context.Background(), ev)
			if err != nil {
				log.Error("store event", "err", err)
			}
			ev.ID = id // 0 when the write failed: the cloud then keys on camera and time
			agent.EmitEvent(ev)
		},
	}
}

// retiredEvent tells the cloud that a camera disabled or removed while
// offline is no longer watched, so it ends the camera's Outage silently
// (ADR-0021 amendment 2026-12-22): on the plain queue, behind the
// camera.offline it ends, so a reconnect never delivers it first (#184
// review); with the camera id and the reason only, never its name,
// address or credentials.
func retiredEvent(agent *hiveagent.Agent) func(health.Retired) {
	return func(r health.Retired) {
		agent.EmitAt(hiveagent.EventCameraRetired, r.At, map[string]any{"camera": r.Camera, "reason": r.Reason})
	}
}

// offlineTold says whether the last run told the cloud a camera offline
// and never back online: its newest stored camera event is camera.offline
// (#184 review). The health monitor then does not tell it again at the
// start; the cloud's Outage is still open. A store error tells it again.
func offlineTold(st *store.Store, log *slog.Logger) func(string) bool {
	return func(camera string) bool {
		e, ok, err := st.Events().Latest(context.Background(), camera, "camera.online", "camera.offline")
		if err != nil {
			log.Warn("last camera event", "camera", camera, "err", err)
		}
		return ok && e.Kind == "camera.offline"
	}
}

// storageHooks wires the sweeper's verdicts into the storage.low episode
// (storageWatch): a low sweep begins it, an ok sweep counts towards its
// end, the space rule switched off ends it; and the space rule runs only
// while present says the archive is there (#184 review), a sweep that
// finds it away breaking the hold.
func storageHooks(o retention.Options, w *storageWatch, present func() bool, minFreeGB func() int64, now func() time.Time, log *slog.Logger) retention.Options {
	o.OnStorageLow = func(free int64) {
		log.Error("storage low: archive disk below min_free_gb and nothing left to delete", "free_bytes", free)
		w.Low(now(), map[string]any{"free_bytes": free, "min_free_gb": minFreeGB()})
	}
	o.OnStorageOK = func(int64) { w.OK(now()) }
	o.OnSpaceOff = func() { w.Off(now()) }
	o.Present = func() bool {
		if present() {
			return true
		}
		w.Away()
		return false
	}
	return o
}

// storageHold is how long the space target must hold, sweep after sweep,
// before storage.low ends (#184 review). The sweep runs every 5 minutes;
// a disk kept near its floor by other data alternates between low and ok
// as each sweep deletes what was recorded since the last.
const storageHold = 30 * time.Minute

// storageWatch is the hive's storage.low (ADR-0021 amendment 2026-12-22):
// the sweeper's verdicts become one episode whose start and end (storage.ok)
// send tells the cloud. Low begins it; the target met ends it only after it
// held for hold without a low sweep or an away archive between, stamped
// with the first sweep of that run; the space rule switched off ends it at once with the reason
// rule_off. A sweep that found the archive away calls nothing. An episode
// the last run left open is adopted without being sent again, so the first
// sweep continues it or ends it with its id.
type storageWatch struct {
	cond *events.Condition
	hold time.Duration
	send func(store.Event, string)

	mu      sync.Mutex // the Condition's calls run under it, observe included
	okSince time.Time  // the first sweep of the run that met the target; zero: none
	reason  string     // the reason of the end under way
}

func newStorageWatch(ctx context.Context, st *store.Store, send func(store.Event, string), hold time.Duration, log *slog.Logger) *storageWatch {
	w := &storageWatch{hold: hold, send: send}
	w.cond = events.NewCondition(st.Events(), "", hiveagent.EventStorageLow, events.WithLogger(log), events.Observe(w.observe))
	open, ok, err := st.Events().Open(ctx, "", hiveagent.EventStorageLow)
	if err != nil {
		log.Error("open storage.low", "err", err)
	}
	if ok {
		w.cond.Adopt(open)
	}
	return w
}

// observe runs inside the Condition's Begin and End, under w.mu.
func (w *storageWatch) observe(e store.Event) { w.send(e, w.reason) }

// Low is a sweep that could not meet the target: the episode begins or
// goes on.
func (w *storageWatch) Low(at time.Time, data any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.okSince = time.Time{}
	w.cond.Begin(context.Background(), at, data)
}

// OK is a sweep that met the target.
func (w *storageWatch) OK(at time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.okSince.IsZero() {
		w.okSince = at
	}
	if at.Sub(w.okSince) >= w.hold {
		w.cond.End(context.Background(), w.okSince)
	}
}

// Away is a sweep that found the archive away: it judged nothing, and the
// target must hold afresh once the archive is back (#184 review 2).
func (w *storageWatch) Away() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.okSince = time.Time{}
}

// Off is a sweep with the space rule switched off: the owner's act ends
// the episode, without a judgement of the disk.
func (w *storageWatch) Off(at time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.okSince, w.reason = time.Time{}, hiveagent.ReasonRuleOff
	w.cond.End(context.Background(), at)
	w.reason = ""
}

// stallFor is how long no segment may start while a camera is online
// before the hive counts as not recording (#172): recording_stall_minutes
// plus a segment's length, since a segment starts only when the last ends.
func stallFor(cfg hiveconfig.Config) time.Duration {
	if cfg.RecordingStallMinutes == 0 {
		return 0
	}
	return time.Duration(cfg.RecordingStallMinutes+cfg.SegmentMinutes) * time.Minute
}

// failedWrite is a failed write of the index or the sealer: evidence for
// the disk's health (#155) and for the recording state (#172).
func (p *runtimeParts) failedWrite(err error) {
	if p.disk != nil {
		p.disk.RecordWrite(err)
	}
	p.recording.Observe(err)
}

// camerasOnline counts the enabled cameras online now; 0 without a video
// engine.
func (p *runtimeParts) camerasOnline() int {
	if p.health == nil {
		return 0
	}
	n := 0
	for _, c := range p.health.All() {
		if c.Enabled && c.Online {
			n++
		}
	}
	return n
}

// engineDown is why no video engine runs, for the recording state (#233); nil
// for a hive that has none to run: without the program, or while its data moves.
func (p *runtimeParts) engineDown() error {
	if p.ingest == nil {
		return nil
	}
	return p.ingest.Down()
}

// recordingAlarm tells the cloud each change of the recording state
// (#172): recording.stopped with its reason at the episode's start and
// recording.resumed with the start of the episode it ends, both on the
// agent's alarm lane until acknowledged. A start that finds the hive
// recording sends recording.resumed once on the plain queue, so an
// episode a restart cut off ends in the cloud; it is never resent. The
// action log gets the changes, best effort and off the watchdog's path:
// the store may be what broke. Only the watchdog's check calls it.
func recordingAlarm(agent *hiveagent.Agent, st *store.Store, log *slog.Logger) func(recording.State) {
	var stopped time.Time // the open episode's start; zero: none
	return func(s recording.State) {
		action, details := hiveagent.EventRecordingResumed, map[string]any{}
		switch {
		case s.Recording() && stopped.IsZero():
			agent.Emit(action, details) // the start's judgement: nothing happened here
			return
		case s.Recording():
			details["stopped_at"] = stopped
			stopped = time.Time{}
			agent.EmitAlarm(action, s.Since, details)
		default:
			stopped, action = s.Since, hiveagent.EventRecordingStopped
			agent.EmitAlarm(action, s.Since, map[string]any{"reason": s.Reason})
			details["reason"], details["detail"] = s.Reason, s.Detail
		}
		go func() {
			raw, _ := json.Marshal(details)
			if err := st.Actions().Append(context.Background(), store.Action{Actor: "hive", Action: action, Target: "archive", Details: raw}); err != nil {
				log.Warn("action log", "action", action, "err", err)
			}
		}()
	}
}

// closeOpenEvents ends the lasting Events a crash left open (ADR-0020): the
// conditions are measured afresh and begin again if they still hold. An
// open storage.low stays open: its Condition adopts it (newStorageWatch).
func closeOpenEvents(ctx context.Context, st *store.Store, log *slog.Logger) {
	if n, err := st.Events().CloseOpen(ctx, hiveagent.EventStorageLow); err != nil {
		log.Error("close open events", "err", err)
	} else if n > 0 {
		log.Info("closed events left open by the last run", "count", n)
	}
}

// cloudKeys parses the configured verification keys; none is allowed (the
// hive is not claimed yet) but means every API request is rejected.
func cloudKeys(cfg hiveconfig.Config, log *slog.Logger) (auth.Keys, error) {
	if len(cfg.CloudPublicKeys) == 0 {
		log.Warn("no cloud_public_keys configured; every API request will be rejected until the hive is claimed")
		return nil, nil
	}
	raw, err := json.Marshal(cfg.CloudPublicKeys)
	if err != nil {
		return nil, err
	}
	var keys auth.Keys
	if err := keys.UnmarshalJSON(raw); err != nil {
		return nil, fmt.Errorf("cloud_public_keys: %w", err)
	}
	return keys, nil
}

// engineUnlessMoving is newEngine, or none while hive move-data copies
// the archive (#155): the hive answers, but does not record.
func engineUnlessMoving(cfg hiveconfig.Config, paths hiveconfig.Paths, log *slog.Logger, opts ...video.Option) (*video.MediaMTX, error) {
	if datamove.Moving(paths.Data) {
		log.Warn("the data is being moved to a new disk (hive move-data): recording is off until the move ends or is cancelled")
		return nil, nil
	}
	return newEngine(cfg, paths, log, opts...)
}

// newEngine builds the MediaMTX engine, or returns nil (and logs) when the
// binary is missing so the API still runs.
func newEngine(cfg hiveconfig.Config, paths hiveconfig.Paths, log *slog.Logger, opts ...video.Option) (*video.MediaMTX, error) {
	c := engineConfig(cfg, paths)
	c.Binary = mediamtxBinary()
	eng, err := video.NewMediaMTX(c, append([]video.Option{video.WithLogger(log.With("component", "video"))}, opts...)...)
	if errors.Is(err, video.ErrMissingTool) {
		log.Error("video engine unavailable: mediamtx binary not found; cameras will not record", "err", err)
		return nil, nil
	}
	return eng, err
}

// engineConfig is what the engine takes from hive.yaml, its ports (#61)
// included.
func engineConfig(cfg hiveconfig.Config, paths hiveconfig.Paths) video.MediaMTXConfig {
	ice := make([]video.ICEServer, 0, len(cfg.ICEServers))
	for _, u := range cfg.ICEServers {
		ice = append(ice, video.ICEServer{URL: u})
	}
	return video.MediaMTXConfig{
		ArchiveDir: cfg.ArchiveDir, SegmentDuration: time.Duration(cfg.SegmentMinutes) * time.Minute,
		WorkDir: filepath.Join(paths.Data, "engine"), ICEServers: ice,
		APIPort: cfg.EngineAPIPort, WebRTCPort: cfg.EngineWebRTCPort, WebRTCUDPPort: cfg.EngineWebRTCUDPPort,
	}
}

// mediamtxBinary prefers the mediamtx shipped next to the hive executable
// (release layout) and falls back to PATH (development). Empty lets the
// engine search PATH itself.
func mediamtxBinary() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return mediamtxNextTo(exe)
}

// mediamtxNextTo returns the engine beside the real hive executable: archives
// unpack both into one folder, deb and rpm install both in /usr/lib/camhive
// and link /usr/bin/hive there (#62). Empty when there is none.
func mediamtxNextTo(exe string) string {
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return ""
	}
	name := "mediamtx"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	candidate := filepath.Join(filepath.Dir(real), name)
	if _, err := os.Stat(candidate); err != nil {
		return ""
	}
	return candidate
}

// newLocator finds cameras again after an address change (ADR-0017) and
// reports what it did as Events, in the action log and to the cloud.
func newLocator(st *store.Store, parts *runtimeParts, log *slog.Logger) *locate.Locator {
	report := func(kind string, cam camera.ID, data map[string]any) {
		raw, _ := json.Marshal(data)
		if _, err := st.Events().Append(context.Background(), store.Event{Camera: string(cam), Kind: kind, At: time.Now().UTC(), Data: raw}); err != nil {
			log.Error("store event", "err", err)
		}
		if err := st.Actions().Append(context.Background(), store.Action{Actor: "hive", Action: kind, Target: string(cam), Details: raw}); err != nil {
			log.Error("action log", "err", err)
		}
		parts.agent.Emit(kind, map[string]any{"camera": cam, "data": data})
	}
	health := func(id camera.ID) (bool, time.Time) {
		h := parts.health.Camera(string(id))
		return h.Online, h.Streams[string(camera.Main)].Since
	}
	return locate.New(st.Cameras(), locate.System{}, locate.Credentials{}, health, locate.Options{
		Logger: log.With("component", "locate"),
		OnMoved: func(old, moved camera.Camera) {
			report("camera.address_changed", moved.ID, map[string]any{"old": old.Host(), "new": moved.Host()})
			parts.camerasChanged()
		},
		OnConflict: func(c camera.Camera, fields []string) {
			report("camera.identity_changed", c.ID, map[string]any{"host": c.Host(), "fields": fields})
		},
	})
}
