package main

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/camhive/hive/internal/hiveagent"
	"github.com/camhive/hive/internal/retention"
	"github.com/camhive/hive/internal/store"
)

// A storage.low open when the hive stopped survives its start (ADR-0021
// amendment 2026-12-22): other open Events are closed, this one is adopted
// without telling the cloud again, a low sweep continues it and an ok one
// ends it with its id, so the cloud can end its Outage.
func TestAStorageLowOpenAtAStartContinuesAndEndsWithItsID(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	at := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	low, _ := st.Events().Begin(ctx, store.Event{Kind: hiveagent.EventStorageLow, At: at})
	_, _ = st.Events().Begin(ctx, store.Event{Camera: "cam_a", Kind: "motion", At: at})

	log := slog.New(slog.DiscardHandler)
	closeOpenEvents(ctx, st, log) // the start
	var sent []store.Event
	w := newStorageWatch(ctx, st, func(e store.Event, _ string) { sent = append(sent, e) }, 0, log)
	w.Low(at.Add(time.Hour), map[string]any{"free_bytes": 1}) // the first sweep: still low
	if motion, open, _ := st.Events().Open(ctx, "cam_a", "motion"); open {
		t.Fatalf("motion left open by the last run: %+v", motion)
	}
	if len(sent) != 0 {
		t.Fatalf("the adopted episode was sent again: %+v", sent)
	}
	w.OK(at.Add(2 * time.Hour)) // a later sweep: room again
	rows, _ := st.Events().Range(ctx, "", at, at.Add(3*time.Hour))
	if len(rows) != 1 || rows[0].ID != low || !rows[0].End.Equal(at.Add(2*time.Hour)) {
		t.Fatalf("storage.low rows %+v", rows)
	}
	if len(sent) != 1 || sent[0].ID != low || !sent[0].End.Equal(at.Add(2*time.Hour)) {
		t.Fatalf("sent %+v", sent)
	}
}

// storage.ok only after the space target held for the hold, sweep after
// sweep (#184 review): a disk kept near its floor by other data alternates
// at the 5-minute sweeps, and every flip would be a mail. The end is
// stamped with the first sweep of the run that held. A space rule switched
// off ends the episode at once with the reason rule_off; the cloud ends
// its Outage silently.
func TestStorageLowEndsOnlyAfterTheTargetHeldOrTheRuleWentOff(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	type sentEvent struct {
		e      store.Event
		reason string
	}
	var sent []sentEvent
	w := newStorageWatch(ctx, st, func(e store.Event, reason string) { sent = append(sent, sentEvent{e, reason}) }, 30*time.Minute, slog.New(slog.DiscardHandler))
	at := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	sweep := func(n int) time.Time { return at.Add(time.Duration(n) * 5 * time.Minute) }

	w.Low(sweep(0), nil)
	for n := 1; n <= 12; n++ { // low and ok alternate for an hour
		if n%2 == 0 {
			w.Low(sweep(n), nil)
		} else {
			w.OK(sweep(n))
		}
	}
	if len(sent) != 1 || !sent[0].e.End.IsZero() {
		t.Fatalf("a flapping disk sent %+v", sent)
	}
	for n := 13; n <= 18; n++ {
		w.OK(sweep(n))
	}
	if len(sent) != 1 {
		t.Fatalf("ended before the target held 30 minutes: %+v", sent)
	}
	w.OK(sweep(19))
	if len(sent) != 2 || !sent[1].e.End.Equal(sweep(13)) || sent[1].reason != "" || sent[1].e.ID != sent[0].e.ID {
		t.Fatalf("the end: %+v", sent)
	}

	w.Low(sweep(20), nil)
	w.Off(sweep(21))
	w.Off(sweep(22)) // nothing open: nothing sent
	if len(sent) != 4 || !sent[3].e.End.Equal(sweep(21)) || sent[3].reason != hiveagent.ReasonRuleOff {
		t.Fatalf("rule off: %+v", sent)
	}
}

// The sweeper's hooks as the hive wires them (#184 review 2): low and ok
// sweeps drive the episode, the rule switched off ends it with rule_off,
// and Present asks the archive, where a sweep that finds it away breaks
// the hold: an OK sweep, an hour away, an OK sweep do not end it.
func TestTheSweepersHooksDriveTheEpisodeAndAnAwayArchiveBreaksTheHold(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	var reasons []string
	var ends []time.Time
	w := newStorageWatch(ctx, st, func(e store.Event, reason string) {
		if !e.End.IsZero() {
			ends, reasons = append(ends, e.End), append(reasons, reason)
		}
	}, storageHold, slog.New(slog.DiscardHandler))
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	present := true
	o := storageHooks(retention.Options{}, w, func() bool { return present }, func() int64 { return 5 }, func() time.Time { return now }, slog.New(slog.DiscardHandler))
	if o.Present == nil || o.OnSpaceOff == nil || o.OnStorageLow == nil || o.OnStorageOK == nil {
		t.Fatalf("a hook is missing: %+v", o)
	}

	o.OnStorageLow(1)
	now = now.Add(20 * time.Minute)
	o.OnStorageOK(1 << 40) // 09:20
	present = false
	for range 12 { // an hour away
		now = now.Add(5 * time.Minute)
		if o.Present() {
			t.Fatal("away, and Present says there")
		}
	}
	present = true
	now = now.Add(5 * time.Minute)
	if !o.Present() {
		t.Fatal("back, and Present says away")
	}
	o.OnStorageOK(1 << 40) // 10:25
	if len(ends) != 0 {
		t.Fatalf("ended across an away archive: %v", ends)
	}
	held := now
	for range 6 {
		now = now.Add(5 * time.Minute)
		o.OnStorageOK(1 << 40)
	}
	if len(ends) != 1 || !ends[0].Equal(held) || reasons[0] != "" {
		t.Fatalf("the end after the hold: %v %v", ends, reasons)
	}

	o.OnStorageLow(1)
	o.OnSpaceOff()
	if len(ends) != 2 || reasons[1] != hiveagent.ReasonRuleOff {
		t.Fatalf("rule off: %v %v", ends, reasons)
	}
}
