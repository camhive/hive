package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/camhive/hive/internal/health"
	"github.com/camhive/hive/internal/hiveagent"
	"github.com/camhive/hive/internal/protocol"
	"github.com/camhive/hive/internal/store"
)

// A retired camera goes to the cloud on the plain queue, behind the
// camera.offline it ends, so a reconnect never delivers it first (#184
// review), with the camera id and the reason only (ADR-0021 amendment
// 2026-12-22).
func TestARetiredCameraFollowsItsOfflineWithItsIDOnly(t *testing.T) {
	agent := hiveagent.New(hiveagent.Deps{Version: "0.1.0"})
	at := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	agent.EmitEvent(store.Event{ID: 4, Camera: "cam_1", Kind: "camera.offline", At: at.Add(-time.Hour)}) // queued while the link is down
	retiredEvent(agent)(health.Retired{Camera: "cam_1", At: at, Reason: "removed"})
	if agent.PendingAlarms() != 0 || agent.Pending() != 2 {
		t.Fatalf("%d alarms, %d queued", agent.PendingAlarms(), agent.Pending())
	}
	sent := make(chan protocol.Event, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go agent.RunAlarms(ctx, func(_ context.Context, e protocol.Event) error { sent <- e; return nil }, 10*time.Millisecond)
	go agent.Run(ctx, func(_ context.Context, e protocol.Event) error {
		if e.Name != hiveagent.EventHeartbeat {
			sent <- e
		}
		return nil
	}, time.Hour)
	agent.EmitEvent(store.Event{Camera: "cam_2", Kind: "camera.online", At: at}) // wakes the flush
	first, second := <-sent, <-sent
	var data map[string]any
	_ = json.Unmarshal(second.Data, &data)
	if first.Name != "camera.offline" || second.Name != hiveagent.EventCameraRetired || !second.At.Equal(at) ||
		len(data) != 2 || data["camera"] != "cam_1" || data["reason"] != "removed" {
		t.Fatalf("sent %s, then %s at %v: %v", first.Name, second.Name, second.At, data)
	}
}

// At a start the health monitor does not tell again a camera the last run
// told offline and never back online (#184 review): its newest stored
// camera event decides; one that came back, or has none, is told anew.
func TestOfflineToldReadsTheNewestCameraEvent(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	at := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	for cam, kinds := range map[string][]string{"cam_down": {"camera.online", "camera.offline", "motion"}, "cam_back": {"camera.offline", "camera.online"}} {
		for i, k := range kinds {
			_, _ = st.Events().Append(ctx, store.Event{Camera: cam, Kind: k, At: at.Add(time.Duration(i) * time.Minute)})
		}
	}
	told := offlineTold(st, slog.New(slog.DiscardHandler))
	if !told("cam_down") || told("cam_back") || told("cam_new") {
		t.Fatalf("down %v, back %v, new %v", told("cam_down"), told("cam_back"), told("cam_new"))
	}
}

// The health monitor's options as the hive wires them (#184 review 2):
// OfflineTold reads the store, a retired camera goes on the plain queue,
// and a camera event is stored and queued with its row id.
func TestTheHealthOptionsAreWired(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	agent := hiveagent.New(hiveagent.Deps{Version: "0.1.0"})
	o := healthOptions(st, agent, func(health.Sample) {}, slog.New(slog.DiscardHandler))
	if o.OfflineTold == nil || o.OnRetired == nil || o.OnEvent == nil || o.OnSample == nil {
		t.Fatalf("an option is missing: %+v", o)
	}
	at := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	o.OnEvent(health.Event{Kind: "camera.offline", Camera: "cam_1", At: at})
	if rows, _ := st.Events().Range(ctx, "cam_1", at, at.Add(time.Minute)); len(rows) != 1 || agent.Pending() != 1 {
		t.Fatalf("stored %+v, queued %d", rows, agent.Pending())
	}
	if !o.OfflineTold("cam_1") || o.OfflineTold("cam_2") {
		t.Fatal("OfflineTold does not read the store")
	}
	o.OnRetired(health.Retired{Camera: "cam_1", At: at, Reason: "removed"})
	if agent.Pending() != 2 || agent.PendingAlarms() != 0 {
		t.Fatalf("retired: %d queued, %d alarms", agent.Pending(), agent.PendingAlarms())
	}
}
