package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/archivekey"
	"github.com/camhive/hive/internal/export"
	"github.com/camhive/hive/internal/hiveagent"
	"github.com/camhive/hive/internal/hiveapp"
	"github.com/camhive/hive/internal/ingest"
	"github.com/camhive/hive/internal/protocol"
	"github.com/camhive/hive/internal/pulse"
	"github.com/camhive/hive/internal/store"
	"github.com/camhive/hive/internal/update/journal"
)

// An export is a long task while it is written, and not after it.
func TestAnExportIsALongTask(t *testing.T) {
	st := testStore(t)
	p := pulse.New()
	r, w := io.Pipe()
	done := make(chan struct{})
	m := export.NewManager(t.TempDir(), func(context.Context, export.Request) (io.ReadCloser, error) { return r, nil }, st.Exports(),
		export.WithTask(func() func() { return p.Task("export") }), export.WithOnDone(func(export.Job) { close(done) }))
	if _, err := m.Start(t.Context(), export.Request{Camera: "cam_a", Stream: "main", Start: time.Now(), Duration: time.Minute, Owner: "acc"}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("footage")); err != nil { // it reads: it runs
		t.Fatal(err)
	}
	if s := p.State(); !slices.Equal(s.Busy, []string{"export"}) {
		t.Fatalf("running: %+v", s)
	}
	_ = w.Close()
	<-done
	if s := p.State(); s.Busy != nil {
		t.Fatalf("done: %+v", s)
	}
}

// So is a sealing pass.
func TestSealingIsALongTask(t *testing.T) {
	st := testStore(t)
	vault := archivekey.New(t.TempDir())
	if err := vault.Enable(testPassphrase); err != nil {
		t.Fatal(err)
	}
	idx := archive.NewIndex(st, archive.WithOpener(vault.OpenSegment))
	exports := export.NewManager(t.TempDir(), nil, st.Exports(), export.WithVault(vault))
	_ = st.Close() // a pass fails, and says so while it runs
	p := pulse.New()
	ctx, cancel := context.WithCancel(t.Context())
	var during pulse.State
	sealLoop(ctx, p.Task, vault, idx, t.TempDir(), exports, func(error) { during = p.State(); cancel() }, slog.New(slog.DiscardHandler))
	if !slices.Equal(during.Busy, []string{"seal"}) || p.State().Busy != nil {
		t.Fatalf("during %+v, after %+v", during, p.State())
	}
}

func testStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// ADR-0018, amendment 2026-12-27, point 8: the owner reads in the action log
// what the watchdog did, the cloud does not hear of it.
func TestTheWatchdogsReportsStayOnTheHive(t *testing.T) {
	dir := t.TempDir()
	for _, kind := range []string{"watchdog.restarted", "watchdog.gave_up", "update.applied"} {
		if err := journal.Append(dir, kind, map[string]any{"version": "0.1.14"}); err != nil {
			t.Fatal(err)
		}
	}
	st := testStore(t)
	agent := hiveagent.New(hiveagent.Deps{Version: "0.1.14"})
	sent := make(chan string, 3)
	go agent.Run(t.Context(), func(_ context.Context, e protocol.Event) error {
		if e.Name != hiveagent.EventHeartbeat {
			sent <- e.Name
		}
		return nil
	}, time.Hour)
	go reportUpdates(t.Context(), dir, st, agent, slog.New(slog.DiscardHandler))
	if first := <-sent; first != "update.applied" { // the last of the three
		t.Fatalf("the cloud heard of %s", first)
	}
	log, err := st.Actions().Recent(t.Context(), 3)
	if err != nil || len(log) != 3 || log[1].Action != "watchdog.gave_up" || log[2].Action != "watchdog.restarted" || log[2].Actor != "updater" {
		t.Fatalf("action log = %+v, %v", log, err)
	}
}

func TestStatusSaysThatTheHiveWasRestarted(t *testing.T) {
	at := time.Date(2026, 12, 27, 3, 12, 0, 0, time.Local)
	for want, r := range map[string]hiveapp.WatchdogRestart{
		"restarted by hive-updater " + at.Format("2006-01-02 15:04 -07:00") + ": the hive had not answered for 2m10s\n":              {At: at, Why: "no_answer", Seconds: 130},
		"restarted by hive-updater " + at.Format("2006-01-02 15:04 -07:00") + ": a part of the hive (health) stood still for 7m0s\n": {At: at, Why: "stalled", Part: "health", Seconds: 420},
	} {
		var out bytes.Buffer
		printUpdates(&out, hiveapp.UpdateReports{LastRestart: &r})
		if out.String() != want {
			t.Errorf("printed %q, want %q", out.String(), want)
		}
	}
	var out bytes.Buffer
	printUpdates(&out, hiveapp.UpdateReports{LastRestart: &hiveapp.WatchdogRestart{At: at, Why: "no_answer", Seconds: 130, GaveUp: true}})
	if want := "hive-updater stopped restarting it for a while: it had hung again after three restarts in an hour\n"; !bytes.HasSuffix(out.Bytes(), []byte(want)) {
		t.Errorf("printed %q", out.String())
	}
	raw, _ := json.Marshal(hiveapp.UpdateReports{})
	if string(raw) != "{}" {
		t.Errorf("no restart: %s", raw)
	}
}

// #290: `hive status` tells of an engine that hung, and of one that does now.
func TestStatusSaysThatTheVideoEngineHung(t *testing.T) {
	at := time.Date(2026, 12, 27, 3, 12, 0, 0, time.Local)
	last := hiveapp.EngineRestart{At: at, Why: ingest.NoAnswer, Silent: 62}
	refused := hiveapp.EngineRestart{At: at, Why: ingest.NoCamera, Silent: 300}
	restarted := "video engine restarted by the hive " + at.Format("2006-01-02 15:04 -07:00") + ": it had not answered for 1m2s"
	for want, e := range map[string]hiveapp.EngineHangs{
		restarted + "\n": {Restarts: 1, Last: last},
		restarted + "; 2 times in the last hour\n":                                                  {Restarts: 2, Last: last},
		"the video engine has not answered for 5m0s\n" + restarted + "; 3 times in the last hour\n": {Restarts: 3, Last: last, Silent: 300, Why: ingest.NoAnswer},
		"the video engine has taken no camera for 10m0s\n" + strings.Replace(restarted, "not answered for 1m2s", "taken no camera for 5m0s", 1) + "; 3 times in the last hour\n": {Restarts: 3, Last: refused, Silent: 600, Why: ingest.NoCamera},
	} {
		var out bytes.Buffer
		printEngine(&out, e)
		if out.String() != want {
			t.Errorf("printed %q, want %q", out.String(), want)
		}
	}
}

// The owner reads in the action log that the engine hung; the cloud does not hear of it.
// The restart does not wait for a database that is busy: with a disk that hangs, both do.
func TestAHungEngineIsInTheActionLog(t *testing.T) {
	for _, tc := range []struct {
		why    ingest.Trouble
		action string
	}{{ingest.NoAnswer, "engine.hung_restarted"}, {ingest.NoCamera, "engine.refused_restarted"}} {
		t.Run(tc.action, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hive.db")
			st, err := store.Open(t.Context(), path, make([]byte, 32))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			other, err := sql.Open("sqlite", path+"?_txlock=immediate") // it holds the database for writing
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = other.Close() }()
			busy, err := other.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			at := time.Now().Add(-time.Second).Truncate(time.Millisecond)
			asked := time.Now()
			recordHungEngine(st, slog.New(slog.DiscardHandler))(ingest.Hung{At: at, Why: tc.why, Silent: 61900 * time.Millisecond})
			if took := time.Since(asked); took > time.Second {
				t.Errorf("the restart waits for the database: %v", took)
			}
			_ = busy.Rollback()
			for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				log, err := st.Actions().Recent(t.Context(), 5)
				if err != nil {
					t.Fatal(err)
				}
				if len(log) == 1 {
					if a := log[0]; a.Actor != "hive" || a.Action != tc.action || !a.At.Equal(at) || string(a.Details) != `{"silent_s":61}` {
						t.Fatalf("%+v %s", a, a.Details)
					}
					return
				}
				if time.Now().After(end) {
					t.Fatal("nothing in the action log")
				}
			}
		})
	}
}
