package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/camhive/hive/internal/hiveconfig"
	"github.com/camhive/hive/internal/update"
	"github.com/camhive/hive/internal/update/journal"
	"github.com/camhive/hive/internal/version"
)

// #172 review: a hive whose data directory's disk is missing does not
// exit (hive-updater would read that as a failed update and roll back, or
// restart it every 5 s); it answers /healthz with its version, so the
// updater's health check passes, and says it does not record.
func TestAHiveWaitingForItsDiskIsHealthyForTheUpdater(t *testing.T) {
	since := time.Date(2026, 11, 24, 10, 30, 0, 0, time.UTC)
	srv := httptest.NewServer(waitingHandler("0.1.11 (abc, 2026-11-25)", since, "/mnt/cameras/camhive has no hive.key", t.TempDir()))
	defer srv.Close()
	h, err := update.HTTPHealth(srv.URL, nil)(context.Background())
	want, _ := update.ParseVersion("0.1.11")
	if err != nil || h.Version.Compare(want) != 0 || h.Recording != 0 || !h.WaitsForDisk {
		t.Fatalf("health = %+v, %v; want healthy 0.1.11 recording nothing", h, err)
	}

	paths := hiveconfig.Paths{}.WithDataDir(t.TempDir())
	if err := os.WriteFile(paths.Config, []byte("listen_addr: "+strings.TrimPrefix(srv.URL, "http://")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	reportHive(context.Background(), &out, io.Discard, version.Info{Version: "0.1.11"}, paths)
	if !strings.Contains(out.String(), "NOT RECORDING since") || !strings.Contains(out.String(), "disk_not_mounted") {
		t.Fatalf("hive status =\n%s\nwant NOT RECORDING … disk_not_mounted", out.String())
	}
}

// #252: such a hive has no activity log and no app, so `hive status` is the only
// place that says why no update comes and what happens to it. What the updater
// wrote stays for the log; a web page on this machine does not get it.
func TestAWaitingHiveSaysWhatBecomesOfAnUpdate(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewServer(waitingHandler("0.1.14 (abc, 2026-12-26)", time.Now(), "no hive.key", dir))
	defer srv.Close()
	paths := hiveconfig.Paths{}.WithDataDir(t.TempDir())
	if err := os.WriteFile(paths.Config, []byte("listen_addr: "+strings.TrimPrefix(srv.URL, "http://")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	status := func() string {
		var out bytes.Buffer
		reportHive(context.Background(), &out, io.Discard, version.Info{Version: "0.1.14"}, paths)
		return out.String()
	}
	if got := status(); strings.Contains(got, "update") {
		t.Fatalf("nothing was reported, and it says\n%s", got)
	}
	add := func(kind string, data map[string]any) {
		t.Helper()
		if err := journal.Append(dir, kind, data); err != nil {
			t.Fatal(err)
		}
	}
	// Reported once, a while ago: it holds as long as the hive waits.
	add("update.put_off", map[string]any{"running": "0.1.14", "offered": "0.1.15", "reason": "disk", "until": time.Now().Add(-time.Hour)})
	const why = "update to 0.1.15 put off: the hive's data disk was missing; it is tried again when the disk is back, and installed without comparing cameras if it stays away for a day\n"
	if got := status(); !strings.Contains(got, why) {
		t.Fatalf("hive status =\n%s\nwant %s", got, why)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/healthz", nil)
	req.Header.Set("Origin", "https://example.org")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if page, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || strings.Contains(string(page), "updates") {
		t.Fatalf("a web page reads %s", page)
	}
	add("update.applied", map[string]any{"from": "0.1.13", "to": "0.1.14", "not_compared": "waits_for_disk"})
	if got := status(); strings.Contains(got, "put off") || !strings.Contains(got, "cameras not compared (0.1.13 waited for its data disk for a day): check that they record\n") {
		t.Fatalf("hive status =\n%s", got)
	}
	if left, err := journal.Drain(dir); err != nil || len(left) != 2 {
		t.Fatalf("left for the log: %v, %v", left, err)
	}
}

// The wait ends when the guard passes (the disk is mounted again), or
// when the service stops.
func TestWaitingEndsWhenTheDiskIsBackOrTheServiceStops(t *testing.T) {
	ticks := make(chan time.Time)
	var missing atomic.Bool
	missing.Store(true)
	checked := make(chan struct{}, 2)
	check := func() error {
		defer func() { checked <- struct{}{} }()
		if missing.Load() {
			return errDiskMissing
		}
		return nil
	}
	done := make(chan bool)
	go func() { done <- waitFor(context.Background(), check, ticks, discard()) }()
	ticks <- time.Now()
	<-checked // the first check saw the disk missing before it comes back
	missing.Store(false)
	ticks <- time.Now()
	if !<-done {
		t.Fatal("the wait did not end with the disk back")
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() { done <- waitFor(ctx, func() error { return errors.New("still missing") }, ticks, discard()) }()
	cancel()
	if <-done {
		t.Fatal("the wait reported the disk back after the service stopped")
	}
}

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }
