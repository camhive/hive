package archivekey_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/archivekey"
)

// A missing file is not a locked archive: whatever the vault's state, a
// segment that is neither where it was listed nor sealed there is missing,
// so the reader can look for it in its day directory (ADR-0009, #173).
func TestAMissingSegmentIsNotALockedArchive(t *testing.T) {
	locked := t.TempDir()
	if err := archivekey.New(locked).Enable(pass); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "2026-11-16_08-00-00-000000_+0100.mp4")
	for name, v := range map[string]*archivekey.Vault{"off": archivekey.New(t.TempDir()), "locked": archivekey.New(locked)} {
		for _, path := range []string{missing, missing + archive.SealedExt} {
			if _, err := v.Open(path); !errors.Is(err, fs.ErrNotExist) || errors.Is(err, archive.ErrLocked) {
				t.Errorf("%s: open %s: %v, want not exist", name, filepath.Base(path), err)
			}
		}
	}
}

// A span plays a segment that was filed into its day directory between
// the reader's listing and its opening, through the hive's own opener.
func TestASpanPlaysASegmentFiledAsItIsOpened(t *testing.T) {
	src := filepath.Join("..", "archive", "testdata", "recording", "cam_gold", "main")
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	stream := filepath.Join(root, "cam_gold", "main")
	if err := os.MkdirAll(stream, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stream, e.Name()), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	first, ok := archive.ParsePath(root, filepath.Join(stream, entries[0].Name()))
	if !ok {
		t.Fatal("fixture name does not parse")
	}
	v := archivekey.New(t.TempDir()) // encryption off, the default
	fileFirst := func(seg archive.Segment) (archive.SegmentFile, error) {
		if _, err := os.Stat(seg.Path); err == nil && filepath.Dir(seg.Path) == stream {
			day := filepath.Join(stream, filepath.Base(seg.Path)[:10])
			if err := os.MkdirAll(day, 0o750); err != nil {
				return nil, err
			}
			if err := os.Rename(seg.Path, filepath.Join(day, filepath.Base(seg.Path))); err != nil {
				return nil, err
			}
		}
		return v.OpenSegment(seg)
	}
	r := archive.NewReader(root, fileFirst)
	body, err := r.Span(context.Background(), "cam_gold", "main", first.Start, 4*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = body.Close() }()
	if n, err := io.Copy(io.Discard, body); err != nil || n == 0 {
		t.Fatalf("span: %d bytes, %v", n, err)
	}
}
