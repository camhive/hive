package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/camhive/hive/internal/hiveagent"
	"github.com/camhive/hive/internal/hiveapp"
	"github.com/camhive/hive/internal/protocol"
	"github.com/camhive/hive/internal/store"
	"github.com/camhive/hive/internal/update"
	"github.com/camhive/hive/internal/update/journal"
)

func TestHiveUpdateWritesARequestForTheUpdater(t *testing.T) {
	dir := t.TempDir()
	var out, errb bytes.Buffer
	if code := requestUpdate(dir, &out, &errb); code != 0 || !strings.Contains(out.String(), "update requested") || !strings.Contains(out.String(), "until the hive has run for 5 minutes") {
		t.Fatalf("%d %q %q", code, out.String(), errb.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "update-request")); err != nil {
		t.Fatal(err)
	}
	if code := requestUpdate(filepath.Join(dir, "missing"), &out, &errb); code != 1 || !strings.Contains(errb.String(), "does not run") {
		t.Fatalf("no updater: %d %q", code, errb.String())
	}
}

// ADR-0018, amendment 2026-12-26 (#252): which cameras a rollback was for, and
// why, stays on the hive, in its action log; the cloud learns of the rollback
// alone (ADR-0015, decision 5).
func TestARollbacksCamerasStayOnTheHive(t *testing.T) {
	dir := t.TempDir()
	if err := journal.Append(dir, "update.rolled_back", map[string]any{"from": "0.1.14", "to": "0.1.15",
		"cameras": []update.MissingCamera{{Camera: "cam_a", Reason: "no_video"}}}); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	agent := hiveagent.New(hiveagent.Deps{Version: "0.1.14"})
	sent := make(chan protocol.Event, 1)
	go agent.Run(t.Context(), func(_ context.Context, e protocol.Event) error {
		if e.Name != hiveagent.EventHeartbeat {
			sent <- e
		}
		return nil
	}, time.Hour)
	go reportUpdates(t.Context(), dir, st, agent, slog.New(slog.DiscardHandler))

	e := <-sent
	var got struct{ Data map[string]any }
	if err := json.Unmarshal(e.Data, &got); err != nil || e.Name != "update.rolled_back" || len(got.Data) != 2 || got.Data["from"] != "0.1.14" || got.Data["to"] != "0.1.15" {
		t.Fatalf("the cloud got %s %s, %v", e.Name, e.Data, err)
	}
	log, err := st.Actions().Recent(t.Context(), 1)
	if err != nil || len(log) != 1 || !strings.Contains(string(log[0].Details), `"cameras":[{"camera":"cam_a","reason":"no_video"}]`) {
		t.Fatalf("action log = %+v, %v", log, err)
	}
}

// `hive status` says it on the machine itself.
func TestStatusNamesTheCamerasOfARollback(t *testing.T) {
	var out bytes.Buffer
	printUpdates(&out, hiveapp.UpdateReports{Last: &hiveapp.LastUpdate{Action: "update.rolled_back", From: "0.1.14", To: "0.1.15",
		Cameras: []update.MissingCamera{{Camera: "cam_a", Reason: "no_video"}, {Camera: "cam_b"}, {Camera: "cam_c", Reason: "redirect", SameRule: true}}}})
	if want := "not recording with 0.1.15: cam_a (no_video)\nnot recording with 0.1.15: cam_b (no reason given)\n" +
		"not recording with 0.1.15: cam_c (redirect; 0.1.14 has the same rule)\n"; !strings.HasSuffix(out.String(), want) {
		t.Fatalf("printed %q", out.String())
	}
}

// Who asked for an update too early reads on the machine that it still comes.
func TestStatusSaysThatAnUpdateWaits(t *testing.T) {
	until := time.Date(2026, 12, 26, 15, 4, 0, 0, time.Local)
	for reason, why := range map[string]string{
		"starting":  "the hive has just started; next try by 15:04",
		"no_answer": "the hive does not answer hive-updater; next try by 15:04",
		"disk":      "the hive's data disk was missing; it is tried again when the disk is back, and installed without comparing cameras if it stays away for a day",
		"held":      "it kept standing still on this machine, and the running version has not shown yet that it does not; next try by 15:04",
		"later":     "later; next try by 15:04", // a newer updater's
	} {
		var out bytes.Buffer
		printUpdates(&out, hiveapp.UpdateReports{Available: "0.1.15", PutOff: &hiveapp.PutOffUpdate{Version: "0.1.15", Reason: reason, Until: until}})
		if want := "update to 0.1.15 put off: " + why + "\n"; !strings.Contains(out.String(), want) {
			t.Errorf("printed %q, want %q", out.String(), want)
		}
	}
}

// An update that was kept without comparing cameras asks for a look at them.
func TestStatusSaysThatAnUpdateWasNotCompared(t *testing.T) {
	for reason, why := range map[string]string{"crashing": "0.1.14 kept stopping", "no_answer": "0.1.14 did not answer hive-updater", "waits_for_disk": "0.1.14 waited for its data disk for a day", "later": "0.1.14: later"} {
		var out bytes.Buffer
		printUpdates(&out, hiveapp.UpdateReports{Last: &hiveapp.LastUpdate{Action: "update.applied", From: "0.1.14", To: "0.1.15", NotCompared: reason}})
		if want := "\ncameras not compared (" + why + "): check that they record\n"; !strings.HasSuffix(out.String(), want) {
			t.Errorf("printed %q, want %q", out.String(), want)
		}
	}
}

// A version that does not run well and stays says so, and why.
func TestStatusSaysWhyAVersionStays(t *testing.T) {
	at := time.Date(2026, 12, 27, 4, 5, 0, 0, time.Local)
	for reason, why := range map[string]string{
		"crashing":    "that version kept stopping; this version keeps standing still, hive-updater restarts it, and a newer version will replace it",
		"no_answer":   "that version did not answer hive-updater; this version keeps standing still, hive-updater restarts it, and a newer version will replace it",
		"not_written": "hive-updater cannot write to its directory; it tries again every half minute, check the disk",
		"no_version":  "that version is not stored any more; a newer version will replace this one",
		"later":       "later", // a newer updater's
	} {
		var out bytes.Buffer
		printUpdates(&out, hiveapp.UpdateReports{Last: &hiveapp.LastUpdate{Action: "update.not_rolled_back", From: "0.1.14", To: "0.1.15", At: at, Reason: reason}})
		want := "last update: 0.1.14 -> 0.1.15, does not run well and stays " + at.Format("2006-01-02 15:04 -07:00") + "\nnot rolled back to 0.1.14: " + why + "\n"
		if out.String() != want {
			t.Errorf("printed %q, want %q", out.String(), want)
		}
	}
}
