package archive

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/camhive/hive/internal/store"
)

// What a deletion finds (#281). It goes by the files: the index reads the
// archive once a minute, so a recording that began since has no row, and the
// row of the one being written ends where the last pass read it. The rows
// only spare reading the files they describe.

// Held is a recording as it is on the disk now. Its Duration is that of its
// footage or, where that is not known, the longest it can be.
type Held struct {
	Segment
	Writing bool // the engine may still write it
	// First is when this hive first saw the file, by its own clock (Now);
	// zero for one it knows from an earlier run or a settled row.
	First time.Time
}

// Now is the index's clock, by which it knows since when a file is there and
// whether it is written; a step of the wall clock does not move its
// differences.
func (i *Index) Now() time.Time { return i.now() }

// NameOf names seg's file under its camera's directory, plain or sealed the
// same; Named finds it by that, wherever it is filed or sealed since.
func NameOf(root string, seg Segment) string {
	rel, err := filepath.Rel(filepath.Join(root, seg.Camera), strings.TrimSuffix(seg.Path, SealedExt))
	if err != nil {
		return seg.Path // of another volume: no file of root
	}
	return filepath.ToSlash(rel)
}

// Named is what is left on the disk of a camera's files by those names,
// however the clock stands now. One that is closed and whose footage is over
// before from is left out: while it was written that could not be told.
func (i *Index) Named(ctx context.Context, root, camera string, names []string, from time.Time) ([]Held, error) {
	files := map[string][]Segment{} // by stream
	for _, n := range names {
		if seg, ok := ParsePath(root, filepath.Join(root, camera, filepath.FromSlash(n))); ok {
			files[seg.Stream] = append(files[seg.Stream], seg)
		}
	}
	var out []Held
	for _, stream := range slices.Sorted(maps.Keys(files)) {
		segs := files[stream]
		slices.SortFunc(segs, func(a, b Segment) int { return a.Start.Compare(b.Start) })
		segs = slices.CompactFunc(segs, func(a, b Segment) bool { return a.Start.Equal(b.Start) }) // named before and after it was filed
		rows, err := i.rowsByKey(ctx, camera, stream, segs[0].Start.Add(-time.Millisecond), segs[len(segs)-1].Start.Add(time.Millisecond))
		if err != nil {
			return nil, err
		}
		for _, seg := range segs {
			row := rows[key(camera, stream, seg.Start)]
			if h, ok := i.hold(seg, row, time.Time{}, from); ok && (h.Writing || !i.overBefore(h.Segment, row, from)) {
				out = append(out, h)
			}
		}
	}
	return out, nil
}

// overBefore says that a closed file's footage is known to end before from.
func (i *Index) overBefore(seg Segment, row *store.SegmentRow, from time.Time) bool {
	if !seg.Start.Before(from) {
		return false
	}
	d := i.knownLength(seg, row)
	return d > 0 && !seg.Start.Add(d).After(from)
}

// knownLength is how long a file's footage is: as its row says that read it
// as it is, or as the file does; 0 when neither can tell.
func (i *Index) knownLength(seg Segment, row *store.SegmentRow) time.Duration {
	if row != nil && row.Duration > 0 && read(*row, seg) {
		return row.Duration
	}
	return i.lengthOf(i.log, seg)
}

// Overlaps says whether footage from a to b begins in [from, to) or reaches
// into it; a zero from is the beginning of the archive.
func Overlaps(a, b, from, to time.Time) bool {
	return a.Before(to) && (!a.Before(from) || b.After(from))
}

// Cameras lists the cameras that have a directory under root, sorted.
// ErrRootMissing when there is none although the index has rows: the
// archive's disk is not there (#172).
func (i *Index) Cameras(ctx context.Context, root string) ([]string, error) {
	cams, err := subdirs(root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %w", ErrRootMissing, err)
	}
	if len(cams) > 0 {
		return cams, nil
	}
	u, err := i.repo.Usage(ctx)
	if err != nil {
		return nil, err
	}
	if u.Segments > 0 {
		return nil, fmt.Errorf("%w: %s holds no camera while the index has %d segments", ErrRootMissing, root, u.Segments)
	}
	return nil, nil
}

// subdirs names the directories in dir.
func subdirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out, err
}

// Holding is every recording of a camera, in all its streams, whose footage
// overlaps [from, to), by stream and oldest first. It never waits for a
// reconcile. It lists the stream directories and of the day directories
// those around the range, and looks only at the files that no settled row
// describes.
func (i *Index) Holding(ctx context.Context, root, camera string, from, to time.Time) ([]Held, error) {
	streams, err := subdirs(filepath.Join(root, camera))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("archive: %w", err)
	}
	var out []Held
	for _, s := range streams {
		held, err := i.holdingStream(ctx, root, camera, s, from, to)
		if err != nil {
			return nil, err
		}
		out = append(out, held...)
	}
	return out, nil
}

func (i *Index) holdingStream(ctx context.Context, root, camera, stream string, from, to time.Time) ([]Held, error) {
	files, err := i.filesAround(root, camera, stream, from, to)
	if err != nil {
		return nil, err
	}
	byKey, err := i.rowsByKey(ctx, camera, stream, from.Add(-maxSegment), to)
	if err != nil {
		return nil, err
	}
	var out []Held
	for _, f := range append(followed(files), elsewhere(byKey, files)...) {
		if !Overlaps(f.Start, f.Start.Add(maxSegment), from, to) {
			continue
		}
		h, ok := i.hold(f.Segment, byKey[key(camera, stream, f.Start)], f.next, from)
		if ok && Overlaps(h.Start, h.Start.Add(h.Duration), from, to) {
			out = append(out, h)
		}
	}
	return out, nil
}

// rowsByKey is the index's rows of a stream in [from, to).
func (i *Index) rowsByKey(ctx context.Context, camera, stream string, from, to time.Time) (map[segKey]*store.SegmentRow, error) {
	rows, err := i.repo.Range(ctx, camera, stream, from, to)
	if err != nil {
		return nil, err
	}
	out := make(map[segKey]*store.SegmentRow, len(rows))
	for k := range rows {
		out[key(camera, stream, rows[k].Start)] = &rows[k]
	}
	return out, nil
}

// listedFile is a file and when the next one of its stream begins (zero:
// there is none, or it is not known).
type listedFile struct {
	Segment
	next time.Time
}

// followed is a stream's files, oldest first, each with the next one's start.
func followed(files []Segment) []listedFile {
	out := make([]listedFile, len(files))
	for k, f := range files {
		out[k].Segment = f
		if k > 0 {
			out[k-1].next = f.Start
		}
	}
	return out
}

// elsewhere is the files that rows describe and the listing has not: put by
// hand into the directory of a day far from their own.
func elsewhere(rows map[segKey]*store.SegmentRow, files []Segment) []listedFile {
	listed := make(map[segKey]bool, len(files))
	for _, f := range files {
		listed[key(f.Camera, f.Stream, f.Start)] = true
	}
	var out []listedFile
	for k, r := range rows {
		if listed[k] {
			continue
		}
		seg := fromRow(*r)
		if _, err := statSegment(seg); !errors.Is(err, ErrNoFootage) {
			out = append(out, listedFile{Segment: seg})
		}
	}
	slices.SortFunc(out, func(a, b listedFile) int { return a.Start.Compare(b.Start) })
	return out
}

// filesAround lists a stream's files around [from, to), oldest first. It
// holds place: no file is filed or sealed, and so missed, while it reads.
func (i *Index) filesAround(root, camera, stream string, from, to time.Time) ([]Segment, error) {
	i.place.Lock()
	defer i.place.Unlock()
	files, err := NewReader(root, i.open).segments(camera, stream, from, to)
	if errors.Is(err, ErrNoFootage) {
		return nil, nil
	}
	return files, err
}

// hold is a file with what is known of it: from its row (nil: none), else
// from the file. next is when the following file of its stream begins (zero:
// there is none). False: the file is gone.
func (i *Index) hold(file Segment, row *store.SegmentRow, next, from time.Time) (Held, bool) {
	seg := file
	if row != nil {
		if seg = fromRow(*row); settledInDay(*row) {
			return Held{Segment: seg}, true
		}
	}
	h := Held{Segment: seg, Writing: i.Writing(seg), First: i.watch.firstOf(seg)}
	path, st, err := locate(seg)
	if errors.Is(err, ErrNoFootage) {
		return Held{}, false
	}
	now := i.now()
	end := now
	if err == nil { // else it is there, and no more is known
		h.Path, h.Bytes = path, st.Size()
		if by := i.endBy(h.Segment, row, st); by.Before(end) {
			end = by
		}
		if h.Writing {
			if end = i.openEnd(h.Segment, end, from); end.After(now) {
				end = now
			}
		} else {
			end = i.closedEnd(h.Segment, row, end, next, from)
		}
	}
	h.Duration = max(0, end.Sub(h.Start))
	return h, true
}

// openEnd is where the footage of a file that may still be written ends: at
// said, by its times and its row. When that is before from, the file is read
// too: on some file systems the modification time stands still while a file
// is open (#268), and before the first index pass nothing else tells.
func (i *Index) openEnd(seg Segment, said, from time.Time) time.Time {
	if seg.Start.Before(from) && !said.After(from) {
		if read := seg.Start.Add(i.lengthOf(i.log, seg) + writeLag); read.After(said) {
			return read
		}
	}
	return said
}

// closedEnd is where the footage of a closed file ends, by at the latest: as
// its row says, or as the file does. Where it ends matters exactly only when
// it began before from; only then is the file read, so that a range takes no
// recording that ends before it, and every one that plays in it, also after
// its last write (#272: decode times can jump ahead). One that cannot be read ends when the next
// one begins: the engine writes one file of a stream at a time.
func (i *Index) closedEnd(seg Segment, row *store.SegmentRow, by, next, from time.Time) time.Time {
	if row != nil && row.Duration > 0 && read(*row, seg) {
		return seg.Start.Add(row.Duration)
	}
	if seg.Start.Before(from) {
		if d := i.lengthOf(i.log, seg); d > 0 {
			return seg.Start.Add(d)
		}
	}
	if next.After(seg.Start) && next.Before(by) {
		return next
	}
	return by
}

// settledInDay says a row needs no look at its file: day directories hold
// closed segments only, which do not change (unchangedSince).
func settledInDay(r store.SegmentRow) bool {
	return r.Complete && r.Duration > 0 && isDay(filepath.Base(filepath.Dir(r.Path)))
}

// lengthOf reads how long a closed file's footage is, from its headers only
// and up to the first one that is damaged; 0 when that cannot be read (not
// MP4, or sealed and the archive locked).
func (i *Index) lengthOf(log *slog.Logger, seg Segment) (d time.Duration) {
	err := unharmed(log, &seg.Path, func() error {
		f, err := i.open(seg)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		d, err = lengthByHeaders(f)
		return err
	})
	if err != nil && !errors.Is(err, ErrDamaged) {
		return 0
	}
	return d
}
