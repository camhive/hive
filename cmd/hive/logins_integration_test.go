package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/camhive/hive/internal/camsim"
	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/ingest"
	"github.com/camhive/hive/internal/pull"
	"github.com/camhive/hive/internal/store"
	"github.com/camhive/hive/internal/testports"
	"github.com/camhive/hive/internal/video"
)

// ADR-0017, decision 10, end to end (#248): a simulated camera takes the login
// with Digest; the hive restarts, and at the same address there is now one that
// offers Basic alone. It gets no login, until the owner enters it again; then
// it is recorded, and its login is said to travel in clear.
func TestACameraThatWantsBasicAfterDigestIsRefusedAfterARestart(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	ports := testports.Get(t, 5)
	dir := t.TempDir()
	start := func(basic bool) (stop func()) {
		t.Helper()
		sim, err := camsim.New(camsim.Config{
			Host: "127.0.0.1", RTSPPort: ports[0], APIPort: ports[1], ONVIFPort: ports[2],
			Cameras:  []camsim.Camera{{Name: "front", Codec: camsim.H264, FPS: 10, Main: camsim.Resolution{Width: 320, Height: 180}}},
			Username: "admin", Password: "secret", RTSPLogin: true, RTSPBasic: basic, WorkDir: t.TempDir(),
		})
		if errors.Is(err, camsim.ErrMissingTool) {
			t.Skipf("skipping: %v", err)
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sim.Stop)
		if err := sim.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		return sim.Stop
	}
	// hive runs what records of a hive on the same data until stop.
	hive := func() (cams *store.Cameras, changed func(), status func(want string, s video.Stream, ok func(video.Status) bool), stop func()) {
		t.Helper()
		st, err := store.Open(t.Context(), filepath.Join(dir, "hive.db"), make([]byte, 32))
		if err != nil {
			t.Fatal(err)
		}
		cams = st.Cameras()
		eng, err := video.NewMediaMTX(video.MediaMTXConfig{Host: "127.0.0.1", APIPort: ports[3], WebRTCPort: ports[4], ArchiveDir: filepath.Join(dir, "archive"), WorkDir: filepath.Join(dir, "engine")},
			video.WithLogger(log), video.WithLogins(newLogins(cams, log).of))
		if errors.Is(err, video.ErrMissingTool) {
			t.Skipf("skipping: %v", err)
		}
		if err != nil {
			t.Fatal(err)
		}
		in := ingest.New(cams, eng, ingest.Options{Logger: log})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); in.Run(ctx) }()
		stopped := false
		stop = func() {
			if !stopped {
				stopped = true
				cancel()
				<-done
				_ = st.Close()
			}
		}
		t.Cleanup(stop)
		status = func(want string, s video.Stream, ok func(video.Status) bool) {
			t.Helper()
			var st video.Status
			var err error
			for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
				list, _ := cams.List(ctx)
				if st, err = eng.Status(ctx, video.CameraID(list[0].ID), s); err == nil && ok(st) {
					return
				}
			}
			t.Fatalf("%s, %s: %+v (%+v), %v", want, s, st, st.Failure, err)
		}
		return cams, in.Notify, status, stop
	}

	stopCamera := start(false)
	cams, changed, status, stopHive := hive()
	c, err := camera.New(camera.Spec{Name: "Front", Source: camera.Source{Kind: camera.SourceRTSP, Address: fmt.Sprintf("rtsp://127.0.0.1:%d/front/main", ports[0])},
		Streams:     map[camera.Stream]camera.StreamSpec{camera.Sub: {URL: fmt.Sprintf("rtsp://127.0.0.1:%d/front/sub", ports[0])}},
		Credentials: camera.Credentials{Username: "admin", Password: "secret"}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := cams.Put(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	changed()
	status("video with Digest", video.Main, func(s video.Status) bool { return s.Ready && !s.LoginInClear })
	stopHive()
	stopCamera()

	start(true)
	cams, changed, status, _ = hive()
	for _, stream := range []video.Stream{video.Main, video.Sub} { // they share what the camera has shown
		status("no login for Basic", stream, func(s video.Status) bool {
			return !s.Ready && s.Failure != nil && s.Failure.Reason == pull.LoginDowngrade
		})
	}
	known, err := cams.Get(t.Context(), c.ID)
	if err != nil || !known.DigestLogin {
		t.Fatalf("remembered %v, %v", known.DigestLogin, err)
	}

	again, err := known.Update(camera.Patch{Credentials: &known.Credentials}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := cams.Put(t.Context(), again); err != nil {
		t.Fatal(err)
	}
	changed()
	status("video with Basic, once the owner entered the login again", video.Main, func(s video.Status) bool { return s.Ready && s.LoginInClear })
}

// A camera that the store does not know, or cannot tell of, gets no Basic.
func TestLoginsOfAnUnknownCameraIsAnError(t *testing.T) {
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := newLogins(st.Cameras(), slog.New(slog.DiscardHandler)).of("cam_gone"); err == nil {
		t.Fatal("no error")
	}
}

// The store takes no more writes, as on a full disk. What the camera has shown
// holds all the same while the hive runs, for its pictures too, until the
// owner enters the login again; and it is stored as soon as that works.
func TestADigestLoginThatCannotBeStoredHoldsWhileTheHiveRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hive.db")
	st, err := store.Open(t.Context(), path, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	do := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exec := func(q string) { t.Helper(); _, err := db.ExecContext(t.Context(), q); do(err) }
	c, err := camera.New(camera.Spec{Name: "Front", Source: camera.Source{Kind: camera.SourceRTSP, Address: "rtsp://10.0.0.9/x"},
		Credentials: camera.Credentials{Username: "admin", Password: "secret"}}, time.Now())
	do(err)
	do(st.Cameras().Put(t.Context(), c))
	l := newLogins(st.Cameras(), slog.New(slog.DiscardHandler))
	want := func(when string, digest, stored bool) {
		t.Helper()
		session, err := l.of(video.CameraID(c.ID))
		do(err)
		snapshots, err := l.Get(t.Context(), c.ID)
		do(err)
		inStore, err := st.Cameras().Get(t.Context(), c.ID)
		do(err)
		if session.Digest != digest || snapshots.DigestLogin != digest || inStore.DigestLogin != stored {
			t.Fatalf("%s: a session has Digest %v, snapshots %v, the store %v; want %v, %v, %v", when, session.Digest, snapshots.DigestLogin, inStore.DigestLogin, digest, digest, stored)
		}
	}
	took := func() { t.Helper(); session, err := l.of(video.CameraID(c.ID)); do(err); session.Remember() }
	enter := func() {
		t.Helper()
		known, err := st.Cameras().Get(t.Context(), c.ID)
		do(err)
		do(st.Cameras().Put(t.Context(), known.ForgetDigest()))
	}

	want("new", false, false)
	exec(`CREATE TRIGGER full BEFORE UPDATE OF digest_epoch ON camera BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	took()
	want("not stored", true, false)
	enter()
	want("the owner entered the login again", false, false)
	late, err := l.of(video.CameraID(c.ID)) // a session with the login that the owner replaces next
	do(err)
	enter()
	took()
	late.Remember()
	want("not stored again", true, false)
	exec(`DROP TRIGGER full`)
	want("the disk has room", true, true)
}
