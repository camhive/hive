// Package archive is the hive's view of recorded video (ADR-0009): fMP4
// segments written by the video engine under ARCHIVE/<camera>/<stream>/,
// indexed in SQLite for calendar and timeline queries, and reconciled
// against the filesystem because files are the truth.
package archive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"filippo.io/age"

	"github.com/camhive/hive/internal/store"
)

// Segment is one recorded file.
type Segment struct {
	Camera   string
	Stream   string
	Start    time.Time
	Duration time.Duration // 0 when unknown (file still open or unparsable)
	Bytes    int64
	Path     string
	Complete bool      // no longer written (writing.go), and not the newest file of its stream
	Analysis int       // AnalysisVersion of the reading that filled it; 0 when unread
	Activity *Activity // profile for the timeline; nil when unread or without video
}

// MediaMTX writes <YYYY-MM-DD_HH-MM-SS-ffffff_±HHMM>.mp4 from our recordPath
// template, in the hive's local time with the UTC offset appended. Names
// without an offset (older recordings) are read as UTC. Go layouts cannot
// express "-ffffff", so the name is parsed by hand. A sealed segment
// (ADR-0019) has SealedExt appended.
const fileNameLayout = "2006-01-02_15-04-05"

// fileTimeRE is the timestamp a segment's name starts with; a thumbnail's
// name repeats its segment's (thumbnail.go).
const fileTimeRE = `\d{4}-\d{2}-\d{2}_\d{2}-\d{2}-\d{2}-\d{6}(?:_(?:Z|[+-]\d{4}))?`

var fileNameRE = regexp.MustCompile(`^` + fileTimeRE + `\.mp4(\.age)?$`)

// ParsePath interprets ARCHIVE/<camera>/<stream>/<timestamp>.mp4[.age] and
// ARCHIVE/<camera>/<stream>/<YYYY-MM-DD>/<timestamp>.mp4[.age] (a day
// directory, whichever day it names: the start comes from the file name).
// Paths outside root or with another shape are rejected.
func ParsePath(root, path string) (Segment, bool) {
	rel, err := filepath.Rel(root, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		return Segment{}, false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) == 4 && isDay(parts[2]) {
		parts = append(parts[:2], parts[3])
	}
	if len(parts) != 3 || !fileNameRE.MatchString(parts[2]) {
		return Segment{}, false
	}
	start, ok := parseFileTime(strings.TrimSuffix(strings.TrimSuffix(parts[2], SealedExt), ".mp4"))
	if !ok {
		return Segment{}, false
	}
	return Segment{Camera: parts[0], Stream: parts[1], Start: start, Path: path}, true
}

// parseFileTime parses "2006-01-02_15-04-05-ffffff[_±HHMM]".
func parseFileTime(name string) (time.Time, bool) {
	// Split "<date>_<time>-<micros>[_<offset>]": the first '_' separates
	// date and time, a second one introduces the offset.
	i := strings.LastIndex(name, "_")
	loc := time.UTC
	if i > len(fileNameLayout) {
		off, ok := parseOffset(name[i+1:])
		if !ok {
			return time.Time{}, false
		}
		loc, name = time.FixedZone("", off), name[:i]
	}
	if len(name) != len(fileNameLayout)+7 {
		return time.Time{}, false
	}
	base, err := time.ParseInLocation(fileNameLayout, name[:len(fileNameLayout)], loc)
	if err != nil {
		return time.Time{}, false
	}
	micros := 0
	for _, c := range name[len(fileNameLayout)+1:] {
		if c < '0' || c > '9' {
			return time.Time{}, false
		}
		micros = micros*10 + int(c-'0')
	}
	return base.Add(time.Duration(micros) * time.Microsecond).UTC(), true
}

// parseOffset reads "Z", "+0100" or "-0530" as seconds east of UTC
// (MediaMTX writes "Z" when the zone offset is zero).
func parseOffset(s string) (int, bool) {
	if s == "Z" {
		return 0, true
	}
	if len(s) != 5 || (s[0] != '+' && s[0] != '-') {
		return 0, false
	}
	var h, m int
	if _, err := fmt.Sscanf(s[1:], "%02d%02d", &h, &m); err != nil || h > 23 || m > 59 {
		return 0, false
	}
	off := h*3600 + m*60
	if s[0] == '-' {
		off = -off
	}
	return off, true
}

func formatFileTime(t time.Time) string {
	t = t.UTC()
	return t.Format(fileNameLayout) + fmt.Sprintf("-%06d", t.Nanosecond()/1000)
}

// AnalysisVersion is the version of how fill reads a segment file. Raise it
// when that reading changes; settled rows from an older version are read
// again on the next reconcile. 1: duration from the video track only.
// 2: and the activity profile (ADR-0015). Not raised for #272 (reach.go),
// which would read every archive again: the older rows are the sum of their
// video's samples.
const AnalysisVersion = 2

// Index is the archive index over the store. Listing the files against the
// rows, filing a day and putting a seal in place take turns (mu). Nobody holds
// a lock that these need while a segment is read (#299): a pass of Reconcile
// lists under mu, then reads and stores one file after the other, and a row is
// stored only while its file is still where it was listed. A segment's file
// changes place (filed, sealed) or goes (deleted) only under place, and the
// row of one that was read is stored under it. Thumbnails (at most
// MaxThumbnail) are written, sealed and deleted under it as well. mu is taken
// before place.
type Index struct {
	repo    *store.Segments
	log     *slog.Logger
	open    SegmentOpener
	failed  func(error)
	filing  time.Duration // Run files closed segments once it has run this long; < 0: never
	readDir func(string) ([]os.DirEntry, error)
	now     func() time.Time
	// recipient is what thumbnails are sealed to; nil while encryption is off.
	recipient func() (age.Recipient, error)
	// foundDuring runs between finding a thumbnail's segment and writing it (tests).
	foundDuring func()
	// sealedDuring runs between writing a seal and putting it in place (tests).
	sealedDuring func()

	mu    sync.Mutex
	place sync.Mutex      // renames and removals of segment files, and the rows they change; no file read
	inUse map[string]use  // under place: the files that the index reads now, by path
	stuck map[string]bool // under place: those that the log has named for it, until they are sealed, filed or deleted

	passing sync.Mutex           // held by a pass from beginning to end; nobody but another pass needs it
	days    map[string]time.Time // under passing: day directories as the last pass read them, by modification time
	full    time.Time            // under passing: when the last full pass began
	growing map[segKey]*reading  // under passing: the recordings being written, as far as they were read (growing.go)
	behind  map[string]time.Time // under passing: by stream, the start of the file named ahead of the one being written, already logged

	sealMu   sync.Mutex
	sealed   map[string]time.Time // under sealMu: day directories the last Seal left without a plain segment
	sealFull time.Time            // under sealMu: when the last Seal that read every day directory began
	foreign  map[string]bool      // under sealMu: files named like thumbnails that are none, already logged, by path

	every  atomic.Int64              // the interval of Run; 0: it does not run
	passed atomic.Pointer[readTimes] // the last pass that succeeded; nil: none yet

	watch   watch    // what the looks at plain files have told (writing.go)
	crashed sync.Map // by segKey: the size of a file whose reading failed in a bug of ours in this run

	strayMu sync.Mutex               // never held across I/O
	strays  map[string]stray         // under strayMu: second copies of segments, not indexed, by path
	orphans map[string]thumbnailFile // under strayMu: thumbnails without their segment, and temp files, by path

	fileAgain bool      // Run's own: the last File left a segment to file, or failed
	filedAt   time.Time // Run's own: when File last ran
}

// readTimes is when a pass began to read the archive and when all it read
// was in the index.
type readTimes struct{ began, done time.Time }

// FullEvery is how often Refresh and Seal read every day directory, the
// unchanged ones too (ADR-0009 addendum): where a file system does not
// update a directory's modification time (FAT and exFAT under some
// systems, some network shares), a change by hand, or a plain segment in
// a day the sealer remembered as sealed, waits this long at most.
const FullEvery = time.Hour

// NewIndex creates an Index backed by s.
func NewIndex(s *store.Store, opts ...Option) *Index {
	idx := &Index{repo: s.Segments(), log: quiet, open: OpenPlain, failed: func(error) {}, filing: -1, readDir: os.ReadDir, now: time.Now, fileAgain: true, behind: map[string]time.Time{}, growing: map[segKey]*reading{}, inUse: map[string]use{}, stuck: map[string]bool{}, sealedDuring: func() {}, foundDuring: func() {},
		recipient: func() (age.Recipient, error) { return nil, nil }}
	for _, o := range opts {
		o(idx)
	}
	return idx
}

// Option customises an Index.
type Option func(*Index)

// WithLogger sets the logger.
func WithLogger(l *slog.Logger) Option { return func(i *Index) { i.log = l } }

// WithClock sets the clock; the default is time.Now.
func WithClock(now func() time.Time) Option { return func(i *Index) { i.now = now } }

// WithFailed is told every reconcile of Run that failed: the disk's
// health counts the failed writes among them (#155).
func WithFailed(fn func(error)) Option { return func(i *Index) { i.failed = fn } }

// WithOpener sets how segment files are read to fill rows; the default
// reads plain files only. The hive passes the archive key's (ADR-0019).
func WithOpener(open SegmentOpener) Option { return func(i *Index) { i.open = open } }

// WithRecipient sets where PutThumbnail learns the archive key's public
// half: nil while encryption is off, an error while it is on but the key
// is not known. The default is no encryption.
func WithRecipient(to func() (age.Recipient, error)) Option {
	return func(i *Index) { i.recipient = to }
}

// WithFiling makes Run file closed segments into their day directories
// (File) after every reconcile, once it has run for after: a version the
// updater rolls back within its health check leaves the archive as the
// previous version knew it (ADR-0009 addendum). Without it Run never files.
func WithFiling(after time.Duration) Option { return func(i *Index) { i.filing = after } }

func toRow(s Segment) store.SegmentRow {
	row := store.SegmentRow{Camera: s.Camera, Stream: s.Stream, Start: s.Start, Duration: s.Duration, Bytes: s.Bytes, Path: s.Path, Complete: s.Complete, Analysis: s.Analysis}
	if s.Activity != nil {
		row.Activity, _ = json.Marshal(s.Activity) // plain ints and a slice: cannot fail
	}
	return row
}

func fromRow(r store.SegmentRow) Segment {
	s := Segment{Camera: r.Camera, Stream: r.Stream, Start: r.Start, Duration: r.Duration, Bytes: r.Bytes, Path: r.Path, Complete: r.Complete, Analysis: r.Analysis}
	if len(r.Activity) > 0 {
		var a Activity
		if json.Unmarshal(r.Activity, &a) == nil {
			s.Activity = &a
		}
	}
	return s
}

// Upsert records a segment.
func (i *Index) Upsert(ctx context.Context, s Segment) error { return i.repo.Upsert(ctx, toRow(s)) }

// Delete forgets a segment (the file is the caller's business).
func (i *Index) Delete(ctx context.Context, camera, stream string, start time.Time) error {
	return i.repo.Delete(ctx, camera, stream, start)
}

// All returns every indexed segment, oldest first per stream.
func (i *Index) All(ctx context.Context) ([]Segment, error) {
	rows, err := i.repo.All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Segment, len(rows))
	for k, r := range rows {
		out[k] = fromRow(r)
	}
	return out, nil
}

// Range returns the segments of a stream overlapping [from, to), oldest first.
func (i *Index) Range(ctx context.Context, camera, stream string, from, to time.Time) ([]Segment, error) {
	rows, err := i.repo.Range(ctx, camera, stream, from, to)
	if err != nil {
		return nil, err
	}
	out := make([]Segment, len(rows))
	for k, r := range rows {
		out[k] = fromRow(r)
	}
	return out, nil
}

// Calendar returns the days (midnight in loc) on which a stream has footage.
func (i *Index) Calendar(ctx context.Context, camera, stream string, loc *time.Location) ([]time.Time, error) {
	rows, err := i.repo.Range(ctx, camera, stream, time.Time{}, time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		return nil, err
	}
	seen := map[time.Time]bool{}
	var days []time.Time
	for _, r := range rows {
		for _, t := range []time.Time{r.Start, r.Start.Add(r.Duration)} {
			l := t.In(loc)
			day := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
			if !seen[day] {
				seen[day] = true
				days = append(days, day)
			}
		}
	}
	sort.Slice(days, func(a, b int) bool { return days[a].Before(days[b]) })
	return days, nil
}

// Usage returns the archive total.
func (i *Index) Usage(ctx context.Context) (store.Usage, error) { return i.repo.Usage(ctx) }

// Run reconciles root now in full, then every interval what may have
// changed (Refresh, in full every FullEvery), and files closed segments
// into their day directories as WithFiling says, until ctx is cancelled.
func (i *Index) Run(ctx context.Context, root string, interval time.Duration) {
	i.every.Store(int64(interval))
	t := time.NewTicker(interval)
	defer t.Stop()
	began := i.now()
	for {
		i.pass(ctx, root, began)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// pass is one round of Run, which began at began: a Refresh (in full the
// first time), then File when the wait is over, the Refresh succeeded and
// there can be something to file: a segment was added (one closed), the
// last File left one, or it last ran FullEvery ago.
func (i *Index) pass(ctx context.Context, root string, began time.Time) {
	rep, err := i.Refresh(ctx, root)
	if err != nil {
		if ctx.Err() == nil { // else it is the hive's own stop
			i.log.Warn("archive reconcile", "err", err)
			i.failed(err)
		}
		return
	}
	if rep.Added+rep.Updated+rep.Removed > 0 {
		i.log.Info("archive reconciled", "added", rep.Added, "updated", rep.Updated, "removed", rep.Removed)
	}
	now := i.now()
	if i.filing < 0 || now.Sub(began) < i.filing {
		return
	}
	if rep.Added > 0 || i.fileAgain || now.Sub(i.filedAt) >= FullEvery {
		i.filedAt = now
		i.fileNow(ctx)
	}
}

// Report says what a reconcile changed.
type Report struct {
	Added   int
	Updated int
	Removed int
}

// ErrRootMissing is a reconcile's error when the archive root is missing
// or not a directory while the index has rows: the archive disk's mount
// vanished, or the hive runs beside it (#172). The rows stay.
var ErrRootMissing = errors.New("archive: the archive root is missing or not a directory")

// fileNow is one pass of File for Run.
func (i *Index) fileNow(ctx context.Context) {
	n, left, err := i.file(ctx)
	i.fileAgain = left > 0 || err != nil
	if n > 0 {
		i.log.Info("archive: segments filed into their day directories", "segments", n)
	}
	if err != nil && ctx.Err() == nil {
		i.log.Warn("archive filing", "err", err)
		i.failed(err)
	}
}

// Reconcile reads the whole archive under root and makes the index match
// the files: new files are indexed (duration parsed from the fMP4), rows
// without files are removed, files still being written and the newest of
// each stream are marked incomplete, and a row whose file moved (filed into its day directory)
// follows it without the file being read again. It is idempotent.
// A missing root is an empty archive only while the index is empty too;
// otherwise it is ErrRootMissing and nothing is removed, and so is a root
// without a single segment under an index with rows (an empty mount point).
func (i *Index) Reconcile(ctx context.Context, root string) (Report, error) {
	return i.reconcile(ctx, root, false)
}

// Refresh is Reconcile for the minute: it reads the stream directories
// but leaves unread every day directory unchanged since a reconcile read
// it, whose rows are all settled (ADR-0009 addendum). Day directories
// hold closed segments only, so an unchanged modification time means
// unchanged contents. It reads everything when no full read succeeded
// within FullEvery: the first time, and then hourly.
func (i *Index) Refresh(ctx context.Context, root string) (Report, error) {
	return i.reconcile(ctx, root, true)
}

func (i *Index) reconcile(ctx context.Context, root string, scoped bool) (Report, error) {
	i.passing.Lock()
	defer i.passing.Unlock()
	began := i.now()
	full := !scoped || began.Sub(i.full) >= FullEvery
	l, rep, err := i.list(ctx, root, full)
	if err != nil {
		return rep, err
	}
	for _, u := range l.unread {
		if err := i.read(ctx, u, &rep); err != nil {
			return rep, err
		}
	}
	i.passed.Store(&readTimes{began: began, done: i.now()})
	if l.none {
		return rep, nil
	}
	i.days = daysWithout(l.tree, nil, began) // only after success: a failed pass reads again what changed
	i.noteStrays(l.tree, l.left)
	i.noteOrphans(l.tree, l.all)
	if full {
		i.full = began
	}
	return rep, nil
}

// listing is what a pass found when it listed the archive.
type listing struct {
	none   bool // there is no archive yet
	tree   tree
	all    []Segment // every file of a segment
	left   []Segment // those that are second copies
	unread []unread
}

// unread is a segment whose file is not as its row says, or has none.
type unread struct {
	Segment
	had     bool  // it has a row
	was     int64 // the size in that row
	written bool  // the engine may still write it
	newest  bool  // of its stream
}

// list lists the archive and brings the rows in line with it as far as no
// file has to be read for that.
func (i *Index) list(ctx context.Context, root string, full bool) (listing, Report, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	existing, err := i.repo.All(ctx)
	if err != nil {
		return listing{}, Report{}, err
	}
	var unchanged func(string, time.Time) bool
	if !full {
		unchanged = i.unchangedSince(existing)
	}
	var l listing
	var scanErr error
	l.tree, scanErr = i.readTree(root, unchanged)
	l.all = l.tree.found(existing)
	var found []Segment
	found, l.left = oneEachLeft(l.all)
	now := i.now()
	i.markOpen(found, existing, now)
	if err := refused(root, scanErr, len(found), len(existing)); err != nil {
		return listing{}, Report{}, err
	}
	l.none = scanErr != nil // no archive yet: read, and empty
	i.forget(found, now)
	rep, err := i.match(ctx, &l, found, existing, now)
	return l, rep, err
}

// stray is a second copy of a segment: which segment, how big.
type stray struct {
	key   segKey
	bytes int64
}

// noteStrays keeps the second copies a pass found (and those in the day
// directories it left unread) and logs each new one once.
func (i *Index) noteStrays(t tree, left []Segment) {
	i.strayMu.Lock()
	defer i.strayMu.Unlock()
	strays := map[string]stray{}
	for p, s := range i.strays {
		if t.left[filepath.Dir(p)] {
			strays[p] = s
		}
	}
	for _, s := range left {
		if _, known := i.strays[s.Path]; !known {
			i.log.Warn("a second copy of a segment is not indexed and stays where it is; remove it once it is the same footage",
				"path", s.Path, "bytes", s.Bytes)
		}
		strays[s.Path] = stray{key: key(s.Camera, s.Stream, s.Start), bytes: s.Bytes}
	}
	i.strays = strays
}

// Strays is how many second copies of segments the last reconcile found
// and their bytes: files on the archive disk the index does not hold,
// which retention removes only with the segment they copy (ADR-0009
// addendum). It answers from the last
// pass, at once, whatever a reconcile is reading.
func (i *Index) Strays() (files int, bytes int64) {
	i.strayMu.Lock()
	defer i.strayMu.Unlock()
	for _, s := range i.strays {
		bytes += s.bytes
	}
	return len(i.strays), bytes
}

// takeStrays returns, and forgets, the second copies of seg's segment.
func (i *Index) takeStrays(seg Segment) []string {
	i.strayMu.Lock()
	defer i.strayMu.Unlock()
	k := key(seg.Camera, seg.Stream, seg.Start)
	var out []string
	for p, s := range i.strays {
		if s.key == k {
			out = append(out, p)
			delete(i.strays, p)
		}
	}
	sort.Strings(out)
	return out
}

// refused is a reconcile's verdict on what it could read before it changes
// a row (#172): an error that is not a missing root stands; a missing root
// is an empty archive only while the index is empty (nil, and nothing to
// do), otherwise ErrRootMissing; and so is a root without a single segment
// while the index has rows (an empty mount point where the disk should
// be): nothing empties the archive behind the index (retention and
// deletions remove their rows, a disk change goes through move-data).
func refused(root string, scanErr error, found, rows int) error {
	switch {
	case scanErr != nil && errors.Is(scanErr, ErrRootMissing) && rows == 0:
		return nil // nothing recorded yet: no archive yet
	case scanErr != nil:
		return scanErr // the disk is gone, not the footage
	case found == 0 && rows > 0:
		return fmt.Errorf("%w: %s holds no segment while the index has %d", ErrRootMissing, root, rows)
	}
	return nil
}

// match makes the rows describe found: none for files that are gone, and for
// those that are as their row says only where they lie and whether they are
// closed. The others are l's unread.
func (i *Index) match(ctx context.Context, l *listing, found []Segment, existing []store.SegmentRow, now time.Time) (Report, error) {
	byKey := make(map[segKey]store.SegmentRow, len(existing))
	for _, r := range existing {
		byKey[key(r.Camera, r.Stream, r.Start)] = r
	}
	var rep Report
	newest := newestOfStreams(found)
	for n, seg := range found {
		k := key(seg.Camera, seg.Stream, seg.Start)
		old, had := byKey[k]
		delete(byKey, k)
		if !had || !read(old, seg) && !i.crashedOn(seg) {
			l.unread = append(l.unread, unread{Segment: seg, had: had, was: old.Bytes, written: i.written(seg, now), newest: newest[streamKey(seg)] == n})
			continue
		}
		if old.Path == seg.Path && old.Complete == seg.Complete {
			continue
		}
		old.Path, old.Complete = seg.Path, seg.Complete // filed, or closed since
		if err := i.repo.Upsert(ctx, old); err != nil {
			return rep, err
		}
		rep.Updated++
	}
	err := i.dropGone(ctx, byKey, &rep)
	return rep, err
}

// dropGone deletes the rows of files that are gone.
func (i *Index) dropGone(ctx context.Context, gone map[segKey]store.SegmentRow, rep *Report) error {
	for _, r := range gone {
		if err := i.repo.Delete(ctx, r.Camera, r.Stream, r.Start); err != nil {
			return err
		}
		rep.Removed++
	}
	return nil
}

// read fills the row of a segment from its file and stores it.
func (i *Index) read(ctx context.Context, u unread, rep *Report) error {
	so, readErr := i.fillOn(&u.Segment, i.growing[key(u.Camera, u.Stream, u.Start)])
	i.remember(u, so)
	stored, err := i.store(ctx, u.Segment)
	switch {
	case err != nil:
		return err
	case !stored:
		return nil // deleted, filed or sealed since it was listed: the next pass lists it as it is
	case u.had:
		rep.Updated++
	default:
		rep.Added++
	}
	if errors.Is(readErr, ErrLocked) {
		i.log.Debug("segment sealed and the archive locked: read once unlocked", "path", u.Path)
	} else if readErr != nil {
		i.log.Warn("segment unreadable", "path", u.Path, "err", readErr)
	}
	return nil
}

// remember keeps how far a segment that is being written was read: the newest
// of its stream or one that has grown, so that the first pass over an archive
// that has no index, where every file could still be written, does not
// remember them all.
func (i *Index) remember(u unread, so *reading) {
	k := key(u.Camera, u.Stream, u.Start)
	delete(i.growing, k)
	if so != nil && u.written && (u.newest || u.had && u.was != u.Bytes) {
		i.growing[k] = so
	}
}

// store stores the row of a segment that was read, unless its file is no
// longer where it was: then its row is somebody else's, or gone with it.
func (i *Index) store(ctx context.Context, seg Segment) (bool, error) {
	i.place.Lock()
	defer i.place.Unlock()
	if _, err := os.Lstat(seg.Path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return true, i.repo.Upsert(ctx, toRow(seg))
}

// written says whether the engine may still write a segment, by the last look
// at it.
func (i *Index) written(seg Segment, now time.Time) bool {
	_, closed := i.watch.of(seg, now)
	return !seg.Complete && !closed
}

// read says a row already describes the file as the current reading would:
// same size, filled by this AnalysisVersion. When such a file moved or was
// closed, only the row changes; the file is not read again.
func read(old store.SegmentRow, seg Segment) bool {
	return old.Bytes == seg.Bytes && old.Analysis == AnalysisVersion
}

// crashedOn says a bug of ours has already failed the reading of the file as
// it is, in this run of the hive.
func (i *Index) crashedOn(seg Segment) bool {
	size, ok := i.crashed.Load(key(seg.Camera, seg.Stream, seg.Start))
	return ok && size == seg.Bytes
}

// segKey names one segment: its camera, stream and start.
type segKey struct {
	camera, stream string
	start          int64 // Unix nanoseconds
}

func key(camera, stream string, start time.Time) segKey {
	return segKey{camera: camera, stream: stream, start: start.UnixNano()}
}

// fill reads size (as stored, sealed or not), duration and profile from the
// file. A damaged one is as long as its headers say, up to the damage if they
// show it: in a sealed one they may not, and then a seek plays what lies
// behind it. It is not read again unless it changes, but when its reading
// failed in a bug of ours: then by the next run of the hive, which may be a
// version without the bug.
func (i *Index) fill(seg *Segment) error {
	_, err := i.fillOn(seg, nil)
	return err
}

// fillOn is fill, going on from so (readFile).
func (i *Index) fillOn(seg *Segment, so *reading) (*reading, error) {
	k, log := key(seg.Camera, seg.Stream, seg.Start), i.log
	if _, told := i.crashed.Load(k); told { // it grows, and fails again at every pass
		log = quiet
	}
	defer i.use(seg.Path)()
	var m measured
	err := unharmed(log, &seg.Path, func() (err error) {
		so, m, err = i.readFile(seg, so)
		return err
	})
	if err != nil && !errors.Is(err, ErrDamaged) {
		return so, err
	}
	if seg.Duration = m.duration; err != nil {
		seg.Duration = i.lengthOf(quiet, *seg)
	}
	if errors.Is(err, errCrashed) {
		i.crashed.Store(k, seg.Bytes)
		return nil, nil // unharmed has told, and so may be half of a fragment further
	}
	seg.Activity, seg.Analysis = m.activity, AnalysisVersion
	if err != nil {
		i.log.Warn("a recording does not play to its end: it is damaged", "path", seg.Path, "plays", m.duration.Round(time.Millisecond), "err", err)
	}
	return so, nil
}

// use notes that the index reads the file at path until done is called:
// Windows does not let go of a file that is open, so it is not put anywhere
// else meanwhile.
func (i *Index) use(path string) (done func()) {
	add := func(n int) {
		i.place.Lock()
		defer i.place.Unlock()
		u, ok := i.inUse[path]
		if !ok {
			u.since = i.now()
		}
		if u.readings += n; u.readings == 0 {
			delete(i.inUse, path)
			return
		}
		i.inUse[path] = u
	}
	add(1)
	return func() { add(-1) }
}

// use is a file that the index reads: how many readings it has now, and since
// when it has had one.
type use struct {
	readings int
	since    time.Time
}

// inUseTooLong is how long a file may be read before the log says that this
// keeps it from being sealed or filed. The longest segment, an hour of 4K at 38
// Mbit/s, is 17 GB: a disk that reads 19 MB/s is done with it by then.
const inUseTooLong = 15 * time.Minute

// busy says whether the index reads the file at path, so that it stays where it
// is and as it is. Once that has lasted too long it says so in the log, one
// time. It is called under place.
func (i *Index) busy(path string) bool {
	u, ok := i.inUse[path]
	if !ok {
		return false
	}
	if lasts := i.now().Sub(u.since); lasts >= inUseTooLong && !i.stuck[path] {
		i.stuck[path] = true
		i.log.Warn("a recording is still being read; it is neither sealed nor filed until that ends", "path", path, "for", lasts)
	}
	return true
}

// freed says in the log what became of the file at path after all, if busy has
// named it there. It is called under place.
func (i *Index) freed(path, done string) {
	if i.stuck[path] {
		delete(i.stuck, path)
		i.log.Info("a recording that was read for too long is "+done+" after all", "path", path)
	}
}

// markOpen marks the segments that are closed as complete: the sealed ones,
// those whose row says so of a file that has not changed since, and those a
// look at the file finds closed (writing.go). The newest of a stream is not
// closed by a look, so that the last recording of a camera that
// went away stays where the watchdog looks for it and the rules of retention
// leave it.
func (i *Index) markOpen(segs []Segment, rows []store.SegmentRow, now time.Time) {
	asRead := closedAsIn(rows)
	i.lookAt(segs, now, asRead)
	newest := newestOfStreams(segs)
	for k, seg := range segs {
		first := newest[streamKey(seg)]
		if seg.Sealed() || asRead(seg) {
			segs[k].Complete = true
			continue
		}
		s, closed := i.watch.of(seg, now)
		segs[k].Complete = closed && first != k
		if !closed && first != k {
			i.noteBehind(seg, s, segs[first])
		}
	}
}

// closedAsIn says of a segment whether its row calls it complete and has the
// size its file has now.
func closedAsIn(rows []store.SegmentRow) func(Segment) bool {
	read := make(map[segKey]int64, len(rows))
	for _, r := range rows {
		if r.Complete {
			read[key(r.Camera, r.Stream, r.Start)] = r.Bytes
		}
	}
	return func(s Segment) bool {
		bytes, ok := read[key(s.Camera, s.Stream, s.Start)]
		return ok && bytes == s.Bytes
	}
}

// noteBehind logs, once for each file named ahead, that a file grows although
// another one of its stream, which does not, has a later name (#278).
func (i *Index) noteBehind(seg Segment, s sight, ahead Segment) {
	k := streamKey(seg)
	a, _ := i.watch.of(ahead, s.seen)
	if !s.grown || !s.since.After(a.since) || i.behind[k].Equal(ahead.Start) {
		return
	}
	i.behind[k] = ahead.Start
	i.log.Warn("the recording being written has an earlier name than another one of its stream: the computer's clock was set back, or that file was put there by hand; both are kept, under the times in their names",
		"path", seg.Path, "ahead", ahead.Path)
}

// newestOfStreams is the index in segs of each stream's latest segment by
// name. The engine writes it, unless the clock stepped back.
func newestOfStreams(segs []Segment) map[string]int {
	newest := map[string]int{}
	for k, seg := range segs {
		sk := streamKey(seg)
		if j, ok := newest[sk]; !ok || seg.Start.After(segs[j].Start) {
			newest[sk] = k
		}
	}
	return newest
}

func streamKey(seg Segment) string { return seg.Camera + "/" + seg.Stream }

// Newest is the latest segment start under root, read from the file
// names of each stream directory (#172: the recording watchdog's sign
// that the engine still starts segments); zero when there is none.
func Newest(root string) (time.Time, error) {
	cams, err := os.ReadDir(root)
	if err != nil {
		return time.Time{}, err
	}
	var newest time.Time
	for _, c := range cams {
		if !c.IsDir() {
			continue
		}
		streams, _ := os.ReadDir(filepath.Join(root, c.Name()))
		for _, s := range streams {
			if t := newestIn(root, filepath.Join(root, c.Name(), s.Name())); t.After(newest) {
				newest = t
			}
		}
	}
	return newest, nil
}

// newestIn is the latest segment start in one stream directory.
func newestIn(root, dir string) time.Time {
	files, _ := os.ReadDir(dir)
	var newest time.Time
	for _, f := range files {
		if seg, ok := ParsePath(root, filepath.Join(dir, f.Name())); ok && seg.Start.After(newest) {
			newest = seg.Start
		}
	}
	return newest
}
