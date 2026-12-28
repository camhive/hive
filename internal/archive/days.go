package archive

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/camhive/hive/internal/store"
)

// A directory per day (ADR-0009 addendum, #173): a closed segment lives in
// ARCHIVE/<camera>/<stream>/<YYYY-MM-DD>/, the date in its file name. The
// engine keeps writing the stream directory; the hive files each closed
// segment into its day directory. The day directory is a shard, never a
// source of truth: a segment is read from its name wherever it lies.

// dayLayout names a day directory.
const dayLayout = "2006-01-02"

var dayRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// isDay says whether a directory name is a day directory's.
func isDay(name string) bool { return dayRE.MatchString(name) }

// placed is where a segment belongs: the day directory named by the date
// its file name starts with (the hive's local date at its start), in its
// stream directory. A path that is not a segment's stays where it is.
func placed(seg Segment) string {
	name := filepath.Base(seg.Path)
	if !fileNameRE.MatchString(name) {
		return seg.Path
	}
	stream := filepath.Dir(seg.Path)
	if filepath.Base(stream) != seg.Stream {
		stream = filepath.Dir(stream) // it lies in a day directory now
	}
	return filepath.Join(stream, name[:len(dayLayout)], name)
}

// RemoveEmptyDay removes the day directory a deleted segment lay in when
// that left it empty; a directory that still holds anything stays.
func RemoveEmptyDay(segmentPath string) {
	if dir := filepath.Dir(segmentPath); isDay(filepath.Base(dir)) {
		_ = os.Remove(dir) // fails on a directory that is not empty, as it should
	}
}

// RemoveFile deletes every copy of a segment: its file wherever the hive
// has put it since its row was read (where the row says, or in its stream
// or day directory, plain or sealed) and the second copies the last
// reconcile found of it. It holds the lock under which files are filed
// and sealed, which is never held across reading a file, so nothing moves
// while it looks and it never waits for a reconcile's reading.
// fs.ErrNotExist means no copy was there; any other failure to remove one
// is an error, returned with the first path it did delete ("" for none),
// so a caller can tell a segment that went from one that stayed. remove
// deletes one path and fails with fs.ErrNotExist when there is nothing
// there. The segment's thumbnails go first, so that a crash in between
// leaves footage without its thumbnail and never the reverse; one that
// cannot go does not keep the footage: when no file of the segment is
// left but a thumbnail is, the error is ErrThumbnailStays.
func (i *Index) RemoveFile(seg Segment, remove func(path string) error) (string, error) {
	i.place.Lock()
	defer i.place.Unlock()
	thumbs, listErr := thumbnailsOf(seg)
	_, thumbErr := removeEach(thumbs, remove)
	copies := copiesOf(seg)
	for _, p := range copies {
		delete(i.stuck, p)
	}
	removed, err := removeEach(append(copies, i.takeStrays(seg)...), remove)
	thumbErr = errors.Join(listErr, thumbErr)
	switch {
	case err != nil:
		return removed, errors.Join(err, thumbErr)
	case thumbErr != nil:
		return removed, fmt.Errorf("%w: %w", ErrThumbnailStays, thumbErr)
	case removed == "":
		return "", fs.ErrNotExist
	}
	return removed, nil
}

// StaysError is a file that could not be removed.
type StaysError struct {
	Path string
	Err  error
}

func (e *StaysError) Error() string { return e.Err.Error() }
func (e *StaysError) Unwrap() error { return e.Err }

// removeEach deletes paths with remove, those that are there: the first
// it deleted ("" for none), and every failure (StaysError).
func removeEach(paths []string, remove func(path string) error) (first string, err error) {
	var failed []error
	for _, p := range paths {
		err := remove(p)
		switch {
		case err == nil && first == "":
			first = p
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			failed = append(failed, &StaysError{Path: p, Err: err})
		}
	}
	return first, errors.Join(failed...)
}

// copiesOf are the places a segment's file can be from its row's path:
// in its stream directory or its day directory, plain or sealed.
func copiesOf(seg Segment) []string {
	day := plainPlace(seg)
	seg.Path = strings.TrimSuffix(seg.Path, SealedExt)
	flat := filepath.Join(filepath.Dir(filepath.Dir(day)), filepath.Base(day))
	var out []string
	for _, p := range []string{seg.Path, flat, day} {
		for _, q := range []string{p, p + SealedExt} {
			if !slices.Contains(out, q) {
				out = append(out, q)
			}
		}
	}
	return out
}

// tree is one read of the archive.
type tree struct {
	segs   []Segment            // the segment files read, with their sizes
	thumbs []thumbnailFile      // the thumbnails in the day directories read
	days   map[string]time.Time // every day directory seen, with its modification time
	left   map[string]bool      // day directories left unread: unchanged since they were last read
}

// readTree reads the archive under root: every camera's stream
// directories, and the day directories in them that unchanged does not
// say are unchanged (nil: all of them).
func (i *Index) readTree(root string, unchanged func(dir string, mod time.Time) bool) (tree, error) {
	t := tree{days: map[string]time.Time{}, left: map[string]bool{}}
	if st, err := os.Stat(root); err != nil {
		return t, fmt.Errorf("%w: %w", ErrRootMissing, err)
	} else if !st.IsDir() {
		return t, fmt.Errorf("%w: %s: %w", ErrRootMissing, root, syscall.ENOTDIR)
	}
	cams, err := i.readDir(root)
	if err != nil {
		return t, fmt.Errorf("archive: scan %s: %w", root, err)
	}
	for _, c := range cams {
		if !c.IsDir() {
			continue
		}
		if err := i.readCamera(root, filepath.Join(root, c.Name()), unchanged, &t); err != nil {
			return t, fmt.Errorf("archive: scan %s: %w", root, err)
		}
	}
	return t, nil
}

// readCamera reads one camera's stream directories.
func (i *Index) readCamera(root, dir string, unchanged func(string, time.Time) bool, t *tree) error {
	streams, err := i.readDir(dir)
	if err != nil {
		return err
	}
	for _, s := range streams {
		if !s.IsDir() {
			continue
		}
		if err := i.readStream(root, filepath.Join(dir, s.Name()), unchanged, t); err != nil {
			return err
		}
	}
	return nil
}

// readStream reads one stream directory and the day directories in it.
func (i *Index) readStream(root, dir string, unchanged func(string, time.Time) bool, t *tree) error {
	entries, err := i.readDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		switch {
		case !e.IsDir():
			t.add(root, path, e)
		case isDay(e.Name()):
			if err := i.readDay(root, path, e, unchanged, t); err != nil {
				return err
			}
		}
	}
	return nil
}

// readDay reads one day directory, unless unchanged says it is; one gone
// since the listing (retention emptied it) holds nothing.
func (i *Index) readDay(root, dir string, e fs.DirEntry, unchanged func(string, time.Time) bool, t *tree) error {
	info, err := e.Info()
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if unchanged != nil && unchanged(dir, info.ModTime()) {
		t.days[dir], t.left[dir] = info.ModTime(), true
		return nil
	}
	files, err := i.readDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	t.days[dir] = info.ModTime()
	for _, f := range files {
		if !f.IsDir() {
			t.add(root, filepath.Join(dir, f.Name()), f)
		}
	}
	return nil
}

// add takes a segment file with its size, or a thumbnail; other files,
// and segments gone since the listing, are neither.
func (t *tree) add(root, path string, e fs.DirEntry) {
	if f, ok := parseThumbnailFile(root, path); ok {
		t.thumbs = append(t.thumbs, f)
		return
	}
	seg, ok := ParsePath(root, path)
	if !ok {
		return
	}
	info, err := e.Info()
	if err != nil {
		return
	}
	seg.Bytes = info.Size()
	t.segs = append(t.segs, seg)
}

// found is every segment the tree holds: the files read, and for the day
// directories left unread the rows that describe them.
func (t tree) found(rows []store.SegmentRow) []Segment {
	out := t.segs
	for _, r := range rows {
		if t.left[filepath.Dir(r.Path)] { // settled: what matching reads of it, without the activity profile
			out = append(out, Segment{Camera: r.Camera, Stream: r.Stream, Start: r.Start, Duration: r.Duration, Bytes: r.Bytes,
				Path: r.Path, Complete: r.Complete, Analysis: r.Analysis})
		}
	}
	return out
}

// granularity is the coarsest directory timestamp a file system keeps
// (FAT: 2 seconds). A directory modified this close to its reading may
// change again within the same timestamp, so it is read again next time.
const granularity = 2 * time.Second

// unchangedSince says which day directories a reconcile may leave
// unread: the ones read before at the same modification time, none of
// whose rows waits to be read again.
func (i *Index) unchangedSince(rows []store.SegmentRow) func(string, time.Time) bool {
	pending := map[string]bool{}
	for _, r := range rows {
		if !r.Complete || r.Analysis != AnalysisVersion {
			pending[filepath.Dir(r.Path)] = true
		}
	}
	return func(dir string, mod time.Time) bool {
		last, ok := i.days[dir]
		return ok && last.Equal(mod) && !pending[dir]
	}
}

// daysWithout is what a pass leaves for the next one: the modification
// time of every day directory it left unread, or read and found without
// a directory of held (nil: none), unless it was modified within
// granularity of the reading.
func daysWithout(t tree, held map[string]bool, began time.Time) map[string]time.Time {
	days := make(map[string]time.Time, len(t.days))
	for dir, mod := range t.days {
		if t.left[dir] || !held[dir] && mod.Before(began.Add(-granularity)) {
			days[dir] = mod
		}
	}
	return days
}

// File moves every closed segment that is not in its day directory into
// it: a rename, never a copy or a delete, and the row takes the new path.
// The newest segment of each stream stays, where the recording watchdog
// looks for it (Newest), and so does any file the engine may still write
// (Writing). A file already at the
// destination is never replaced, and a sealed segment waits while its
// plain leftover lies beside it. One day directory at a time under the
// index lock, synced before its rows change; it stops with ctx. Running
// it again, or after a crash, finishes what is left. It returns how many
// segments it moved.
func (i *Index) File(ctx context.Context) (int, error) {
	n, _, err := i.file(ctx)
	return n, err
}

// file is File, and says how many segments it left where they are.
func (i *Index) file(ctx context.Context) (moved, left int, err error) {
	rows, err := i.repo.All(ctx)
	if err != nil {
		return 0, 0, err
	}
	byDay := misplaced(rows)
	days := make([]string, 0, len(byDay))
	for d := range byDay {
		days = append(days, d)
		left += len(byDay[d])
	}
	sort.Strings(days)
	var failed []error
	for _, d := range days {
		if err := ctx.Err(); err != nil {
			return moved, left - moved, err
		}
		n, err := i.fileDay(ctx, d, byDay[d])
		moved += n
		if err != nil {
			failed = append(failed, err)
		}
	}
	return moved, left - moved, errors.Join(failed...)
}

// misplaced groups by day directory the segments to move there: every
// one not in its place but the newest of its stream.
func misplaced(rows []store.SegmentRow) map[string][]Segment {
	segs := make([]Segment, len(rows))
	for k, r := range rows {
		segs[k] = fromRow(r)
	}
	newest := newestOfStreams(segs)
	out := map[string][]Segment{}
	for k, seg := range segs {
		if to := placed(seg); to != seg.Path && newest[streamKey(seg)] != k {
			out[filepath.Dir(to)] = append(out[filepath.Dir(to)], seg)
		}
	}
	return out
}

// fileDay moves segs into their day directory dir.
func (i *Index) fileDay(ctx context.Context, dir string, segs []Segment) (int, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return 0, fmt.Errorf("archive: day directory: %w", err)
	}
	var moved []Segment
	from := map[string]bool{}
	var failed []error
	for _, seg := range segs {
		to := filepath.Join(dir, filepath.Base(seg.Path))
		ok, err := i.fileOne(seg, to)
		if err != nil {
			failed = append(failed, err)
		}
		if ok {
			from[filepath.Dir(seg.Path)] = true
			seg.Path = to
			moved = append(moved, seg)
		}
	}
	if len(moved) > 0 {
		syncDir(dir)
		for d := range from {
			syncDir(d)
		}
	}
	for _, seg := range moved {
		if err := i.repo.SetPath(ctx, seg.Camera, seg.Stream, seg.Start, seg.Path); err != nil {
			return len(moved), errors.Join(append(failed, err)...)
		}
	}
	return len(moved), errors.Join(failed...)
}

// fileOne renames one segment to to; false when it stays where it is.
func (i *Index) fileOne(seg Segment, to string) (bool, error) {
	i.place.Lock()
	defer i.place.Unlock()
	if ok, err := i.ready(seg); !ok || err != nil {
		return false, err
	}
	// Nothing else writes a day directory while the hive runs (move-data
	// runs with the hive stopped), so between this check and the rename
	// only a copy by hand could appear there; rename would replace it.
	if _, err := os.Lstat(to); err == nil {
		i.log.Warn("a segment is in its day directory already; this copy stays where it is", "path", seg.Path, "day", to)
		return false, nil
	}
	err := os.Rename(seg.Path, to)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil // removed by hand since the rows were read
	case err != nil:
		return false, fmt.Errorf("archive: file %s: %w", seg.Path, err)
	}
	i.watch.move(seg.Path, to)
	i.freed(seg.Path, "filed")
	return true, nil
}

// ready says whether a segment can be filed now: its file is there, neither
// the engine is writing it nor the index reading it, and no plain leftover of
// its seal lies beside it (the sealer removes that first).
func (i *Index) ready(seg Segment) (bool, error) {
	_, err := os.Lstat(seg.Path)
	switch {
	case i.busy(seg.Path):
		return false, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil // deleted or sealed since the rows were read
	case err != nil:
		return false, fmt.Errorf("archive: file %s: %w", seg.Path, err)
	case seg.Sealed():
		_, err := os.Lstat(strings.TrimSuffix(seg.Path, SealedExt))
		return err != nil, nil
	}
	return !i.Writing(seg), nil
}
