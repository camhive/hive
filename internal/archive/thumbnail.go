package archive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"filippo.io/age"

	"github.com/camhive/hive/internal/store"
)

// Thumbnails (ADR-0025 decision 4, #205): the JPEG crop of an Event's
// object, kept beside the segment that holds the Event's time as
// ARCHIVE/<camera>/<stream>/<YYYY-MM-DD>/<segment timestamp>.<event id>.jpg[.age].
// The timestamp is the segment's own, so the name alone says which footage
// the thumbnail goes with, and it is always in the segment's day
// directory, also while the segment is still in the stream directory. The
// index has no rows for thumbnails: they are no footage, and their bytes
// are in no footage figure.

// MaxThumbnail is the largest thumbnail the archive takes, in bytes: a
// crop of at most 320 px on its long side is under a tenth of it.
const MaxThumbnail = 256 << 10

// writeLag is how far the engine's file may be behind the Event it
// records: it writes a part a second.
const writeLag = 10 * time.Second

var (
	// ErrInvalidThumbnail means what was given is no thumbnail of an Event.
	ErrInvalidThumbnail = errors.New("archive: invalid thumbnail")
	// ErrNoThumbnail means there is no thumbnail of that Event (any more).
	ErrNoThumbnail = errors.New("archive: no thumbnail")
	// ErrThumbnailStays means a segment is gone but a thumbnail of it could
	// not be deleted; RemoveOrphanThumbnails tries again.
	ErrThumbnailStays = errors.New("archive: a thumbnail of deleted footage stays")
)

var thumbnailRE = regexp.MustCompile(`^(` + fileTimeRE + `)\.([1-9]\d{0,18})\.jpg(\.age)?$`)

// Thumbnail is one thumbnail file.
type Thumbnail struct {
	Camera  string
	Stream  string
	Segment time.Time // start of the segment it lies beside
	Event   int64
	Path    string
}

// ParseThumbnail interprets a thumbnail's path under root. A file of any
// other shape or place, the day directory of another date included, is
// not a thumbnail, and no thumbnail is a segment (ParsePath).
func ParseThumbnail(root, path string) (Thumbnail, bool) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return Thumbnail{}, false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 4 || parts[0] == ".." {
		return Thumbnail{}, false
	}
	return thumbnailIn(filepath.Dir(path), parts[3])
}

// thumbnailIn reads a file name in the day directory
// ARCHIVE/<camera>/<stream>/<YYYY-MM-DD>.
func thumbnailIn(day, name string) (Thumbnail, bool) {
	m := thumbnailRE.FindStringSubmatch(name)
	if m == nil || !strings.HasPrefix(name, filepath.Base(day)+"_") {
		return Thumbnail{}, false
	}
	event, err := strconv.ParseInt(m[2], 10, 64)
	segment, ok := parseFileTime(m[1])
	stream := filepath.Dir(day)
	return Thumbnail{Camera: filepath.Base(filepath.Dir(stream)), Stream: filepath.Base(stream), Segment: segment, Event: event,
		Path: filepath.Join(day, name)}, ok && err == nil
}

// thumbnailsIn lists the thumbnails in a day directory; one that is not
// there holds none.
func thumbnailsIn(day string) ([]Thumbnail, error) {
	entries, err := os.ReadDir(day)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var out []Thumbnail
	for _, e := range entries {
		if t, ok := thumbnailIn(day, e.Name()); ok {
			out = append(out, t)
		}
	}
	return out, nil
}

// thumbnailPath is the plain path of an Event's thumbnail beside seg.
func thumbnailPath(seg Segment, event int64) string {
	return fmt.Sprintf("%s.%d.jpg", strings.TrimSuffix(plainPlace(seg), ".mp4"), event)
}

// plainPlace is where seg's plain file belongs (placed).
func plainPlace(seg Segment) string {
	seg.Path = strings.TrimSuffix(seg.Path, SealedExt)
	return placed(seg)
}

// PutThumbnail stores the thumbnail of an Event beside the segment of the
// stream that holds the time at, replacing an earlier one, also one beside
// another segment of the stream (of a time within a day). While archive
// encryption is on (WithRecipient) it is sealed in memory and written as
// an age stream, never in clear. ErrInvalidThumbnail when event is not an
// Event's id or jpeg not a JPEG of at most MaxThumbnail bytes;
// ErrNoFootage when no segment holds at (never recorded, or deleted
// meanwhile): a thumbnail is not kept without its footage. The segment is
// looked for first and looked at again under the place lock, which is held
// for the write, so it neither moves nor goes until the thumbnail is
// beside it.
func (i *Index) PutThumbnail(ctx context.Context, root, camera, stream string, at time.Time, event int64, jpeg []byte) error {
	if event <= 0 {
		return fmt.Errorf("%w: event id %d", ErrInvalidThumbnail, event)
	}
	if len(jpeg) > MaxThumbnail || !bytes.HasPrefix(jpeg, []byte{0xff, 0xd8, 0xff}) {
		return fmt.Errorf("%w: %d bytes; want a JPEG of at most %d", ErrInvalidThumbnail, len(jpeg), MaxThumbnail)
	}
	to, err := i.recipient()
	if err != nil {
		return fmt.Errorf("archive: thumbnail: %w", err)
	}
	seg, err := i.segmentAt(ctx, root, camera, stream, at)
	if err != nil {
		return err
	}
	earlier, err := NewReader(root, i.open).thumbnailsAround(filepath.Join(root, camera, stream), at)
	if err != nil {
		return err
	}
	i.foundDuring()
	i.place.Lock()
	defer i.place.Unlock()
	if err := i.notDeleted(ctx, seg, at); err != nil {
		return err
	}
	if err := writeThumbnail(thumbnailPath(seg, event), jpeg, to); err != nil {
		return fmt.Errorf("archive: thumbnail: %w", err)
	}
	if err := removeReplaced(earlier, seg, event); err != nil {
		return fmt.Errorf("archive: replaced thumbnail: %w", err)
	}
	return nil
}

// notDeleted is ErrNoFootage when seg is gone, or when at is in a range the
// owner is deleting (ADR-0016): the recording of it may be gone and seg, the
// one before it, which stays, not be known to end before it, and the picture
// must not lie beside that one. The caller holds place, under which
// recordings go; the deletion is in the store before the first of them does.
func (i *Index) notDeleted(ctx context.Context, seg Segment, at time.Time) error {
	if _, err := statSegment(seg); err != nil {
		return err
	}
	pending, err := i.repo.Pending(ctx)
	if err != nil {
		return err
	}
	for _, p := range pending {
		if p.Camera == seg.Camera && Overlaps(at, at, p.From, p.To) {
			return fmt.Errorf("%w: the owner deletes the recordings of %s from %s to %s", ErrNoFootage, seg.Camera, instant(p.From), instant(p.To))
		}
	}
	return nil
}

// removeReplaced removes, of the thumbnails listed, those of the Event that
// lie beside another segment than seg, in either form: they may have been
// sealed since.
func removeReplaced(listed []Thumbnail, seg Segment, event int64) error {
	var failed []error
	for _, t := range listed {
		if t.Event == event && !t.Segment.Equal(seg.Start) {
			plain := strings.TrimSuffix(t.Path, SealedExt)
			failed = append(failed, removeIfThere(plain), removeIfThere(plain+SealedExt))
		}
	}
	return errors.Join(failed...)
}

// segmentAt is the segment file of a stream that holds at, or
// ErrNoFootage, which says what was looked at. It may be filed, sealed or
// deleted as soon as it is found.
func (i *Index) segmentAt(ctx context.Context, root, camera, stream string, at time.Time) (Segment, error) {
	segs, err := NewReader(root, i.open).segments(camera, stream, at, at)
	if err != nil && !errors.Is(err, ErrNoFootage) {
		return Segment{}, err
	}
	next := slices.IndexFunc(segs, func(s Segment) bool { return s.Start.After(at) })
	if next < 0 {
		next = len(segs)
	}
	if next == 0 {
		return Segment{}, noFootage(stream, at, segs, next, time.Time{})
	}
	seg := segs[next-1]
	end, err := i.endOf(ctx, seg)
	if err != nil {
		return Segment{}, err
	}
	// In the hive at is a time.Now (the detector's rule for a keyframe's
	// time), so against the end that endUnread takes from the pass this
	// compares monotonic clocks, which a step of the wall clock does not
	// move; every other end is a wall clock's time.
	if at.After(end) {
		return Segment{}, noFootage(stream, at, segs, next, end)
	}
	return seg, nil
}

// noFootage is ErrNoFootage for a stream at a time that none of segs holds:
// segs[next] is the first that begins after it, and the one before ends at
// end. A next one that begins in the hive's future tells of a clock that
// stepped back.
func noFootage(stream string, at time.Time, segs []Segment, next int, end time.Time) error {
	name := func(k int) string { return filepath.Base(segs[k].Path) }
	end = end.Round(time.Millisecond) // endOf gives the last instant
	switch {
	case len(segs) == 0:
		return fmt.Errorf("%w: no recording of the stream %s from two days before %s to a day after", ErrNoFootage, stream, instant(at))
	case next == 0:
		return fmt.Errorf("%w: the first recording of the stream %s around %s, %s, begins after it", ErrNoFootage, stream, instant(at), name(0))
	case next == len(segs):
		return fmt.Errorf("%w: the last recording of the stream %s before %s, %s, ends at %s", ErrNoFootage, stream, instant(at), name(next-1), instant(end))
	}
	return fmt.Errorf("%w: the last recording of the stream %s before %s, %s, ends at %s; the next, %s, begins after it", ErrNoFootage, stream, instant(at), name(next-1), instant(end), name(next))
}

// instant writes a time for a message.
func instant(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// endOf is when seg's footage ends: the last instant of it if that is known,
// as a deletion that begins where it ends leaves the file (#272). The row says
// it of a closed file that is as the index read it. A file that has changed
// since is not judged by its row, also when that says it is closed: a file
// named ahead of the clock, which stepped back, is the newest of the stream
// and has the one being written taken for closed (#268).
func (i *Index) endOf(ctx context.Context, seg Segment) (time.Time, error) {
	st, err := statSegment(seg)
	if err != nil {
		return time.Time{}, err
	}
	rows, err := i.repo.Range(ctx, seg.Camera, seg.Stream, seg.Start, seg.Start.Add(time.Millisecond))
	if err != nil {
		return time.Time{}, err
	}
	if k := slices.IndexFunc(rows, func(r store.SegmentRow) bool { return r.Start.Equal(seg.Start) }); k >= 0 {
		end := i.endBy(seg, &rows[k], st)
		if rows[k].Complete && end.Equal(seg.Start.Add(rows[k].Duration)) {
			end = end.Add(-1)
		}
		return end, nil
	}
	return i.endBy(seg, nil, st), nil
}

// endBy is endOf for a file that was looked at, and its row (nil: none).
func (i *Index) endBy(seg Segment, row *store.SegmentRow, st fs.FileInfo) time.Time {
	switch {
	case row == nil || row.Bytes != st.Size():
		return i.endUnread(seg, row != nil, st.ModTime())
	case row.Complete && row.Duration > 0:
		return row.Start.Add(row.Duration)
	}
	return st.ModTime().Add(writeLag)
}

// endUnread is when the footage of a file ends that is not as the last pass
// read it, or has no row (known false): with its last write, if its
// modification time has moved since the pass and since the file was made. On
// some file systems it stands still while the file is open (#268), so
// otherwise the footage may reach to where the next pass will have read it,
// and no further: when the passes fail, or the file is one the last pass
// should have seen and has no row of, only its own time is left to go by.
func (i *Index) endUnread(seg Segment, known bool, modified time.Time) time.Time {
	written := modified.Add(writeLag)
	last := i.passed.Load()
	if last == nil || !known && seg.Start.Before(last.began.Add(-writeLag)) {
		return written
	}
	moves := modified.After(last.began) && modified.After(seg.Start.Add(writeLag))
	due := last.done.Add(time.Duration(i.every.Load()) + writeLag)
	if moves || written.After(due) {
		return written
	}
	return due
}

// statSegment looks at seg's file where it lies now, filed or sealed since
// it was listed or not; ErrNoFootage when it is gone. It reads no
// directory and no file.
func statSegment(seg Segment) (fs.FileInfo, error) {
	_, st, err := locate(seg)
	return st, err
}

// locate is statSegment, and says where the file lies.
func locate(seg Segment) (string, fs.FileInfo, error) {
	for _, p := range copiesOf(seg) {
		if st, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
			return p, st, err
		}
	}
	return "", nil, ErrNoFootage
}

// writeThumbnail writes jpeg at plain, or sealed to to at plain+SealedExt,
// through a temp file, and removes the other form; the caller holds place.
func writeThumbnail(plain string, jpeg []byte, to age.Recipient) error {
	out, other := plain, plain+SealedExt
	write := func(w io.Writer) error { _, err := w.Write(jpeg); return err }
	if to != nil {
		out, other = other, out
		write = func(w io.Writer) error { return SealTo(w, bytes.NewReader(jpeg), to) }
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o750); err != nil {
		return err
	}
	tmp := tempOf(out)
	_ = os.Remove(tmp) // a crash's: every write of thumbnails holds place
	err := writeSynced(tmp, write)
	if err == nil {
		err = putTemp(tmp, out)
	}
	if err != nil {
		RemoveEmptyDay(out)
		return err
	}
	return removeIfThere(other)
}

// removeIfThere removes a file that may be gone already.
func removeIfThere(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// sealThumbnails seals the plain thumbnails t holds (stored before
// encryption was switched on) and notes in plain the directories of those
// it could not; it stops with ctx. A file no hive wrote under such a name
// (ErrInvalidThumbnail) is left as it is and logged once.
func (i *Index) sealThumbnails(ctx context.Context, t tree, to age.Recipient, plain map[string]bool) error {
	var failed []error
	foreign := i.foreignLeft(t)
	defer func() { i.foreign = foreign }()
	for _, f := range t.thumbs {
		if f.temp || IsSealed(f.Path) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		err := i.sealThumbnail(f.Path, to)
		if errors.Is(err, ErrInvalidThumbnail) {
			if foreign[f.Path] = true; !i.foreign[f.Path] {
				i.log.Warn("not sealed: no thumbnail of this hive; it stays as it is and goes with its footage", "path", f.Path, "err", err)
			}
			continue
		}
		if err != nil {
			plain[filepath.Dir(f.Path)] = true
			failed = append(failed, fmt.Errorf("archive: seal %s: %w", f.Path, err))
		}
	}
	return errors.Join(failed...)
}

// foreignLeft are the files logged before in the day directories t left
// unread.
func (i *Index) foreignLeft(t tree) map[string]bool {
	left := map[string]bool{}
	for p := range i.foreign {
		if t.left[filepath.Dir(p)] {
			left[p] = true
		}
	}
	return left
}

// sealThumbnail seals one plain thumbnail; one deleted since the listing
// is fine. Only a regular file of at most MaxThumbnail bytes is one
// (ErrInvalidThumbnail): place is not held for reading anything larger.
func (i *Index) sealThumbnail(path string, to age.Recipient) error {
	i.place.Lock()
	defer i.place.Unlock()
	st, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !st.Mode().IsRegular() || st.Size() > MaxThumbnail:
		return fmt.Errorf("%w: %s, %d bytes", ErrInvalidThumbnail, st.Mode(), st.Size())
	}
	_ = os.Remove(tempOf(path + SealedExt)) // a crash's, as in writeThumbnail
	_, err = SealFile(path, to)
	return err
}

// thumbnailsOf are the thumbnails beside seg, sealed or not.
func thumbnailsOf(seg Segment) ([]string, error) {
	all, err := thumbnailsIn(filepath.Dir(plainPlace(seg)))
	var out []string
	for _, t := range all {
		if t.Segment.Equal(seg.Start) {
			out = append(out, t.Path)
		}
	}
	return out, err
}

// thumbnailFile is a thumbnail a reconcile or the sealer found, or the
// temp file of a write of one: a crash's, or in progress under place.
type thumbnailFile struct {
	Thumbnail
	temp bool
}

// parseThumbnailFile is ParseThumbnail that knows the temp files too.
func parseThumbnailFile(root, path string) (thumbnailFile, bool) {
	dir, name := filepath.Split(path)
	inner, dotted := strings.CutPrefix(name, ".")
	final, temp := strings.CutSuffix(inner, tempExt)
	if !dotted || !temp {
		final = name
	}
	t, ok := ParseThumbnail(root, filepath.Join(dir, final))
	t.Path = path // the temp file's own
	return thumbnailFile{Thumbnail: t, temp: dotted && temp}, ok
}

// noteOrphans keeps the thumbnails a pass found without a segment among
// segs, the temp files, and those noted before in the day directories the
// pass left unread.
func (i *Index) noteOrphans(t tree, segs []Segment) {
	held := make(map[segKey]bool, len(segs))
	for _, s := range segs {
		held[key(s.Camera, s.Stream, s.Start)] = true
	}
	orphans := map[string]thumbnailFile{}
	for _, f := range t.thumbs {
		if f.temp || !held[key(f.Camera, f.Stream, f.Segment)] {
			orphans[f.Path] = f
		}
	}
	i.strayMu.Lock()
	defer i.strayMu.Unlock()
	for p, f := range i.orphans {
		if t.left[filepath.Dir(p)] {
			orphans[p] = f
		}
	}
	i.orphans = orphans
}

// RemoveOrphanThumbnails deletes with remove the thumbnails the last
// reconcile found without their segment (deleted by hand, or by an older
// hive, which does not know them) and what a crash left of writing one.
// Each is looked at again first, under the place lock: one whose segment
// is there after all stays. It returns how many it deleted.
func (i *Index) RemoveOrphanThumbnails(remove func(path string) error) (int, error) {
	n := 0
	var failed []error
	for _, f := range i.notedOrphans() {
		gone, err := i.removeOrphan(f, remove)
		if err != nil {
			failed = append(failed, err)
		}
		if gone {
			n++
		}
	}
	return n, errors.Join(failed...)
}

func (i *Index) notedOrphans() []thumbnailFile {
	i.strayMu.Lock()
	defer i.strayMu.Unlock()
	out := make([]thumbnailFile, 0, len(i.orphans))
	for _, f := range i.orphans {
		out = append(out, f)
	}
	return out
}

// removeOrphan deletes one noted orphan and forgets it unless that failed.
func (i *Index) removeOrphan(f thumbnailFile, remove func(path string) error) (bool, error) {
	i.place.Lock()
	defer i.place.Unlock()
	var err error
	stays := !f.temp && hasSegment(f.Thumbnail)
	if !stays {
		if err = remove(f.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
	}
	i.strayMu.Lock()
	defer i.strayMu.Unlock()
	delete(i.orphans, f.Path)
	return !stays && err == nil, nil
}

// hasSegment says whether a file of the segment t lies beside is there,
// or may be: only a file known to be missing is gone.
func hasSegment(t Thumbnail) bool {
	dir, name := filepath.Split(t.Path)
	stem, _, _ := strings.Cut(name, ".")
	_, err := statSegment(Segment{Stream: t.Stream, Path: filepath.Join(dir, stem+".mp4")})
	return !errors.Is(err, ErrNoFootage)
}

// Thumbnail reads the thumbnail of an Event at (any time of its) through
// the reader's opener: ErrLocked while it is sealed and the archive
// locked, ErrNoThumbnail when there is none, or none any more, and
// ErrInvalidThumbnail for a file the hive did not write: larger than any
// of its own, or a link, which may lead out of the archive. A plain
// one (stored before encryption was switched on, not sealed yet) reads
// also while the archive is locked, as a plain segment does: whoever
// serves thumbnails must refuse while it is locked before asking for one,
// as playback does (hiveapp's archiveLocked).
func (r *Reader) Thumbnail(camera, stream string, at time.Time, event int64) ([]byte, error) {
	t, err := r.findThumbnail(camera, stream, at, event)
	if err != nil {
		return nil, err
	}
	var jpeg []byte
	err = unharmed(r.log, &t.Path, func() (err error) {
		jpeg, err = r.readThumbnail(t)
		return err
	})
	return jpeg, err
}

func (r *Reader) readThumbnail(t Thumbnail) ([]byte, error) {
	f, err := r.openThumbnail(t)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoThumbnail // deleted since the listing
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if f.Size() > MaxThumbnail {
		return nil, fmt.Errorf("%w: %s holds %d bytes", ErrInvalidThumbnail, t.Path, f.Size())
	}
	jpeg := make([]byte, f.Size())
	if err := readAt(f, jpeg, 0); err != nil {
		return nil, fmt.Errorf("archive: %s: %w", t.Path, err)
	}
	return jpeg, nil
}

// openThumbnail opens t through the reader's opener, only if it is a
// regular file.
func (r *Reader) openThumbnail(t Thumbnail) (SegmentFile, error) {
	st, err := os.Lstat(t.Path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is %s", ErrInvalidThumbnail, t.Path, st.Mode())
	}
	return r.open(Segment{Camera: t.Camera, Stream: t.Stream, Start: t.Segment, Path: t.Path})
}

// findThumbnail looks for an Event's thumbnail around at; the sealed file
// wins over a plain leftover.
func (r *Reader) findThumbnail(camera, stream string, at time.Time, event int64) (Thumbnail, error) {
	if !plainName(camera) || !plainName(stream) {
		return Thumbnail{}, ErrNoThumbnail
	}
	all, err := r.thumbnailsAround(filepath.Join(r.root, camera, stream), at)
	if err != nil {
		return Thumbnail{}, err
	}
	var found Thumbnail
	for _, t := range all {
		if t.Event == event && !IsSealed(found.Path) {
			found = t
		}
	}
	if found.Path == "" {
		return found, ErrNoThumbnail
	}
	return found, nil
}

// thumbnailsAround lists the thumbnails in a stream's day directories that
// can hold the segment of the time at.
func (r *Reader) thumbnailsAround(stream string, at time.Time) ([]Thumbnail, error) {
	_, days, err := r.list(stream)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var out []Thumbnail
	for _, d := range around(days, at, at) {
		in, err := thumbnailsIn(filepath.Join(stream, d))
		if err != nil {
			return nil, err
		}
		out = append(out, in...)
	}
	return out, nil
}
