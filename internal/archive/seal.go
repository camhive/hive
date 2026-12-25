package archive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"filippo.io/age"
)

// The archive encrypted at rest (ADR-0019): a closed segment or export is
// sealed to the archive key's public half as <name>.mp4.age, and opened
// again only with the private half, which the owner unlocks.

// SealedExt ends the name of a file sealed to the archive key.
const SealedExt = ".age"

// sealingExt ends the temp file a seal is written to; ParsePath ignores it
// and the next sealing pass removes it if a crash left it behind.
const sealingExt = SealedExt + tempExt

const tempExt = ".tmp"

// tempOf is the temp file, beside it, that path is written to first.
func tempOf(path string) string {
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+tempExt)
}

// ErrLocked means a file is sealed and the archive key is locked: the owner
// has not unlocked it since the hive started, or locked it again.
var ErrLocked = errors.New("archive: the archive is locked")

// Sealed says whether the segment's file is sealed to the archive key.
func (s Segment) Sealed() bool { return IsSealed(s.Path) }

// IsSealed says whether a file is sealed to the archive key, by its name.
func IsSealed(path string) bool { return strings.HasSuffix(path, SealedExt) }

// SealFile seals a closed plain file to the archive key as path+SealedExt:
// written to a temp file, synced, renamed into place, then the plain file
// removed. A sealed file already there is kept (it was synced before its
// rename, so a crash after the rename left it whole) and only the plain
// one goes. It returns the sealed file's path.
func SealFile(path string, to age.Recipient) (string, error) {
	out := path + SealedExt
	if _, err := os.Stat(out); errors.Is(err, os.ErrNotExist) {
		tmp, err := sealTemp(path, out, to)
		if err != nil {
			return "", err
		}
		if err := putTemp(tmp, out); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return out, nil
}

// sealTemp encrypts src into a synced temp file beside out and returns it.
func sealTemp(src, out string, to age.Recipient) (string, error) {
	in, err := os.Open(src) //nolint:gosec // a segment or export path the hive listed itself
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	tmp := tempOf(out)
	if err := writeSynced(tmp, func(w io.Writer) error { return SealTo(w, in, to) }); err != nil {
		return "", err
	}
	return tmp, nil
}

// putTemp renames a temp file to out (or removes it on failure).
func putTemp(tmp, out string) error {
	if err := os.Rename(tmp, out); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	syncDir(filepath.Dir(out))
	return nil
}

// writeSynced creates path (it must not exist), fills it with write and
// syncs it; on any failure the file is removed.
func writeSynced(path string, write func(io.Writer) error) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // a temp name beside our own file
	if err != nil {
		return err
	}
	err = write(f)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}

// SealTo copies r to w sealed to the archive key.
func SealTo(w io.Writer, r io.Reader, to age.Recipient) error {
	enc, err := age.Encrypt(w, to)
	if err != nil {
		return err
	}
	if _, err := io.Copy(enc, r); err != nil {
		return err
	}
	return enc.Close()
}

// syncDir makes a rename in dir durable where the platform can (Windows
// cannot open a directory for syncing; NTFS journals the rename).
func syncDir(dir string) {
	d, err := os.Open(dir) //nolint:gosec // our own archive directory
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// OpenSealed opens a sealed file with the archive keys: random access, so
// a read deep into the file decrypts only the chunks it touches.
func OpenSealed(path string, keys ...age.Identity) (SegmentFile, error) {
	f, err := os.Open(path) //nolint:gosec // a path the hive listed itself
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	r, size, err := age.DecryptReaderAt(f, st.Size(), keys...)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("archive: %s: %w", path, err)
	}
	return sealedFile{ReaderAt: r, Closer: f, size: size}, nil
}

// sealedFile is a sealed file read through its decryption.
type sealedFile struct {
	io.ReaderAt
	io.Closer
	size int64
}

// Size implements SegmentFile: the plain size.
func (f sealedFile) Size() int64 { return f.size }

// oneEach keeps one file per segment (camera, stream and start): a sealed
// file wins over its plain leftover, then the file in its day directory
// over a copy elsewhere.
func oneEach(segs []Segment) []Segment {
	out, _ := oneEachLeft(segs)
	return out
}

// oneEachLeft is oneEach, and the second copies it did not keep: not a
// plain file beside its own seal, which the sealer removes.
func oneEachLeft(segs []Segment) (kept, left []Segment) {
	at := map[segKey]int{}
	kept = make([]Segment, 0, len(segs))
	for _, s := range segs {
		k := key(s.Camera, s.Stream, s.Start)
		j, seen := at[k]
		switch {
		case !seen:
			at[k] = len(kept)
			kept = append(kept, s)
			continue
		case better(s, kept[j]):
			kept[j], s = s, kept[j]
		}
		if s.Path+SealedExt != kept[j].Path {
			left = append(left, s)
		}
	}
	return kept, left
}

// better says whether a is the file to keep of two for one segment.
func better(a, b Segment) bool {
	if a.Sealed() != b.Sealed() {
		return a.Sealed()
	}
	return a.Path == placed(a) && b.Path != placed(b)
}

// WritingWindow is how recently the newest file of a stream was modified
// while the engine still writes it (parts are written every second).
const WritingWindow = 2 * time.Minute

// StillWriting says whether the engine may still write seg: the newest of
// its stream, modified within WritingWindow. Retention and sealing leave
// such a file alone.
func StillWriting(seg Segment, modified, now time.Time) bool {
	return !seg.Complete && now.Sub(modified) < WritingWindow
}

// Seal seals the closed plain segments under root to the archive key and
// points their rows at the sealed files (ADR-0019 §2). Each row is filled
// from the plain file first, so the timeline knows the segment while the
// archive is locked. What a crash left behind is finished: a temp seal is
// removed, a plain file beside its seal goes. A segment that cannot be
// sealed is reported in the error and the pass goes on with the others;
// the pass stops with ctx. The index lock is taken per segment, so a long
// first pass (encryption switched on over a large archive) does not hold
// reconciles back. A day directory that held no plain segment after a
// pass is read again only once it changed, and every FullEvery (ADR-0009
// addendum). Running it again changes nothing. It returns how many
// segments it sealed.
func (i *Index) Seal(ctx context.Context, root string, to age.Recipient, now time.Time) (int, error) {
	i.sealMu.Lock() // one pass at a time: the passes share what they saw
	defer i.sealMu.Unlock()
	began := i.now()
	if i.sealFull.IsZero() { // the first pass reads everything anyway; the hourly ones fall half an hour off Refresh's
		i.sealFull = began.Add(-FullEvery / 2)
	}
	full := began.Sub(i.sealFull) >= FullEvery
	t, err := i.readTree(root, func(dir string, mod time.Time) bool {
		last, ok := i.sealed[dir]
		return !full && ok && last.Equal(mod)
	})
	if errors.Is(err, ErrRootMissing) {
		return 0, nil // no archive yet, or its disk is gone: the reconcile reports that
	}
	if err != nil {
		return 0, err
	}
	removeTempSeals(t.segs)
	markIncomplete(t.segs)
	plain := map[string]bool{}
	thumbErr := i.sealThumbnails(ctx, t, to, plain) // small, so before the footage
	n, err := i.sealAll(ctx, t.segs, to, now, plain)
	err = errors.Join(thumbErr, err)
	if ctx.Err() == nil {
		i.sealed = daysWithout(t, plain, began)
		if full {
			i.sealFull = began
		}
	}
	return n, err
}

// sealAll seals the closed plain segments of segs, notes in plain the
// directories where plain ones are left, and stops with ctx.
func (i *Index) sealAll(ctx context.Context, segs []Segment, to age.Recipient, now time.Time, plain map[string]bool) (int, error) {
	n := 0
	var failed []error
	for _, seg := range segs {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		if seg.Sealed() {
			continue
		}
		sealed, err := false, error(nil)
		if closed(seg, now) {
			sealed, err = i.sealLocked(ctx, seg, to)
		} else {
			plain[filepath.Dir(seg.Path)] = true
		}
		if err != nil {
			plain[filepath.Dir(seg.Path)] = true
			failed = append(failed, err)
		}
		if sealed {
			n++
		}
	}
	return n, errors.Join(failed...)
}

// sealLocked is sealOne under the index lock.
func (i *Index) sealLocked(ctx context.Context, seg Segment, to age.Recipient) (bool, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.sealOne(ctx, seg, to)
}

// closed: the engine no longer writes the plain file.
func closed(seg Segment, now time.Time) bool {
	st, err := os.Stat(seg.Path)
	return err == nil && !StillWriting(seg, st.ModTime(), now)
}

// sealOne seals one closed plain segment and stores its row; sealed is
// false when the plain file was only the leftover beside its seal. The
// seal is written first, then put in place of the plain file under the
// place lock: a deletion meanwhile takes the seal with it.
func (i *Index) sealOne(ctx context.Context, seg Segment, to age.Recipient) (sealed bool, err error) {
	if _, err := os.Stat(seg.Path); errors.Is(err, os.ErrNotExist) {
		return false, nil // deleted (retention, the owner) since the listing
	}
	out := seg.Path + SealedExt
	tmp := "" // none: the seal is there, the plain file is its leftover
	if _, err := os.Stat(out); errors.Is(err, os.ErrNotExist) {
		if err := i.fill(&seg); err != nil {
			i.log.Warn("segment unreadable; sealed as it is", "path", seg.Path, "err", err)
		}
		if tmp, err = sealTemp(seg.Path, out, to); err != nil {
			return false, fmt.Errorf("archive: seal %s: %w", seg.Path, err)
		}
	}
	i.sealedDuring()
	return i.placeSealed(ctx, seg, tmp, out)
}

// placeSealed puts the seal tmp at out instead of seg's plain file and
// points the row at it; with no tmp it removes the plain leftover beside
// out. A plain file deleted meanwhile takes the seal with it.
func (i *Index) placeSealed(ctx context.Context, seg Segment, tmp, out string) (bool, error) {
	i.place.Lock()
	defer i.place.Unlock()
	if _, err := os.Lstat(seg.Path); errors.Is(err, fs.ErrNotExist) {
		if tmp != "" {
			_ = os.Remove(tmp)
		}
		return false, nil // deleted while it was sealed
	}
	if tmp != "" {
		if err := putTemp(tmp, out); err != nil {
			return false, fmt.Errorf("archive: seal %s: %w", seg.Path, err)
		}
	}
	if err := os.Remove(seg.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("archive: seal %s: %w", seg.Path, err)
	}
	if tmp == "" {
		return false, nil
	}
	st, err := os.Stat(out)
	if err != nil {
		return false, err
	}
	seg.Path, seg.Bytes, seg.Complete = out, st.Size(), true
	return true, i.repo.Upsert(ctx, toRow(seg))
}

// removeTempSeals removes the temp files of segments' seals a crash cut
// off; only Seal writes them, under the index lock, so none is in
// progress. A thumbnail's may be (RemoveOrphanThumbnails takes those).
func removeTempSeals(segs []Segment) {
	dirs := map[string]bool{}
	for _, s := range segs {
		dirs[filepath.Dir(s.Path)] = true
	}
	for d := range dirs {
		tmps, _ := filepath.Glob(filepath.Join(d, ".*.mp4"+sealingExt)) // the pattern is fixed and valid
		for _, t := range tmps {
			_ = os.Remove(t)
		}
	}
}
