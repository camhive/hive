package retention

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/export"
	"github.com/camhive/hive/internal/store"
)

// ErrInvalidScope wraps a deletion scope that selects nothing sensible.
var ErrInvalidScope = errors.New("retention: invalid deletion scope")

// reasonOwner marks deletions the owner asked for in deletion_log.
const reasonOwner = "owner"

// Scope is what the owner asked to delete (ADR-0016): every stream of the
// cameras, between From and To.
type Scope struct {
	Cameras []string  // nil: every camera with footage
	From    time.Time // zero: from the beginning
	To      time.Time
	Exports bool // also the exports made of that footage
}

func (sc Scope) validate() error {
	if sc.To.IsZero() || (!sc.From.IsZero() && !sc.From.Before(sc.To)) {
		return fmt.Errorf("%w: need an end after the start", ErrInvalidScope)
	}
	return nil
}

func (sc Scope) covers(camera string) bool {
	return sc.Cameras == nil || slices.Contains(sc.Cameras, camera)
}

// overlaps reports whether footage of camera from a to b falls in the scope.
func (sc Scope) overlaps(camera string, a, b time.Time) bool {
	return sc.covers(camera) && archive.Overlaps(a, b, sc.From, sc.To)
}

// CameraPlan is what a deletion takes from one camera: whole segments, so
// From–To can be wider than asked. Segments and Bytes include the Pending
// ones, which are still being written and go once closed.
type CameraPlan struct {
	Camera   string
	From, To time.Time
	Segments int
	Bytes    int64
	Pending  int
}

// Plan is what a deletion takes, per camera in camera order, and the exports.
type Plan struct {
	Cameras []CameraPlan
	Exports export.Pruned
	// ThumbnailsLeft counts the segments deleted of which a thumbnail could
	// not be deleted yet; later sweeps take it. Always 0 in a dry run.
	ThumbnailsLeft int
}

// lateBy is how long after a request a file that turns up is still taken for
// one of its range: the engine names a file by its first picture and writes
// it a second later (#281). Pictures of the range are refused that long too.
const lateBy = archive.WritingWindow

// longestWait is how long the hive runs with a deletion before it gives up
// on what is left: the longest segment (60 minutes, hiveconfig) and time for
// the sweeps to see it closed. So a wrong clock, or a file that looks written
// for ever, keeps no deletion open.
const longestWait = 60*time.Minute + 5*lateBy

// startCounts is what a run of the hive that takes up a stored deletion adds
// to its waiting, for what the run before it did after its last sweep: the
// interval of the sweeps. So a hive that restarts again and again gives up
// too, after no more than longestWait of running and no more than 14 starts.
const startCounts = 5 * time.Minute

// clockSlack is what the wall clock may lose against the hive's own while it
// is only being slewed, not set back.
const clockSlack = time.Second

// OwnerDeletion is what a sweep did for a deletion that had to wait.
type OwnerDeletion struct {
	Camera   string
	From, To time.Time // as asked; From zero: the beginning
	Segments int       // removed by this sweep
	Bytes    int64
	Pending  int  // files left
	GaveUp   bool // the deletion is over and the files left stay
}

// wait is what this run of the hive knows of a stored deletion.
type wait struct {
	since time.Time // by the index's clock: the hive has run with it since then
	// asked is the wall clock's time of the request while files that turn up
	// late are still taken; zero: no more, only the files stored with it.
	asked time.Time
}

func (s *Sweeper) waited(w wait) time.Duration { return max(0, s.idx.Now().Sub(w.since)) }

// clockWentBack says that the wall clock was set back since the request: a
// file named before it can be new.
func (s *Sweeper) clockWentBack(w wait) bool {
	return s.opts.Now().Round(0).Sub(w.asked) < s.waited(w)-clockSlack
}

// Delete removes the footage in scope, or with dryRun only reports what it
// would remove. It goes by the files on the disk (archive.Index.Holding).
// Exports go first when asked (export.ErrRunning stops it before anything is
// deleted). Then the deletion is stored, one for each camera with the files
// it takes, and carried out. It stays stored, and every sweep goes on with
// it, until those still being written, and those that could not be removed,
// are gone, or longestWait is over; so does one a crash cut off. Files are
// only ever added to it that turn up within lateBy.
//
// An error means that no footage was deleted; the plan then has the exports
// that were. Once something is being deleted the end of ctx stops nothing:
// the owner's connection may break, and the plan is for the action log too.
// archive.ErrRootMissing: the archive is not there.
func (s *Sweeper) Delete(ctx context.Context, sc Scope, dryRun bool) (Plan, error) {
	if err := sc.validate(); err != nil {
		return Plan{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	w := wait{since: s.idx.Now(), asked: s.opts.Now().Round(0)} // before the look: what begins during it is late
	found, err := s.find(ctx, sc)
	if err != nil {
		return Plan{}, err
	}
	if !dryRun {
		ctx = context.WithoutCancel(ctx)
	}
	var plan Plan
	if sc.Exports && s.opts.Exports != nil {
		if plan.Exports, err = s.opts.Exports.Remove(ctx, sc.overlaps, dryRun); err != nil {
			return plan, err
		}
	}
	if !dryRun {
		if plan.ThumbnailsLeft, err = s.carryOut(ctx, sc, w, found); err != nil {
			return plan, err
		}
	}
	plan.Cameras = summarize(found)
	return plan, nil
}

// cameraFootage is what a deletion found of one camera.
type cameraFootage struct {
	camera  string
	held    []archive.Held
	pending int // of those, the ones that cannot go yet
}

// find looks up the footage in scope, for every camera of the scope that has
// a directory in the archive, also when it finds none of it.
func (s *Sweeper) find(ctx context.Context, sc Scope) ([]cameraFootage, error) {
	cams, err := s.idx.Cameras(ctx, s.opts.ArchiveDir)
	if err != nil {
		return nil, err
	}
	var out []cameraFootage
	for _, cam := range cams {
		if !sc.covers(cam) {
			continue
		}
		held, err := s.idx.Holding(ctx, s.opts.ArchiveDir, cam, sc.From, sc.To)
		if err != nil {
			return nil, err
		}
		f := cameraFootage{camera: cam, held: held}
		for _, h := range held {
			if h.Writing {
				f.pending++
			}
		}
		out = append(out, f)
	}
	return out, nil
}

// summarize is the plan of a deletion: the cameras it takes something from.
func summarize(found []cameraFootage) []CameraPlan {
	out := make([]CameraPlan, 0, len(found))
	for _, f := range found {
		if len(f.held) == 0 {
			continue
		}
		p := CameraPlan{Camera: f.camera, From: f.held[0].Start, Pending: f.pending}
		for _, h := range f.held {
			p.From, p.To = minTime(p.From, h.Start), maxTime(p.To, h.Start.Add(h.Duration))
			p.Segments++
			p.Bytes += h.Bytes
		}
		out = append(out, p)
	}
	return out
}

// carryOut stores the deletion for every camera, then removes what was found
// and says in found how much of it is pending. An error is only that it could
// not be stored; what fails after that is logged, and the sweeps go on with
// it. It returns how many of the segments removed left a thumbnail behind.
func (s *Sweeper) carryOut(ctx context.Context, sc Scope, w wait, found []cameraFootage) (int, error) {
	ps := make([]store.PendingDeletion, len(found))
	for k, f := range found {
		ps[k] = store.PendingDeletion{Camera: f.camera, From: sc.From, To: sc.To, CreatedAt: w.asked.UTC(), Files: s.names(f.held)}
	}
	ids, err := s.repo.AddPending(ctx, ps)
	if err != nil {
		return 0, err
	}
	if !sc.To.Add(lateBy).After(w.asked) {
		w.asked = time.Time{} // the range is long over: nothing of it can be late
	}
	var rep Report
	for k, id := range ids {
		ps[k].ID, s.waits[id] = id, w
		_, left, err := s.take(ctx, found[k].held, &rep)
		if err := errors.Join(err, s.settle(ctx, ps[k], left, false)); err != nil {
			s.log.Error("not all of a deletion is done; the sweeps go on with it", "camera", ps[k].Camera, "files", len(left), "err", err)
		}
		found[k].pending = len(left)
	}
	if !w.asked.IsZero() {
		time.AfterFunc(s.opts.LookAgain, s.lookAgain)
	}
	return rep.Thumbnails, nil
}

// lookAgain has Run sweep soon, to store the files with a deletion that
// turned up late.
func (s *Sweeper) lookAgain() {
	select {
	case s.again <- struct{}{}:
	default: // it will already
	}
}

func (s *Sweeper) names(held []archive.Held) []string {
	out := make([]string, len(held))
	for k, h := range held {
		out[k] = archive.NameOf(s.opts.ArchiveDir, h.Segment)
	}
	return out
}

// taken is what take removed.
type taken struct {
	segments int
	bytes    int64
}

// take removes the files that are closed and returns those that are left:
// still being written, or not to be removed, of which the first is the error.
func (s *Sweeper) take(ctx context.Context, held []archive.Held, rep *Report) (done taken, left []archive.Held, first error) {
	failed := 0
	for k, h := range held {
		if err := ctx.Err(); err != nil {
			return done, append(left, held[k:]...), err
		}
		if h.Writing {
			left = append(left, h)
			continue
		}
		if err := s.remove(ctx, h.Segment, reasonOwner, rep); err != nil {
			if failed++; first == nil {
				first = err
			}
			if stays := (*archive.StaysError)(nil); errors.As(err, &stays) {
				h.Path = stays.Path // it can be a second copy, elsewhere than the one that went
			}
			left = append(left, h)
			continue
		}
		done.segments++
		done.bytes += h.Bytes
	}
	if failed > 1 {
		first = fmt.Errorf("%w (and %d more files)", first, failed-1)
	}
	return done, left, first
}

// settle ends a stored deletion when nothing of it is left to wait for, or
// when its time is up, and keeps it with the files left otherwise.
func (s *Sweeper) settle(ctx context.Context, p store.PendingDeletion, left []archive.Held, up bool) error {
	w := s.waits[p.ID]
	if up || len(left) == 0 && w.asked.IsZero() {
		return s.done(ctx, p)
	}
	return s.repo.KeepPending(ctx, p.ID, s.waited(w), s.names(left))
}

func (s *Sweeper) done(ctx context.Context, p store.PendingDeletion) error {
	delete(s.waits, p.ID)
	return s.repo.DonePending(ctx, p.ID)
}

// goOnWithPending goes on with the owner's deletions that are not over; one
// that fails stops none of the others. While the archive is not there they
// wait, and that time does not count.
func (s *Sweeper) goOnWithPending(ctx context.Context, rep *Report) error {
	pending, err := s.repo.Pending(ctx)
	if err != nil || len(pending) == 0 {
		return err
	}
	cams, err := s.idx.Cameras(ctx, s.opts.ArchiveDir)
	if errors.Is(err, archive.ErrRootMissing) || err == nil && len(cams) == 0 { // each was stored for a camera that had a directory
		clear(s.waits)
		s.log.Warn("the owner's deletions wait: the archive is not there", "err", err)
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range pending {
		errs = append(errs, s.goOnWith(ctx, p, rep))
	}
	return errors.Join(errs...)
}

// goOnWith goes on with one stored deletion, and tells of it when it removed
// something, when nothing it waited for is left, and when it gives up after
// longestWait.
func (s *Sweeper) goOnWith(ctx context.Context, p store.PendingDeletion, rep *Report) error {
	files, err := s.filesOf(ctx, p)
	if err != nil {
		return err
	}
	if _, ok := s.waits[p.ID]; !ok { // stored by an earlier run, or before the archive went away
		w := wait{since: s.idx.Now().Add(-p.Waited - startCounts)}
		if err := s.repo.KeepPending(ctx, p.ID, s.waited(w), files); err != nil { // before the files: one of them can be what ends each run
			return err
		}
		s.waits[p.ID] = w
	}
	late, unlisted := s.late(ctx, p) // an error keeps the others neither from going nor waiting
	files = append(files, late...)
	held, err := s.idx.Named(ctx, s.opts.ArchiveDir, p.Camera, files, p.From)
	if err != nil {
		return errors.Join(unlisted, err)
	}
	done, left, failed := s.take(ctx, held, rep)
	rep.ByOwner += done.segments
	up := s.waited(s.waits[p.ID]) >= longestWait
	err = s.settle(ctx, p, left, up)
	if done.segments > 0 || len(files) > 0 && (up || len(left) == 0) {
		s.opts.OnOwnerDeletion(OwnerDeletion{Camera: p.Camera, From: p.From, To: p.To, Segments: done.segments, Bytes: done.bytes, Pending: len(left), GaveUp: up && len(left) > 0})
	}
	return errors.Join(unlisted, failed, err)
}

// filesOf is the files stored with a deletion. A hive up to v0.1.13 stored
// none: once, those of its range that began before the request, unless the
// clock is behind that, when they can be new.
func (s *Sweeper) filesOf(ctx context.Context, p store.PendingDeletion) ([]string, error) {
	if !p.Nameless {
		return s.repo.PendingFiles(ctx, p.ID)
	}
	if s.opts.Now().Before(p.CreatedAt) {
		return nil, nil
	}
	return s.inRange(ctx, p, func(archive.Held) bool { return true })
}

// late is the files of a deletion's range that turned up since it was asked
// for, and within lateBy, by the hive's own clock: the names alone do not
// tell them from new ones once the wall clock was set back, and then none is
// taken any more. The first look at lateBy or after it is the last.
func (s *Sweeper) late(ctx context.Context, p store.PendingDeletion) ([]string, error) {
	w := s.waits[p.ID]
	if w.asked.IsZero() {
		return nil, nil
	}
	if s.clockWentBack(w) {
		s.waits[p.ID] = wait{since: w.since}
		return nil, nil
	}
	until := w.since.Add(lateBy)
	files, err := s.inRange(ctx, p, func(h archive.Held) bool { return !h.First.Before(w.since) && !h.First.After(until) })
	if err == nil && !s.idx.Now().Before(until) {
		s.waits[p.ID] = wait{since: w.since}
	}
	return files, err
}

// inRange names the files of a deletion's range that began before it was
// asked for, of those that is picks.
func (s *Sweeper) inRange(ctx context.Context, p store.PendingDeletion, is func(archive.Held) bool) ([]string, error) {
	held, err := s.idx.Holding(ctx, s.opts.ArchiveDir, p.Camera, p.From, minTime(p.To, p.CreatedAt))
	return s.names(slices.DeleteFunc(held, func(h archive.Held) bool { return !is(h) })), err
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
