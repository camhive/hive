package archive

import (
	"errors"
	"io/fs"
	"os"
	"sync"
	"time"
)

// Is the engine still writing a file (#278)? The names do not say: after the
// clock stepped back, a file named ahead of it is the newest of its stream
// and the one being written is not. The file itself does. Every look at a
// plain file (a reconcile's, the sealer's, a deletion's) is remembered, and
// what changed between two looks was written.

// WritingWindow is how long a file goes without a write before it is taken
// for closed on that alone (parts are written every second).
const WritingWindow = 2 * time.Minute

// settleTime is how long is enough when another file of the stream grew
// since: the engine writes one file of a stream at a time. No file is closed
// before the hive has seen it unchanged for that long.
const settleTime = 5 * time.Second

// sight is what the looks at one plain file have told, in the time of the
// hive's clock, whose differences a step of the wall clock does not move.
type sight struct {
	bytes    int64
	modified time.Time
	first    time.Time // the first look at the file at all
	since    time.Time // the first look that found it as it is
	seen     time.Time // the last look
	written  time.Time // its last write, as late as it can have been
	grown    bool      // the look that first found it as it is found it larger than the one before
}

// lookAgain is the sight of a file after a look at now, nil before the first.
// A write happened between the two looks at the latest now; the file's own
// time may say when, if it falls between them. A file never seen before was
// written now for all we know: an engine may have outlived the hive before
// (process_windows.go), and not every disk moves the time of an open file.
func lookAgain(before *sight, bytes int64, modified, now time.Time) sight {
	if before != nil && before.bytes == bytes && before.modified.Equal(modified) {
		same := *before
		same.seen = now
		return same
	}
	s := sight{bytes: bytes, modified: modified, first: now, since: now, seen: now, written: now}
	if before == nil {
		return s
	}
	s.first = before.first
	s.grown = bytes > before.bytes
	if age := now.Sub(modified); age >= 0 && age < now.Sub(before.seen) {
		s.written = now.Add(-age)
	}
	return s
}

// closed says whether the engine has closed the file, when a file of its
// stream last grew at last. It is the only answer there is: for the index as
// for whoever removes or moves the file.
func (s sight) closed(last, now time.Time) bool {
	settled := now.Sub(s.since) >= settleTime
	return settled && (now.Sub(s.written) >= WritingWindow || last.After(s.written))
}

// still is nil while the file at path is as it was seen, and errWrittenOn
// when it is not.
func (s sight) still(path string) error {
	st, err := os.Lstat(path)
	if err == nil && (st.Size() != s.bytes || !st.ModTime().Equal(s.modified)) {
		return errWrittenOn
	}
	return err
}

// watch remembers the looks at plain files.
type watch struct {
	mu    sync.Mutex           // never held across I/O
	files map[string]sight     // by path
	last  map[string]time.Time // by stream: when one of its files last grew
}

// look notes what a look at seg's file at now found.
func (w *watch) look(seg Segment, st fs.FileInfo, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.files == nil {
		w.files, w.last = map[string]sight{}, map[string]time.Time{}
	}
	var before *sight
	if s, ok := w.files[seg.Path]; ok {
		before = &s
	}
	s := lookAgain(before, st.Size(), st.ModTime(), now)
	w.files[seg.Path] = s
	if k := streamKey(seg); s.grown && s.written.After(w.last[k]) { // a file only put there does not grow
		w.last[k] = s.written
	}
}

// move keeps the sight of a file the hive renamed: it is the same file.
func (w *watch) move(from, to string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if s, ok := w.files[from]; ok {
		w.files[to] = s
		delete(w.files, from)
	}
}

// of is the last sight of seg's file and whether that is of a closed one;
// a file never looked at is not.
func (w *watch) of(seg Segment, now time.Time) (sight, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s, ok := w.files[seg.Path]
	return s, ok && s.closed(w.last[streamKey(seg)], now)
}

// firstOf is when seg's file was first looked at, wherever it lay then or
// lies now; zero: never.
func (w *watch) firstOf(seg Segment) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, p := range copiesOf(seg) {
		if s, ok := w.files[p]; ok {
			return s.first
		}
	}
	return time.Time{}
}

// forget drops the files not looked at for FullEvery: gone, sealed, or
// settled in the index.
func (w *watch) forget(now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for p, s := range w.files {
		if now.Sub(s.seen) > FullEvery {
			delete(w.files, p)
		}
	}
}

// lookAt looks at the plain files of segs at one time, those that skip does
// not leave out, so that a write to one is known when another is judged.
func (i *Index) lookAt(segs []Segment, now time.Time, skip func(Segment) bool) {
	for _, seg := range segs {
		if seg.Sealed() || skip(seg) {
			continue
		}
		if st, err := os.Lstat(seg.Path); err == nil {
			i.watch.look(seg, st, now)
		}
	}
	i.watch.forget(now)
}

// Writing says whether the engine may still be writing seg's file, for
// whoever is about to remove or move it: the file changed lately, was seen
// too short a time to tell, or cannot be looked at. A file as the index read
// it when it was closed, a sealed one and one that is gone are not being
// written. The names of the other files play no part.
func (i *Index) Writing(seg Segment) bool {
	for _, p := range copiesOf(seg) {
		st, err := os.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return true
		case IsSealed(p) || seg.Complete && seg.Bytes == st.Size():
			return false
		}
		seg.Path = p
		now := i.now()
		i.watch.look(seg, st, now)
		_, closed := i.watch.of(seg, now)
		return !closed
	}
	return false
}
