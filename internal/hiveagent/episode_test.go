package hiveagent_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/camhive/hive/internal/hiveagent"
	"github.com/camhive/hive/internal/store"
)

// ADR-0021 amendment 2026-12-22: storage.low is sent when it begins,
// marked as one whose end follows, and storage.ok with the same event id
// when it ends, stamped with its end; a reason for the end goes with it
// (rule_off, #184 review).
func TestALastingEventIsSentAtItsStartAndItsEndUnderTheEndKind(t *testing.T) {
	ag := hiveagent.New(hiveagent.Deps{Version: "0.1.0"})
	l := &cloudLink{connected: true}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ag.Run(ctx, l.emit, time.Hour)

	start := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	send := ag.EmitEpisode(hiveagent.EventStorageOK)
	send(store.Event{ID: 7, Kind: hiveagent.EventStorageLow, At: start, Data: json.RawMessage(`{"free_bytes":1}`)}, "")
	send(store.Event{ID: 7, Kind: hiveagent.EventStorageLow, At: start, End: start.Add(3 * time.Hour), Data: json.RawMessage(`{"free_bytes":1}`)}, "")
	send(store.Event{ID: 8, Kind: hiveagent.EventStorageLow, At: start, End: start.Add(4 * time.Hour)}, hiveagent.ReasonRuleOff)
	if got := waitNames(t, l, 3); got[0] != "storage.low" || got[1] != "storage.ok" || got[2] != "storage.ok" {
		t.Fatalf("sent %v", got)
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	var low, ok, off map[string]any
	_ = json.Unmarshal(l.got[0].Data, &low)
	_ = json.Unmarshal(l.got[1].Data, &ok)
	_ = json.Unmarshal(l.got[2].Data, &off)
	if _, has := ok["reason"]; has || off["reason"] != "rule_off" || off["event_id"] != float64(8) {
		t.Fatalf("reasons: %v, %v", ok, off)
	}
	if low["event_id"] != float64(7) || low["ends"] != true || !l.got[0].At.Equal(start) {
		t.Fatalf("storage.low at %v: %v", l.got[0].At, low)
	}
	if ok["event_id"] != float64(7) || ok["started_at"] != start.Format(time.RFC3339) || !l.got[1].At.Equal(start.Add(3*time.Hour)) || ok["data"] != nil {
		t.Fatalf("storage.ok at %v: %v", l.got[1].At, ok)
	}
}
