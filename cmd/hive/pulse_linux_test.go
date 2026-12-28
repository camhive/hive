package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/camhive/hive/internal/datamove"
	"github.com/camhive/hive/internal/hiveconfig"
)

// assembled is a hive put together with a video engine's stand-in, not running.
func assembled(t *testing.T, before func(hiveconfig.Paths)) *runtimeParts {
	t.Helper()
	withStandIn(t, "")
	paths, _ := dataDir(t)
	cfg, _, err := hiveconfig.Load(paths)
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := hiveconfig.LoadOrCreateKey(paths)
	if err != nil {
		t.Fatal(err)
	}
	if before != nil {
		before(paths)
	}
	parts, err := assemble(t.Context(), cfg, paths, key, "hv_test", "0.1.14", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(parts.close)
	return parts
}

// #283: the three loops that keep the hive recording each take steps of their
// own, and the API answers by them.
func TestEveryLoopOfTheRecordingIsWatched(t *testing.T) {
	parts := assembled(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	ingested := make(chan struct{})
	for _, loop := range []struct {
		name string
		run  func()
	}{
		{"recording", func() { parts.recording.Check(ctx) }},
		{"health", func() { _ = parts.health.Poll(ctx) }},
		{"ingest", func() {
			go func() { defer close(ingested); parts.ingest.Run(ctx) }()
			time.Sleep(20 * time.Millisecond)
		}},
	} {
		time.Sleep(200 * time.Millisecond)
		loop.run()
		ages := parts.deps.Pulse().Ages
		if len(ages) != 3 {
			t.Fatalf("watched: %v", ages)
		}
		for name, age := range ages {
			if (age < 200*time.Millisecond) != (name == loop.name) {
				t.Errorf("after a round of %s: %v", loop.name, ages)
			}
		}
	}
	cancel()
	<-ingested
}

// A hive that moves its data says so for as long as it runs: hive move-data
// starts it again when the move is over.
func TestAHiveThatMovesItsDataIsBusy(t *testing.T) {
	parts := assembled(t, func(p hiveconfig.Paths) {
		if err := os.WriteFile(filepath.Join(p.Data, datamove.File), []byte(`{"state":"copying"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	if s := parts.deps.Pulse(); !slices.Equal(s.Busy, []string{"move"}) {
		t.Fatalf("%+v", s)
	}
	if s := assembled(t, nil).deps.Pulse(); s.Busy != nil {
		t.Fatalf("no move: %+v", s)
	}
}
