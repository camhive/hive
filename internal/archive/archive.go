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
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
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
	Complete bool      // not the newest file of its stream, i.e. no longer written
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
// 2: and the activity profile (ADR-0015).
const AnalysisVersion = 2

// Index is the archive index over the store. Reconcile, Seal and File take
// turns (mu): they rewrite rows from the files, and a row Seal points at a
// sealed file must not be overwritten by a reconcile that listed the plain
// one. A segment's file changes place (filed, sealed) or goes (deleted)
// only under place, which is never held across reading a segment: a deletion
// waits for a rename, never for a reconcile reading a slow disk. Thumbnails
// (at most MaxThumbnail) are written, sealed and deleted under it as well.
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
	place sync.Mutex           // renames and removals of segment files, and the row paths they change; no file read
	days  map[string]time.Time // under mu: day directories as the last reconcile read them, by modification time
	full  time.Time            // under mu: when the last full reconcile began

	sealMu   sync.Mutex
	sealed   map[string]time.Time // under sealMu: day directories the last Seal left without a plain segment
	sealFull time.Time            // under sealMu: when the last Seal that read every day directory began
	foreign  map[string]bool      // under sealMu: files named like thumbnails that are none, already logged, by path

	strayMu sync.Mutex               // never held across I/O
	strays  map[string]stray         // under strayMu: second copies of segments, not indexed, by path
	orphans map[string]thumbnailFile // under strayMu: thumbnails without their segment, and temp files, by path

	fileAgain bool      // Run's own: the last File left a segment to file, or failed
	filedAt   time.Time // Run's own: when File last ran
}

// FullEvery is how often Refresh and Seal read every day directory, the
// unchanged ones too (ADR-0009 addendum): where a file system does not
// update a directory's modification time (FAT and exFAT under some
// systems, some network shares), a change by hand, or a plain segment in
// a day the sealer remembered as sealed, waits this long at most.
const FullEvery = time.Hour

// NewIndex creates an Index backed by s.
func NewIndex(s *store.Store, opts ...Option) *Index {
	idx := &Index{repo: s.Segments(), log: slog.New(slog.DiscardHandler), open: OpenPlain, failed: func(error) {}, filing: -1, readDir: os.ReadDir, now: time.Now, fileAgain: true, sealedDuring: func() {}, foundDuring: func() {},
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
// without files are removed, the newest file of each stream is marked
// incomplete, and a row whose file moved (filed into its day directory)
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
	i.mu.Lock()
	defer i.mu.Unlock()
	existing, err := i.repo.All(ctx)
	if err != nil {
		return Report{}, err
	}
	began := i.now()
	var unchanged func(string, time.Time) bool
	if scoped && began.Sub(i.full) < FullEvery {
		unchanged = i.unchangedSince(existing)
	}
	t, scanErr := i.readTree(root, unchanged)
	all := t.found(existing)
	found, left := oneEachLeft(all)
	markIncomplete(found)
	if err := refused(root, scanErr, len(found), len(existing)); err != nil || scanErr != nil {
		return Report{}, err
	}
	rep, err := i.match(ctx, found, existing)
	if err != nil {
		return rep, err
	}
	i.days = daysWithout(t, nil, began) // only after success: a failed pass reads again what changed
	i.noteStrays(t, left)
	i.noteOrphans(t, all)
	if unchanged == nil {
		i.full = began
	}
	return rep, nil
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

// match makes the rows describe found: rows for new or changed files,
// none for files that are gone.
func (i *Index) match(ctx context.Context, found []Segment, existing []store.SegmentRow) (Report, error) {
	byKey := make(map[segKey]store.SegmentRow, len(existing))
	for _, r := range existing {
		byKey[key(r.Camera, r.Stream, r.Start)] = r
	}
	rep, seen, err := i.indexFound(ctx, found, byKey)
	if err != nil {
		return rep, err
	}
	for k, r := range byKey {
		if seen[k] {
			continue
		}
		if err := i.repo.Delete(ctx, r.Camera, r.Stream, r.Start); err != nil {
			return rep, err
		}
		rep.Removed++
	}
	return rep, nil
}

// indexFound upserts files that are new or still changing; settled rows
// (complete, same size and path) are left alone so their file is not re-read.
func (i *Index) indexFound(ctx context.Context, found []Segment, byKey map[segKey]store.SegmentRow) (Report, map[segKey]bool, error) {
	var rep Report
	seen := make(map[segKey]bool, len(found))
	for _, seg := range found {
		k := key(seg.Camera, seg.Stream, seg.Start)
		seen[k] = true
		old, had := byKey[k]
		changed, err := i.indexOne(ctx, seg, old, had)
		switch {
		case err != nil:
			return rep, seen, err
		case !changed:
		case had:
			rep.Updated++
		default:
			rep.Added++
		}
	}
	return rep, seen, nil
}

// indexOne brings one segment's row in line with its file and says
// whether the row changed: a settled row only follows its file's path, any
// other is filled from the file.
func (i *Index) indexOne(ctx context.Context, seg Segment, old store.SegmentRow, had bool) (bool, error) {
	if had && settled(old, seg) {
		if old.Path == seg.Path {
			return false, nil
		}
		return true, i.repo.SetPath(ctx, seg.Camera, seg.Stream, seg.Start, seg.Path) // filed: the row follows its file
	}
	if err := i.fill(&seg); errors.Is(err, ErrLocked) {
		i.log.Debug("segment sealed and the archive locked: read once unlocked", "path", seg.Path)
	} else if err != nil {
		i.log.Warn("segment unreadable", "path", seg.Path, "err", err)
	}
	return true, i.repo.Upsert(ctx, toRow(seg))
}

// settled says a row already describes the file as the current reading
// would: complete, same size, filled by this AnalysisVersion. A settled
// row whose file moved needs only its path.
func settled(old store.SegmentRow, seg Segment) bool {
	return old.Complete && old.Bytes == seg.Bytes && old.Analysis == AnalysisVersion
}

// segKey names one segment: its camera, stream and start.
type segKey struct {
	camera, stream string
	start          int64 // Unix nanoseconds
}

func key(camera, stream string, start time.Time) segKey {
	return segKey{camera: camera, stream: stream, start: start.UnixNano()}
}

// fill reads size (as stored, sealed or not) and duration from the file.
func (i *Index) fill(seg *Segment) error {
	st, err := os.Stat(seg.Path)
	if err != nil {
		return err
	}
	seg.Bytes = st.Size()
	f, err := i.open(*seg)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	data := make([]byte, f.Size())
	if err := readAt(f, data, 0); err != nil {
		return err
	}
	d, err := FMP4Duration(data)
	if err != nil {
		return err
	}
	seg.Duration, seg.Analysis = d, AnalysisVersion
	if a, err := ActivityOf(data); err == nil {
		seg.Activity = &a
	}
	return nil
}

// markIncomplete flags the newest segment of every stream as still open,
// unless it is sealed: only a closed segment is sealed.
func markIncomplete(segs []Segment) {
	newest := newestOfStreams(segs)
	for k := range segs {
		segs[k].Complete = segs[k].Sealed() || newest[streamKey(segs[k])] != k
	}
}

// newestOfStreams is the index in segs of each stream's latest segment:
// the only one the engine may still write.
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
