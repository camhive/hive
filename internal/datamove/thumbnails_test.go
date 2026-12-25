package datamove_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/datamove"
	"github.com/camhive/hive/internal/retention"
)

// thumbName is the file name of a thumbnail beside segment name.
func thumbName(name, event string) string {
	return strings.TrimSuffix(name, ".mp4") + "." + event + ".jpg"
}

// #205: the thumbnails move with the footage they lie beside and stay
// behind with footage that does not fit; an earlier run's copy in clear
// does not outlive the sealing on the old disk.
func TestThumbnailsMoveWithTheirFootage(t *testing.T) {
	ctx := context.Background()
	h := newOldHive(t, 3)
	day := filepath.Join("cam_gold", "main", "2026-11-20")
	oldDay := filepath.Join(h.archive, day)
	for _, name := range h.segments {
		write(t, filepath.Join(oldDay, thumbName(name, "7")), "picture "+name, 0o600)
	}
	write(t, filepath.Join(oldDay, "."+thumbName(h.segments[2], "8")+".tmp"), "cut off", 0o600)
	to := filepath.Join(t.TempDir(), "new")
	newDay := filepath.Join(to, "archive", day)
	svc := &service{failSwitch: true}
	o := h.options(to, svc)
	newest, err := os.Stat(filepath.Join(h.archive, "cam_gold", "main", h.segments[2]+archive.SealedExt))
	if err != nil {
		t.Fatal(err)
	}
	o.Disk = func(string) (retention.Disk, error) { // room for the newest segment only
		total := (newest.Size() + 1000) * 10 / 8
		return retention.Disk{Total: total, Free: total}, nil
	}
	if _, err := datamove.Move(ctx, o); err == nil {
		t.Fatal("the first run did not report the failed switch")
	}
	plain := thumbName(h.segments[2], "7")
	if got := names(t, newDay); !slices.Equal(got, []string{plain}) {
		t.Fatalf("on the new disk: %v, want the newest segment's thumbnail", got)
	}
	if b, _ := os.ReadFile(filepath.Join(newDay, plain)); string(b) != "picture "+h.segments[2] {
		t.Fatalf("the thumbnail holds %q", b)
	}

	if err := os.Rename(filepath.Join(oldDay, plain), filepath.Join(oldDay, plain+archive.SealedExt)); err != nil { // sealed since
		t.Fatal(err)
	}
	if _, err := datamove.Move(ctx, o); err != nil {
		t.Fatal(err)
	}
	if got := names(t, newDay); !slices.Equal(got, []string{plain + archive.SealedExt}) {
		t.Fatalf("on the new disk: %v, want the sealed thumbnail alone", got)
	}
}

// A thumbnail the old disk cannot read stays behind and is named; the
// move goes on.
func TestAnUnreadableThumbnailDoesNotStopTheMove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	h := newOldHive(t, 2)
	day := filepath.Join("cam_gold", "main", "2026-11-20")
	bad, good := thumbName(h.segments[0], "1"), thumbName(h.segments[1], "2")
	write(t, filepath.Join(h.archive, day, bad), "picture", 0o600)
	write(t, filepath.Join(h.archive, day, good), "picture", 0o600)
	if err := os.Chmod(filepath.Join(h.archive, day, bad), 0); err != nil {
		t.Fatal(err)
	}
	huge := thumbName(h.segments[1], "3") // no thumbnail of a hive: not copied unweighed
	write(t, filepath.Join(h.archive, day, huge), "", 0o600)
	if err := os.Truncate(filepath.Join(h.archive, day, huge), archive.MaxThumbnail+1<<10+1); err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(t.TempDir(), "new")
	o := h.options(to, &service{})
	var out bytes.Buffer
	o.Progress = &out
	if _, err := datamove.Move(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if got := names(t, filepath.Join(to, "archive", day)); !slices.Equal(got, []string{good}) {
		t.Fatalf("on the new disk: %v, want %v", got, good)
	}
	for _, left := range []string{bad, huge} {
		if !strings.Contains(out.String(), left) {
			t.Errorf("the output does not name %s, left behind:\n%s", left, out.String())
		}
	}
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}
