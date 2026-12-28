package update_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/camhive/hive/internal/update"
)

// TestMain lets the test binary act as a fake hive child: with
// UPDATE_TEST_CHILD set it waits for SIGTERM and exits 0 (or ignores it).
func TestMain(m *testing.M) {
	switch os.Getenv("UPDATE_TEST_CHILD") {
	case "graceful":
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGTERM)
		fmt.Println("ready")
		<-c
		os.Exit(0)
	case "env":
		fmt.Println("launched=" + os.Getenv(update.LaunchedEnv))
		os.Exit(0)
	case "stubborn":
		signal.Ignore(syscall.SIGTERM)
		fmt.Println("ready")
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestExecRunnerStopsTheHiveGentlyThenFirmly(t *testing.T) {
	exe, _ := os.Executable()
	for _, mode := range []string{"graceful", "stubborn"} {
		t.Setenv("UPDATE_TEST_CHILD", mode)
		ready := &readyWriter{ch: make(chan struct{})}
		grace := 5 * time.Second // a race-detector child sleeps a second before it exits
		if mode == "stubborn" {
			grace = 200 * time.Millisecond
		}
		r := update.ExecRunner{Args: []string{"-test.run=^$"}, Grace: grace, Stdout: ready}
		p, err := r.Start(context.Background(), update.Version{}, exe)
		if err != nil {
			t.Fatal(err)
		}
		select { // its signal handling is in place
		case <-ready.ch:
		case <-time.After(10 * time.Second):
			t.Fatal("child never got ready")
		}
		start := time.Now()
		_ = p.Stop()
		err = p.Wait()
		if mode == "graceful" && err != nil {
			t.Fatalf("graceful child: %v", err)
		}
		if mode == "stubborn" && (err == nil || time.Since(start) > 5*time.Second) {
			t.Fatalf("stubborn child: %v after %v", err, time.Since(start))
		}
	}
}

// The updater tells the hive it started whether it updates it (#82): the
// hive's status depends on it.
func TestExecRunnerTellsTheHiveWhoLaunchedIt(t *testing.T) {
	exe, _ := os.Executable()
	t.Setenv("UPDATE_TEST_CHILD", "env")
	var out strings.Builder
	r := update.ExecRunner{Args: []string{"-test.run=^$"}, Stdout: &out, Env: []string{update.LaunchedEnv + "=no_root"}}
	p, err := r.Start(context.Background(), update.Version{}, exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Wait(); err != nil || !strings.Contains(out.String(), "launched=no_root") {
		t.Fatalf("child saw %q (%v)", out.String(), err)
	}
}

// readyWriter closes ch when the child prints "ready".
type readyWriter struct {
	once sync.Once
	ch   chan struct{}
}

func (w *readyWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "ready") {
		w.once.Do(func() { close(w.ch) })
	}
	return len(p), nil
}

func TestHTTPHealthReadsVersionAndRecording(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok","version":"0.1.5","recording":3}`))
	}))
	defer srv.Close()
	h, err := update.HTTPHealth(srv.URL, nil)(context.Background())
	if err != nil || h.Version.String() != "0.1.5" || h.Recording != 3 {
		t.Fatalf("health = %+v, %v", h, err)
	}
	// The hive prints its version with build details, as `hive --version` does.
	real := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok","version":"0.1.90 (abc1234, 2026-11-13)","recording":0}`))
	}))
	defer real.Close()
	if h, err := update.HTTPHealth(real.URL, nil)(context.Background()); err != nil || h.Version.String() != "0.1.90" {
		t.Fatalf("hive's own format: %+v, %v", h, err)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }))
	defer bad.Close()
	if _, err := update.HTTPHealth(bad.URL, nil)(context.Background()); err == nil {
		t.Fatal("503 counted as healthy")
	}
	if _, err := update.HTTPHealth("http://127.0.0.1:1", nil)(context.Background()); err == nil {
		t.Fatal("no answer counted as healthy")
	}
}

// #283: silence, an answer that is none, and a hive that cannot say are three
// different things.
func TestHTTPPulseReadsWhatTheHiveSaysOfItself(t *testing.T) {
	ask := func(code int, body string) (update.Pulse, error) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/livez" {
				t.Errorf("asked %s", r.URL.Path)
			}
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
		}))
		defer srv.Close()
		return update.HTTPPulse(srv.URL, nil)(t.Context())
	}
	if p, err := ask(200, `{"stalled":"health","stalled_s":301,"busy":["move"],"later":1}`); err != nil || p.Stalled != "health" || p.Seconds != 301 || len(p.Busy) != 1 || p.Busy[0] != "move" {
		t.Fatalf("stalled: %+v, %v", p, err)
	}
	if p, err := ask(200, `{}`); err != nil || p.Stalled != "" || p.Busy != nil {
		t.Fatalf("moving: %+v, %v", p, err)
	}
	if _, err := ask(404, `{"error":"not_found"}`); !errors.Is(err, update.ErrNoPulse) {
		t.Fatalf("a hive without /livez: %v", err)
	}
	for code, body := range map[int]string{503: `{}`, 200: `<html>`} {
		if _, err := ask(code, body); err == nil || errors.Is(err, update.ErrNoPulse) {
			t.Fatalf("%d %s: %v", code, body, err)
		}
	}
	if _, err := update.HTTPPulse("http://127.0.0.1:1", nil)(t.Context()); err == nil || errors.Is(err, update.ErrNoPulse) {
		t.Fatalf("silence: %v", err)
	}
}

// The hive and the updater are of different versions in every update
// (ADR-0018, amendment 2026-12-26): a list that is missing (up to v0.1.13) is
// not an empty one, and what a later hive adds is no error.
func TestHTTPHealthReadsTheCamerasOfAnyHive(t *testing.T) {
	for body, want := range map[string]struct {
		cams  string
		none  bool
		rules string
	}{
		`"recording":2`:                {none: true},
		`"recording":0,"cameras":[]`:   {cams: "[]"},
		`"recording":0,"cameras":null`: {none: true},
		`"recording":1,"cameras":[{"id":"cam_a","state":"recording"},{"id":"cam_b","state":"refused","reason":"redirect","later":{"x":1}}],"later":[1]`: {
			cams: "[{cam_a recording  } {cam_b refused redirect }]"},
		`"recording":0,"refusal_rules":["redirect"],"cameras":[{"id":"cam_b","state":"refused","reason":"redirect","rule":"redirect-2"}]`: {
			cams: "[{cam_b refused redirect redirect-2}]", rules: "redirect"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"status":"ok","version":"0.1.14 (abc1234, 2026-12-26)",` + body + `}`))
		}))
		h, err := update.HTTPHealth(srv.URL, nil)(context.Background())
		srv.Close()
		if err != nil || (h.Cameras == nil) != want.none || !want.none && fmt.Sprint(h.Cameras) != want.cams || strings.Join(h.Rules, " ") != want.rules || (h.Rules == nil) != (want.rules == "") {
			t.Errorf("%s: %#v, %v", body, h, err)
		}
	}
}

// While its data disk is missing a hive answers for the version alone
// (cmd/hive/waiting.go). One that records and has lost its archive's disk still
// lists its cameras. What does not decode is no answer.
func TestHTTPHealthTellsAWaitingHiveAndABrokenAnswer(t *testing.T) {
	const missing = `"recording":0,"not_recording":{"reason":"disk_not_mounted"}`
	for body, want := range map[string]struct{ waits, fails bool }{
		missing:                   {waits: true},
		missing + `,"cameras":[]`: {},
		`"recording":0,"not_recording":{"reason":"database"}`: {},
		`"recording":1`: {},
		`"recording":1,"refusal_rules":"redirect"`:                     {fails: true},
		`"recording":1,"cameras":[` + strings.Repeat(" ", 1<<16) + `]`: {fails: true},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"status":"ok","version":"0.1.14",` + body + `}`))
		}))
		h, err := update.HTTPHealth(srv.URL, nil)(context.Background())
		srv.Close()
		if h.WaitsForDisk != want.waits || (err != nil) != want.fails {
			t.Errorf("%.80s: waits %v, %v", body, h.WaitsForDisk, err)
		}
	}
}

func TestSourceChannelFetchesWhatItOffered(t *testing.T) {
	ctx := context.Background()
	r := newRepo(t)
	r.release(t, "linux_arm64", "0.1.5", tarGz(t, "v5"), nil)
	c := &update.SourceChannel{Source: r.source(t), Platform: "linux_arm64"}
	if err := c.Fetch(ctx, t.TempDir()); err == nil {
		t.Fatal("fetched before anything was offered")
	}
	target, err := c.Check(ctx)
	if err != nil || target.Version.String() != "0.1.5" {
		t.Fatalf("check = %+v, %v", target, err)
	}
	if err := c.Fetch(ctx, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if update.Platform() == "" {
		t.Fatal("no platform")
	}
}
