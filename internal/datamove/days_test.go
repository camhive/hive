package datamove_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/archivekey"
	"github.com/camhive/hive/internal/datamove"
	"github.com/camhive/hive/internal/hiveconfig"
	"github.com/camhive/hive/internal/store"
)

// #173: hive move-data carries an archive filed into day directories,
// sealed, as it is: the rows on the new disk name the day directories,
// and the new hive's reconcile finds nothing to change.
func TestAFiledEncryptedArchiveMovesAsItIs(t *testing.T) {
	ctx := context.Background()
	h := newOldHive(t, 3)
	st, err := store.Open(ctx, h.paths.DB, storeKey)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := archive.NewIndex(st).File(ctx); err != nil || n != 2 {
		t.Fatalf("File = %d, %v; want the two closed segments filed", n, err)
	}
	_ = st.Close()

	to := filepath.Join(t.TempDir(), "new", "camhive")
	res, err := datamove.Move(ctx, h.options(to, &service{}))
	if err != nil || res.CopiedSegments != 3 {
		t.Fatalf("Move = %+v, %v", res, err)
	}
	newPaths := hiveconfig.Paths{}.WithDataDir(to)
	cfg, _, err := hiveconfig.Load(newPaths)
	if err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(ctx, newPaths.DB, storeKey)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	rows, err := st.Segments().All(ctx)
	if err != nil || len(rows) != 3 {
		t.Fatalf("rows = %d, %v", len(rows), err)
	}
	day := filepath.Join(cfg.ArchiveDir, "cam_gold", "main", "2026-11-20") + string(filepath.Separator)
	for k, r := range rows {
		if filed := strings.HasPrefix(r.Path, day); filed != (k < 2) {
			t.Errorf("row %d path %s", k, r.Path)
		}
		if _, err := os.Stat(r.Path); err != nil {
			t.Errorf("row %d: %v", k, err)
		}
	}
	vault := archivekey.New(filepath.Join(to, "archive-key"))
	if err := vault.Unlock(pass); err != nil {
		t.Fatal(err)
	}
	rep, err := archive.NewIndex(st, archive.WithOpener(vault.OpenSegment)).Reconcile(ctx, cfg.ArchiveDir)
	if err != nil || rep.Added+rep.Removed != 0 {
		t.Fatalf("Reconcile on the new disk = %+v, %v", rep, err)
	}
}

// #173: a move cut off, the old hive running on (it files its segments
// into their day directories), then the move resumed: the new disk ends
// with one copy of each segment, where the old disk has it. An earlier
// copy of a segment since filed is moved along on the new disk, not
// copied again; one that no longer matches (cut off while the segment
// was written) is replaced by the segment's copy in its day.
func TestAResumedMoveLeavesOneCopyOfEachSegment(t *testing.T) {
	ctx := context.Background()
	h := newOldHive(t, 3)
	to := filepath.Join(t.TempDir(), "new")
	svc := &service{failSwitch: true}
	if _, err := datamove.Move(ctx, h.options(to, svc)); err == nil {
		t.Fatal("the first run did not report the failed switch")
	}
	stream := filepath.Join(to, "archive", "cam_gold", "main")
	first := filepath.Join(stream, h.segments[0]+archive.SealedExt)
	before, err := os.Stat(first)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(stream, h.segments[1]+archive.SealedExt), "cut off", 0o600)

	st, err := store.Open(ctx, h.paths.DB, storeKey)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := archive.NewIndex(st).File(ctx); err != nil || n != 2 {
		t.Fatalf("File = %d, %v", n, err)
	}
	_ = st.Close()

	if _, err := datamove.Move(ctx, h.options(to, svc)); err != nil {
		t.Fatal(err)
	}
	var got []string
	_ = filepath.WalkDir(stream, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(stream, p)
			got = append(got, rel)
		}
		return err
	})
	want := []string{
		filepath.Join("2026-11-20", h.segments[0]+archive.SealedExt),
		filepath.Join("2026-11-20", h.segments[1]+archive.SealedExt),
		h.segments[2] + archive.SealedExt,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("new disk holds %v, want %v", got, want)
	}
	if after, err := os.Stat(filepath.Join(stream, want[0])); err != nil || !os.SameFile(before, after) {
		t.Fatalf("the earlier copy was copied again instead of moved: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(stream, want[1])); len(b) < 1000 {
		t.Fatalf("the cut-off copy was kept: %d bytes", len(b))
	}
}

// A segment the old disk holds twice (in its stream and its day
// directory) arrives twice: the move removes only its own earlier
// copies, never a path the old disk still has.
func TestAMoveKeepsEveryFileTheOldDiskHas(t *testing.T) {
	h := newOldHive(t, 3)
	stream := filepath.Join(h.archive, "cam_gold", "main")
	name := h.segments[0] + archive.SealedExt
	b, err := os.ReadFile(filepath.Join(stream, name))
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(stream, "2026-11-20", name), string(b), 0o600)
	to := filepath.Join(t.TempDir(), "new")
	if _, err := datamove.Move(context.Background(), h.options(to, &service{})); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{name, filepath.Join("2026-11-20", name)} {
		if _, err := os.Stat(filepath.Join(to, "archive", "cam_gold", "main", rel)); err != nil {
			t.Errorf("%s did not arrive: %v", rel, err)
		}
	}
}

// An earlier copy stays when the segment's current file could not be
// copied (the old disk cannot read it): it is all the new disk has.
func TestAnEarlierCopyStaysWhenTheCurrentFileCannotBeRead(t *testing.T) {
	ctx := context.Background()
	h := newOldHive(t, 3)
	stream := filepath.Join(h.archive, "cam_gold", "main")
	plain := filepath.Join(stream, "2026-11-20_09-00-00-000000_Z.mp4")
	write(t, plain, string(h.plain[h.segments[0]]), 0o600)
	to := filepath.Join(t.TempDir(), "new")
	svc := &service{failSwitch: true}
	if _, err := datamove.Move(ctx, h.options(to, svc)); err == nil {
		t.Fatal("the first run did not report the failed switch")
	}
	earlier := filepath.Join(to, "archive", "cam_gold", "main", filepath.Base(plain))
	if _, err := os.Stat(earlier); err != nil {
		t.Fatalf("the first run did not copy the plain segment: %v", err)
	}
	// The old hive seals it; the old disk cannot read the seal.
	if _, err := archive.SealFile(plain, archivekey.New(filepath.Join(h.paths.Data, "archive-key")).Recipient()); err != nil {
		t.Fatal(err)
	}
	defer datamove.FailReading(func(p string) bool { return strings.HasSuffix(p, filepath.Base(plain)+archive.SealedExt) })()
	res, err := datamove.Move(ctx, h.options(to, svc))
	if err != nil || res.UnreadableSegments != 1 {
		t.Fatalf("Move = %+v, %v; want the seal left behind as unreadable", res, err)
	}
	if _, err := os.Stat(earlier); err != nil {
		t.Fatalf("the earlier copy was removed although nothing replaced it: %v", err)
	}
}
