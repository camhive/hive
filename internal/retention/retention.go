// Package retention is the only code in the hive that deletes footage
// (ADR-0009): by its rules, and when the owner asks (ADR-0016, owner.go). Old exports go first (#59): they are copies, so footage is
// deleted for space only when that was not enough. Then two rules, in order:
// segments older than the camera's day limit go; then, while free space on
// the archive disk is below the threshold, the oldest complete segment
// across all cameras goes. The file
// currently being written is never touched, every deletion is logged, and
// when the target cannot be met the hive raises storage.low rather than
// stopping to record.
package retention

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/export"
	"github.com/camhive/hive/internal/store"
)

// ErrInvalidPolicy wraps policy validation failures.
var ErrInvalidPolicy = errors.New("retention: invalid policy")

// errCameraDays marks a failed read of the cameras' own retention.
var errCameraDays = errors.New("retention: cameras' retention")

// Policy says what to keep. Zero values disable a rule.
type Policy struct {
	DefaultDays int // keep footage this many days; 0 = unlimited
	// CameraDays reads, at every sweep, the cameras that keep footage for
	// their own number of days (#61; camera id -> days, 0 = unlimited).
	// Cameras missing from it, or all when nil, follow DefaultDays.
	CameraDays   func(ctx context.Context) (map[string]int, error)
	MinFreeBytes int64 // keep at least this much free on the archive disk
	// MaxDays caps every retention setting from the license
	// (archive.retention_days_max); nil or -1 means no cap.
	MaxDays func() int
}

// Validate rejects negative limits. A camera's own days are validated
// where the owner sets them (internal/domain/camera).
func (p Policy) Validate() error {
	if p.DefaultDays < 0 || p.MinFreeBytes < 0 {
		return fmt.Errorf("%w: limits must not be negative", ErrInvalidPolicy)
	}
	return nil
}

// cameraDays reads the cameras' own retention for one sweep.
func (p Policy) cameraDays(ctx context.Context) (map[string]int, error) {
	if p.CameraDays == nil {
		return nil, nil
	}
	own, err := p.CameraDays(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errCameraDays, err)
	}
	return own, nil
}

// days is how long camera keeps footage: its own days, else the default.
func (p Policy) days(own map[string]int, camera string) int {
	if d, ok := own[camera]; ok {
		return p.cap(d)
	}
	return p.cap(p.DefaultDays)
}

// cap applies the licensed maximum: a cap always wins over "unlimited".
func (p Policy) cap(days int) int {
	if p.MaxDays == nil {
		return days
	}
	m := p.MaxDays()
	if m <= 0 {
		return days
	}
	if days == 0 || days > m {
		return m
	}
	return days
}

// FS is the filesystem the sweeper acts on (real disk or a test double).
type FS interface {
	Remove(path string) error
	Free(dir string) (int64, error) // bytes available to us on dir's volume
}

// Options tune the sweeper.
type Options struct {
	FS           FS               // default: the real filesystem
	Now          func() time.Time // default: time.Now
	OnStorageLow func(free int64) // called when the space target cannot be met
	OnStorageOK  func(free int64) // called when a sweep meets the space target
	OnSpaceOff   func()           // called by every sweep with the space rule switched off (MinFreeBytes 0)
	Present      func() bool      // whether the archive is there to measure; default: always
	ArchiveDir   string           // the volume to measure
	Logger       *slog.Logger
	// OnOwnerDeletion is called when a sweep removed files of an owner's
	// deletion that had to wait, when nothing of it is left, and when it
	// gave up on what is.
	OnOwnerDeletion func(OwnerDeletion)
	// LookAgain is how soon after an owner's deletion Run looks for files
	// that turned up late; default: 10 seconds.
	LookAgain time.Duration
	Exports   Exports // old exports to remove first; nil: none
}

// Exports is what the sweeper needs from the export manager.
type Exports interface {
	Prune(ctx context.Context, now time.Time) (export.Pruned, error)
	Remove(ctx context.Context, match export.Footage, dryRun bool) (export.Pruned, error)
}

// Report says what a sweep deleted.
type Report struct {
	ByAge       int
	BySpace     int
	ByOwner     int   // segments an owner's deletion had to wait for (ADR-0016)
	Thumbnails  int   // segments deleted of which a thumbnail stays for now
	Bytes       int64 // footage
	Exports     int
	ExportBytes int64
}

// Limits are the hive-wide settings the owner changes at run time (#150,
// ADR-0024 §3): retention_days and min_free_gb.
type Limits struct {
	DefaultDays  int
	MinFreeBytes int64
}

// Sweeper applies a Policy.
type Sweeper struct {
	mu     sync.Mutex // one writer: sweeps and owner deletions never overlap
	idx    *archive.Index
	repo   *store.Segments
	policy Policy // as built; never written, Limits override its two limits
	opts   Options
	log    *slog.Logger

	limMu  sync.Mutex // not mu: a change must not wait for a long sweep
	limits Limits

	waits map[int64]wait // by the id of the stored deletion; under mu
	again chan struct{}  // Run sweeps now

	spaceActive atomic.Bool // the last sweep deleted for space or missed the floor
}

// New creates a Sweeper.
func New(idx *archive.Index, repo *store.Segments, policy Policy, opts Options) *Sweeper {
	if opts.FS == nil {
		opts.FS = osFS{}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.OnStorageLow == nil {
		opts.OnStorageLow = func(int64) {}
	}
	if opts.OnStorageOK == nil {
		opts.OnStorageOK = func(int64) {}
	}
	if opts.OnSpaceOff == nil {
		opts.OnSpaceOff = func() {}
	}
	if opts.OnOwnerDeletion == nil {
		opts.OnOwnerDeletion = func(OwnerDeletion) {}
	}
	if opts.LookAgain == 0 {
		opts.LookAgain = 10 * time.Second
	}
	if opts.Present == nil {
		opts.Present = func() bool { return true }
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Sweeper{idx: idx, repo: repo, policy: policy, opts: opts, log: opts.Logger,
		waits: map[int64]wait{}, again: make(chan struct{}, 1),
		limits: Limits{DefaultDays: policy.DefaultDays, MinFreeBytes: policy.MinFreeBytes}}
}

// Limits returns the hive-wide limits the next sweep applies.
func (s *Sweeper) Limits() Limits {
	s.limMu.Lock()
	defer s.limMu.Unlock()
	return s.limits
}

// SetLimits changes the hive-wide limits from the next sweep on; a sweep
// already running finishes with the old ones.
func (s *Sweeper) SetLimits(l Limits) error {
	if err := (Policy{DefaultDays: l.DefaultDays, MinFreeBytes: l.MinFreeBytes}).Validate(); err != nil {
		return err
	}
	s.limMu.Lock()
	defer s.limMu.Unlock()
	s.limits = l
	return nil
}

// current is the policy with the limits of this moment.
func (s *Sweeper) current() Policy {
	p, l := s.policy, s.Limits()
	p.DefaultDays, p.MinFreeBytes = l.DefaultDays, l.MinFreeBytes
	return p
}

// Sweep applies both rules once.
func (s *Sweeper) Sweep(ctx context.Context) (Report, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.current()
	if err := p.Validate(); err != nil {
		return Report{}, err
	}
	var rep Report
	ownerErr := s.goOnWithPending(ctx, &rep) // stops neither rule: a full disk would stop recording
	segs, err := s.idx.All(ctx)
	if err != nil {
		return rep, errors.Join(ownerErr, err)
	}
	now := s.opts.Now()
	if err := s.pruneExports(ctx, now, &rep); err != nil {
		return rep, errors.Join(ownerErr, err)
	}
	return rep, errors.Join(ownerErr, s.ageThenSpace(ctx, p, segs, now, &rep), s.orphanThumbnails())
}

// orphanThumbnails removes thumbnails whose footage is gone and what a
// crash left of writing one (archive.Index.RemoveOrphanThumbnails).
func (s *Sweeper) orphanThumbnails() error {
	n, err := s.idx.RemoveOrphanThumbnails(s.opts.FS.Remove)
	if n > 0 {
		s.log.Info("thumbnails without footage deleted", "files", n)
	}
	if err != nil {
		return fmt.Errorf("retention: thumbnails: %w", err)
	}
	return nil
}

// ageThenSpace applies the age rule, then the space rule. When the
// cameras' own retention cannot be read the age rule deletes nothing but
// the space rule still runs: a full disk would stop recording. The space
// rule switched off says so (OnSpaceOff); while the archive is not there
// (Present) it does not run and judges nothing (#184 review).
func (s *Sweeper) ageThenSpace(ctx context.Context, p Policy, segs []archive.Segment, now time.Time, rep *Report) error {
	remaining, err := s.byAge(ctx, p, segs, now, rep)
	if err != nil && !errors.Is(err, errCameraDays) {
		return err
	}
	if p.MinFreeBytes == 0 {
		s.spaceActive.Store(false)
		s.opts.OnSpaceOff()
		return err
	}
	if !s.opts.Present() { // free space would measure another disk; deleting would only drop index rows
		s.spaceActive.Store(false)
		s.log.Warn("space rule skipped: the archive is not there")
		return err
	}
	return errors.Join(err, s.freeSpace(ctx, p.MinFreeBytes, remaining, rep))
}

// pruneExports removes old exports first: they are copies of footage.
func (s *Sweeper) pruneExports(ctx context.Context, now time.Time, rep *Report) error {
	if s.opts.Exports == nil {
		return nil
	}
	p, err := s.opts.Exports.Prune(ctx, now)
	if err != nil {
		return fmt.Errorf("retention: exports: %w", err)
	}
	rep.Exports, rep.ExportBytes = p.Jobs, p.Bytes
	return nil
}

// byAge deletes the segments past their camera's day limit and returns the
// rest. Without the cameras' own retention it deletes nothing (the shorter
// hive-wide value would otherwise apply to every camera) and returns every
// segment with an errCameraDays error.
func (s *Sweeper) byAge(ctx context.Context, p Policy, segs []archive.Segment, now time.Time, rep *Report) ([]archive.Segment, error) {
	own, err := p.cameraDays(ctx)
	if err != nil {
		s.log.Error("age rule skipped", "err", err)
		return segs, err
	}
	remaining := segs[:0:0]
	for _, seg := range segs {
		if !expired(seg, p.days(own, seg.Camera), now) || s.idx.Writing(seg) {
			remaining = append(remaining, seg)
			continue
		}
		if err := s.remove(ctx, seg, "age", rep); err != nil {
			return nil, err
		}
		rep.ByAge++
	}
	return remaining, nil
}

func expired(seg archive.Segment, days int, now time.Time) bool {
	if days == 0 || !seg.Complete {
		return false
	}
	end := seg.Start.Add(seg.Duration)
	return end.Before(now.Add(-time.Duration(days) * 24 * time.Hour))
}

// freeSpace deletes oldest complete segments across cameras until the disk
// has want bytes available, or nothing deletable is left.
func (s *Sweeper) freeSpace(ctx context.Context, want int64, segs []archive.Segment, rep *Report) error {
	candidates := make([]archive.Segment, 0, len(segs))
	for _, seg := range segs {
		if seg.Complete {
			candidates = append(candidates, seg)
		}
	}
	sort.Slice(candidates, func(a, b int) bool { return candidates[a].Start.Before(candidates[b].Start) })
	for _, seg := range candidates {
		free, err := s.opts.FS.Free(s.opts.ArchiveDir)
		if err != nil {
			return fmt.Errorf("retention: free space: %w", err)
		}
		if free >= want {
			s.spaceDone(free, want, rep)
			return nil
		}
		if s.idx.Writing(seg) { // its row is of before it was written on
			continue
		}
		if err := s.remove(ctx, seg, "space", rep); err != nil {
			return err
		}
		rep.BySpace++
	}
	free, err := s.opts.FS.Free(s.opts.ArchiveDir)
	if err != nil {
		return fmt.Errorf("retention: free space: %w", err)
	}
	s.spaceDone(free, want, rep)
	return nil
}

// spaceDone ends the space rule's work of a sweep: it records whether the
// rule is deleting (it deleted, or the floor is still not reached) and
// raises storage.low or ends it.
func (s *Sweeper) spaceDone(free, want int64, rep *Report) {
	s.spaceActive.Store(free < want || rep.BySpace > 0)
	if free < want {
		s.log.Warn("storage low: nothing left to delete", "free", free, "want", want)
		s.opts.OnStorageLow(free)
		return
	}
	s.opts.OnStorageOK(free)
}

// remove deletes every copy of the segment wherever the hive has filed or
// sealed it since its row was read (a file that is gone is fine), its
// thumbnails, the index row, and logs it. When the segment went but a copy
// of it could not be removed, the deletion is logged and the copy that
// stayed is the error; when nothing could be removed, nothing is logged. A
// thumbnail that stays is no error: it is logged and counted, and a later
// sweep takes it (orphanThumbnails), so it stops no rule.
func (s *Sweeper) remove(ctx context.Context, seg archive.Segment, reason string, rep *Report) error {
	removed, stayed := s.idx.RemoveFile(seg, s.opts.FS.Remove)
	switch {
	case errors.Is(stayed, archive.ErrThumbnailStays):
		s.log.Warn("a thumbnail of deleted footage stays for now", "camera", seg.Camera, "stream", seg.Stream, "start", seg.Start, "err", stayed)
		rep.Thumbnails++
		stayed = nil
	case errors.Is(stayed, os.ErrNotExist):
		stayed = nil
	case stayed != nil && removed == "":
		return fmt.Errorf("retention: remove %s: %w", seg.Path, stayed)
	}
	if err := s.idx.Delete(ctx, seg.Camera, seg.Stream, seg.Start); err != nil {
		return err
	}
	rep.Bytes += seg.Bytes
	s.log.Info("segment deleted", "camera", seg.Camera, "stream", seg.Stream, "start", seg.Start, "bytes", seg.Bytes, "reason", reason)
	if err := s.repo.LogDeletion(ctx, store.Deletion{DeletedAt: s.opts.Now().UTC(), Camera: seg.Camera, Stream: seg.Stream, Start: seg.Start, Bytes: seg.Bytes, Reason: reason}); err != nil {
		return err
	}
	if stayed != nil {
		return fmt.Errorf("retention: %s deleted, but a copy of it stays: %w", removed, stayed)
	}
	return nil
}

// Run sweeps now and then every interval until ctx is cancelled, and once
// more soon after an owner's deletion (Options.LookAgain).
func (s *Sweeper) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if rep, err := s.Sweep(ctx); err != nil {
			s.log.Warn("retention sweep", "err", err)
		} else if rep.ByAge+rep.BySpace+rep.ByOwner+rep.Exports > 0 {
			s.log.Info("retention sweep", "by_age", rep.ByAge, "by_space", rep.BySpace, "by_owner", rep.ByOwner, "bytes", rep.Bytes, "exports", rep.Exports, "export_bytes", rep.ExportBytes)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.again:
		}
	}
}

// FreeSpace returns the free bytes on the volume holding dir.
func FreeSpace(dir string) (int64, error) { return osFS{}.Free(dir) }

// osFS is the real filesystem.
type osFS struct{}

// Remove deletes a file, and the day directory it lay in when that left
// it empty (ADR-0009 addendum).
func (osFS) Remove(path string) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	archive.RemoveEmptyDay(path)
	return nil
}
