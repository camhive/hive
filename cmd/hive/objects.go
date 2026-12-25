package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/camhive/hive/internal/capability"
	"github.com/camhive/hive/internal/detect"
	"github.com/camhive/hive/internal/detect/confine"
	"github.com/camhive/hive/internal/detect/source"
	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/entitlements"
	"github.com/camhive/hive/internal/objects"
	"github.com/camhive/hive/internal/store"
	"github.com/camhive/hive/internal/version"
	"github.com/camhive/hive/internal/video"
)

// detectDirEnv names the directory of the sidecar and its model for
// development, instead of the one of the hive's executable. The tests of the
// built sidecar read it too.
const detectDirEnv = "CAMHIVE_DETECT_DIR"

// What `hive install` and `hive uninstall` do for the detector (ADR-0025,
// decision 7); tests replace them.
var (
	makeDetectorUser     = confine.CreateUser
	removeDetectorCopies = confine.RemoveCopies
)

// detectorFiles are the Object detector's sidecar and its model (ADR-0025).
type detectorFiles struct {
	binary string
	model  string // the path without .param and .bin
	// box is where a hive that is root runs them: as the dedicated user, from
	// checked copies. nil for any other hive, which runs them as they are.
	box *confine.Box
}

// inBox makes the box for a hive that is root. Its error is os.ErrNotExist
// where the version's manifest does not list the files.
func (f detectorFiles) inBox(euid int, log *slog.Logger) (detectorFiles, error) {
	if euid != 0 {
		return f, nil
	}
	dir, model := filepath.Split(f.model)
	box, err := confine.New(version.Current().Version, filepath.Clean(dir), []string{filepath.Base(f.binary), model + ".param", model + ".bin"}, log)
	f.box = box
	return f, err
}

// start starts a detector for the files.
func (f detectorFiles) start(cfg detect.Config) (objects.Detector, error) {
	cfg.Binary, cfg.Model = f.binary, f.model
	if f.box != nil {
		var err error
		if cfg, err = f.box.Configure(cfg); err != nil {
			return nil, err
		}
	}
	d, err := detect.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("object detector %s: %w", cfg.Binary, err)
	}
	return d, nil
}

// findDetector looks for the sidecar and its model beside the real hive
// executable, where the bundle has them like the engine (mediamtxNextTo), or
// only in override when that is set.
func findDetector(exe, override string) (detectorFiles, error) {
	dir := override
	if dir == "" {
		real, err := filepath.EvalSymlinks(exe)
		if err != nil {
			return detectorFiles{}, err
		}
		dir = filepath.Dir(real)
	}
	f := detectorFiles{binary: filepath.Join(dir, "camhive-detect"), model: filepath.Join(dir, "nanodet_plus_m_320.ncnn")}
	if runtime.GOOS == "windows" {
		f.binary += ".exe"
	}
	for _, path := range []string{f.binary, f.model + ".param", f.model + ".bin"} {
		if _, err := os.Stat(path); err != nil {
			return detectorFiles{}, err
		}
	}
	return f, nil
}

// newObjects is object detection for a hive that has the sidecar, or nil,
// said once in the log.
func (p *runtimeParts) newObjects(eng *video.MediaMTX, licensed func() entitlements.Set, log *slog.Logger) *objects.Watch {
	exe, err := os.Executable()
	if err != nil {
		log.Warn("no object detector: where is this program?", "err", err)
		return nil
	}
	files, err := findDetector(exe, os.Getenv(detectDirEnv))
	if err == nil {
		files, err = files.inBox(os.Geteuid(), log)
	}
	if err != nil {
		log.Info("no object detector: events are motion only", "err", err)
		return nil
	}
	w := objects.New(p.objectOptions(licensed, files, log))
	p.sources = source.New(source.Options{
		Cameras: p.logins,
		Keyframes: func(id string) (source.Ring, camera.Stream, bool) {
			ring, stream, ok := eng.Keyframes(video.CameraID(id))
			return ring, camera.Stream(stream), ok
		},
		Runs: w.Runs, Decodes: w.Decodes, Logger: log,
	})
	return w
}

// objectOptions is what object detection works with in this hive; licensed is
// the licence in force.
func (p *runtimeParts) objectOptions(licensed func() entitlements.Set, files detectorFiles, log *slog.Logger) objects.Options {
	return objects.Options{
		Events: p.store.Events(),
		Source: func(camera string) (source.Source, bool) { return p.sources.Of(camera) },
		Thumbnail: func(ctx context.Context, camera, stream string, at time.Time, event int64, jpeg []byte) error {
			return p.index.PutThumbnail(ctx, p.archive, camera, stream, at, event, jpeg)
		},
		Allowed: func() bool { return licensed().AtLeast(entitlements.AnalyticsLevel, "persons") },
		Start: func(cfg detect.Config) (objects.Detector, error) {
			cfg.Logger = log
			return files.start(cfg)
		},
		Person: p.agent.PromptPerson,
		Unwatched: func(motion store.Event) {
			// Not on the way down: every restart and update would tell of a
			// motion that nobody checked. The next start of motion is judged afresh.
			if !p.stopping() {
				p.agent.PromptStart(motion, false)
			}
		},
		Logger: log,
	}
}

// observeMotion takes the motion hub's episodes: their starts go to the cloud
// while fresh (ADR-0021), with whether the detector looks at them, and it does.
func (p *runtimeParts) observeMotion(e store.Event) {
	watched := p.objects != nil && p.objects.Watches(e.Camera)
	p.agent.PromptStart(e, watched)
	if p.objects != nil {
		p.objects.Observe(e, watched)
	}
}

// detection is what the camera page says of the detector's source for the
// Camera; nil on a hive that has shown no detector yet.
func (p *runtimeParts) detection(camera string) *source.View {
	if p.sources == nil || !p.objects.Ready() {
		return nil
	}
	return p.sources.View(camera)
}

// capabilities is what this hive can do now (ADR-0022), the one answer for
// its API and its heartbeat.
func (p *runtimeParts) capabilities() []string {
	return capability.Names(func(name string) bool {
		return name == capability.AnalyticsObjects && p.objects != nil && p.objects.Ready()
	})
}
