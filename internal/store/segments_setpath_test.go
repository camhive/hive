package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/camhive/hive/internal/store"
)

// #173: a segment filed into its day directory keeps its row; only the
// path changes, and an unknown segment changes nothing.
func TestSetPathMovesOneRowOnly(t *testing.T) {
	ctx := context.Background()
	r := open(t).Segments()
	at := time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC)
	row := store.SegmentRow{Camera: "cam_a", Stream: "main", Start: at, Duration: time.Minute, Bytes: 42, Path: "/a/cam_a/main/x.mp4", Complete: true, Analysis: 2, Activity: []byte(`{"v":[1]}`)}
	other := row
	other.Start, other.Path = at.Add(time.Minute), "/a/cam_a/main/y.mp4"
	for _, r0 := range []store.SegmentRow{row, other} {
		if err := r.Upsert(ctx, r0); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.SetPath(ctx, "cam_a", "main", at, "/a/cam_a/main/2026-11-09/x.mp4"); err != nil {
		t.Fatal(err)
	}
	if err := r.SetPath(ctx, "cam_b", "main", at, "/nowhere"); err != nil {
		t.Fatal(err)
	}
	rows, err := r.All(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	want := row
	want.Path = "/a/cam_a/main/2026-11-09/x.mp4"
	got := rows[0]
	if got.Path != want.Path || got.Duration != want.Duration || got.Bytes != want.Bytes || !got.Complete || got.Analysis != 2 || string(got.Activity) != string(want.Activity) {
		t.Fatalf("row = %+v, want %+v", got, want)
	}
	if rows[1].Path != other.Path {
		t.Fatalf("the other row moved: %s", rows[1].Path)
	}
}
