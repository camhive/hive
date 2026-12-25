package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/camhive/hive/internal/store"
)

var t0 = time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)

func kinds(evs []store.Event) []string {
	out := make([]string, 0, len(evs))
	for _, e := range evs {
		out = append(out, e.Camera+":"+e.Kind)
	}
	return out
}

func TestRangeIncludesHiveLevelEventsWithTheCamerasOwn(t *testing.T) {
	ctx := context.Background()
	ev := open(t).Events()
	for _, e := range []store.Event{
		{Camera: "cam_a", Kind: "motion", At: t0},
		{Camera: "", Kind: "storage.low", At: t0.Add(time.Minute)},
		{Camera: "cam_b", Kind: "motion", At: t0.Add(2 * time.Minute)},
	} {
		if _, err := ev.Append(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ev.Range(ctx, "cam_a", t0, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"cam_a:motion", ":storage.low"}; len(got) != 2 || kinds(got)[0] != want[0] || kinds(got)[1] != want[1] {
		t.Fatalf("got %v, want %v", kinds(got), want)
	}
}

func TestAnOpenEventIsClosedByItsIDAndKeepsTheEnd(t *testing.T) {
	ctx := context.Background()
	ev := open(t).Events()
	id, err := ev.Begin(ctx, store.Event{Camera: "cam_a", Kind: "motion", At: t0})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := ev.Range(ctx, "cam_a", t0, t0.Add(time.Hour))
	if len(got) != 1 || !got[0].End.IsZero() {
		t.Fatalf("open event: %+v", got)
	}
	end := t0.Add(42 * time.Second)
	if err := ev.End(ctx, id, end); err != nil {
		t.Fatal(err)
	}
	got, _ = ev.Range(ctx, "cam_a", t0, t0.Add(time.Hour))
	if len(got) != 1 || got[0].ID != id || !got[0].End.Equal(end) {
		t.Fatalf("closed event: %+v", got)
	}
}

func TestRangeReturnsEventsThatOverlapItsStart(t *testing.T) {
	ctx := context.Background()
	ev := open(t).Events()
	_, _ = ev.Append(ctx, store.Event{Camera: "cam_a", Kind: "motion", At: t0.Add(-time.Minute), End: t0.Add(time.Minute)})
	_, _ = ev.Append(ctx, store.Event{Camera: "cam_a", Kind: "motion", At: t0.Add(-3 * time.Minute), End: t0.Add(-2 * time.Minute)})
	_, _ = ev.Append(ctx, store.Event{Camera: "cam_a", Kind: "camera.offline", At: t0.Add(-time.Second)})
	got, err := ev.Range(ctx, "cam_a", t0, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[0].At.Equal(t0.Add(-time.Minute)) {
		t.Fatalf("want only the motion spanning from, got %+v", got)
	}
}

func TestCloseOpenEndsEventsLeftOpenByACrash(t *testing.T) {
	ctx := context.Background()
	ev := open(t).Events()
	_, _ = ev.Begin(ctx, store.Event{Camera: "cam_a", Kind: "motion", At: t0})
	_, _ = ev.Append(ctx, store.Event{Camera: "cam_a", Kind: "motion", At: t0.Add(time.Second), End: t0.Add(5 * time.Second)})
	n, err := ev.CloseOpen(ctx)
	if err != nil || n != 1 {
		t.Fatalf("closed %d, err %v", n, err)
	}
	if n, _ := ev.CloseOpen(ctx); n != 0 {
		t.Fatalf("second run closed %d, want 0", n)
	}
	got, _ := ev.Range(ctx, "cam_a", t0, t0.Add(time.Hour))
	if !got[0].End.Equal(t0) || !got[1].End.Equal(t0.Add(5*time.Second)) {
		t.Fatalf("the open one must end at its start, the ended one keep its end: %+v", got)
	}
}

// An Event that lasts and is still open (storage.low since yesterday, motion
// across midnight) belongs to every range after its start; an instantaneous
// one ends where it began, so only its own moment counts.
func TestAnOpenEventThatBeganBeforeTheRangeIsInIt(t *testing.T) {
	ctx := context.Background()
	ev := open(t).Events()
	if _, err := ev.Begin(ctx, store.Event{Kind: "storage.low", At: t0.Add(-24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	_, _ = ev.Append(ctx, store.Event{Camera: "cam_a", Kind: "camera.offline", At: t0.Add(-time.Hour)})
	got, err := ev.Range(ctx, "cam_a", t0, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Kind != "storage.low" || !got[0].End.IsZero() {
		t.Fatalf("want only the open storage.low, got %+v", got)
	}
}

func TestAnInstantaneousEventEndsWhereItBegan(t *testing.T) {
	ctx := context.Background()
	ev := open(t).Events()
	_, _ = ev.Append(ctx, store.Event{Camera: "cam_a", Kind: "camera.offline", At: t0})
	got, _ := ev.Range(ctx, "cam_a", t0, t0.Add(time.Hour))
	if len(got) != 1 || !got[0].End.Equal(t0) {
		t.Fatalf("got %+v", got)
	}
}

// The hive's storage.low survives a restart (ADR-0021 amendment
// 2026-12-22): CloseOpen leaves the kinds it is told to keep, and Open
// finds the newest open one.
func TestCloseOpenKeepsTheKindsItIsToldAndOpenFindsThem(t *testing.T) {
	ctx := context.Background()
	ev := open(t).Events()
	_, _ = ev.Begin(ctx, store.Event{Camera: "cam_a", Kind: "motion", At: t0})
	low, _ := ev.Begin(ctx, store.Event{Kind: "storage.low", At: t0.Add(time.Second)})
	if n, err := ev.CloseOpen(ctx, "storage.low"); err != nil || n != 1 {
		t.Fatalf("closed %d, err %v", n, err)
	}
	got, ok, err := ev.Open(ctx, "", "storage.low")
	if err != nil || !ok || got.ID != low || !got.At.Equal(t0.Add(time.Second)) || !got.End.IsZero() {
		t.Fatalf("open storage.low = %+v %v %v", got, ok, err)
	}
	if _, ok, err := ev.Open(ctx, "cam_a", "motion"); ok || err != nil {
		t.Fatalf("the closed motion is open: %v %v", ok, err)
	}
	_ = ev.End(ctx, low, t0.Add(time.Hour))
	if _, ok, _ := ev.Open(ctx, "", "storage.low"); ok {
		t.Fatal("an ended storage.low is open")
	}
}

// The health monitor asks at a start whether the last run told a camera
// offline (#184 review): Latest finds a camera's newest Event of the given
// kinds, and nothing for another camera or other kinds.
func TestLatestFindsACamerasNewestEventOfTheKinds(t *testing.T) {
	ctx := context.Background()
	ev := open(t).Events()
	for i, k := range []string{"camera.online", "camera.offline", "motion"} {
		if _, err := ev.Append(ctx, store.Event{Camera: "cam_a", Kind: k, At: t0.Add(time.Duration(i) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = ev.Append(ctx, store.Event{Camera: "cam_b", Kind: "camera.online", At: t0.Add(time.Hour)})
	e, ok, err := ev.Latest(ctx, "cam_a", "camera.online", "camera.offline")
	if err != nil || !ok || e.Kind != "camera.offline" || !e.At.Equal(t0.Add(time.Minute)) {
		t.Fatalf("latest = %+v, %v, %v", e, ok, err)
	}
	if _, ok, _ := ev.Latest(ctx, "cam_c", "camera.online", "camera.offline"); ok {
		t.Fatal("a camera without events has a latest one")
	}
}

// Latest goes by the order the Events were written, not by their times
// (#184 review 2): after a clock stepped back, the camera.online written
// last is the newest, though stamped earlier than the camera.offline.
func TestLatestFollowsTheWriteOrderNotAClockSteppedBack(t *testing.T) {
	ctx := context.Background()
	ev := open(t).Events()
	_, _ = ev.Append(ctx, store.Event{Camera: "cam_a", Kind: "camera.offline", At: t0.Add(time.Hour)})
	_, _ = ev.Append(ctx, store.Event{Camera: "cam_a", Kind: "camera.online", At: t0}) // the clock stepped back
	if e, ok, err := ev.Latest(ctx, "cam_a", "camera.online", "camera.offline"); err != nil || !ok || e.Kind != "camera.online" {
		t.Fatalf("latest = %+v, %v, %v", e, ok, err)
	}
}

// An Object event grows while its episode lasts (ADR-0025): its data is
// replaced, everything else stays, and it can be asked for by its id.
func TestAnEventIsFoundByItsIDAndItsDataReplaced(t *testing.T) {
	ctx := context.Background()
	ev := open(t).Events()
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	id, err := ev.Begin(ctx, store.Event{Camera: "cam_a", Kind: "object.person", At: at, Data: json.RawMessage(`{"confidence":0.5}`)})
	if err != nil {
		t.Fatal(err)
	}
	if err := ev.SetData(ctx, id, json.RawMessage(`{"confidence":0.9}`)); err != nil {
		t.Fatal(err)
	}
	e, ok, err := ev.Get(ctx, id)
	if err != nil || !ok || e.ID != id || e.Camera != "cam_a" || e.Kind != "object.person" || !e.At.Equal(at) || !e.End.IsZero() || string(e.Data) != `{"confidence":0.9}` {
		t.Fatalf("Get = %+v, %v, %v", e, ok, err)
	}
	if err := ev.End(ctx, id, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if e, _, _ := ev.Get(ctx, id); !e.End.Equal(at.Add(time.Minute)) {
		t.Fatalf("ended at %v", e.End)
	}
	if _, ok, err := ev.Get(ctx, id+1); ok || err != nil {
		t.Fatalf("an unknown id: %v, %v", ok, err)
	}
}
