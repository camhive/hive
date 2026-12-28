package video

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"sync"
	"time"
)

// logBacklog is what waits for the log's disk of one start of the engine: hours of one
// that is well, minutes of one that warns every second.
const logBacklog = 256 << 10

// logLast is how long the end of an engine waits for its last lines.
const logLast = time.Second

// engineLog takes the output of the engines that a MediaMTX starts, one after the other,
// and writes it to their logs without ever keeping an engine waiting, or the start of the
// next. MediaMTX writes under one lock that its API and all recorders take: a disk that
// stands still would stop every Camera, whichever disk they record to (ADR-0002, #294).
// What the disk does not take is counted.
//
// One writer does all that touches the disk. It is there while something waits, so at most
// one waits for the disk, however many engines start meanwhile. It has a file open only to
// write to it: a new process first closes what it has inherited, and on some file systems
// (FUSE, NFS) that waits for the disk too, so the next engine would not start.
type engineLog struct {
	open func(fresh bool) (io.WriteCloser, error) // the log; a new one, the one before is kept
	log  *slog.Logger

	mu   sync.Mutex
	runs []run         // that wait for the writer, the oldest first
	idle chan struct{} // closed when the writer has nothing left; nil without a writer

	// The writer's own.
	fresh   bool // a new file is to begin
	lost    lost // by a disk that refused it, not said yet
	refused bool // the last write
}

// run is what one start of the engine has said and the writer has not taken yet.
type run struct {
	fresh    bool // it begins a new file
	text     []byte
	from, to time.Time // of the text
	dropped  lost      // after the text
}

// lost are lines that are in no file.
type lost struct {
	lines    int
	from, to time.Time
}

func (l *lost) add(more lost) {
	if more.lines == 0 {
		return
	}
	if l.lines == 0 {
		l.from = more.from
	}
	l.lines, l.to = l.lines+more.lines, more.to
}

func (l *lost) String() string {
	const clock = "2006/01/02 15:04:05" // MediaMTX's
	return fmt.Sprintf("\n[the hive dropped %d lines here, %s to %s: the disk did not take them]\n", l.lines, l.from.Format(clock), l.to.Format(clock))
}

func linesOf(p []byte) int { return bytes.Count(p, []byte("\n")) }

func newEngineLog(path string, log *slog.Logger) *engineLog {
	return &engineLog{open: func(fresh bool) (io.WriteCloser, error) { return openEngineLog(path, fresh) }, log: log}
}

// openEngineLog opens the log to write at its end. A fresh one is empty, and the one before
// is kept as path.1 when it says something: why its engine died, perhaps.
func openEngineLog(path string, fresh bool) (*os.File, error) {
	flags := os.O_CREATE | os.O_APPEND | os.O_WRONLY
	if fresh {
		flags |= os.O_TRUNC
		_ = os.Chmod(path, 0o600) // older Hives made it for all to read
		if st, err := os.Stat(path); err == nil && st.Size() > 0 {
			_ = os.Rename(path, path+".1") // else it is lost, as it always was
		}
	}
	return os.OpenFile(path, flags, 0o600) //nolint:gosec // WorkDir is ours
}

// begin is told before an engine starts, once the one before has ended. What is kept of
// the earlier ones is what would be on the disk without the wait: the last that said
// something.
func (l *engineLog) begin() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n := len(l.runs); n > 0 && len(l.runs[n-1].text) == 0 {
		l.runs = l.runs[:n-1]
	}
	l.runs = append(l.runs, run{fresh: true})
	l.runs = slices.Delete(l.runs, 0, max(0, len(l.runs)-2))
	l.wake()
}

// Write implements io.Writer for the engine's output; it never fails and never waits for
// the file.
func (l *engineLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.runs) == 0 { // the writer has the beginning
		l.runs = append(l.runs, run{})
	}
	r, now := &l.runs[len(l.runs)-1], time.Now()
	if r.dropped.lines > 0 || len(r.text)+len(p) > logBacklog {
		r.dropped.add(lost{lines: linesOf(p), from: now, to: now})
	} else {
		if len(r.text) == 0 {
			r.from = now
		}
		r.text, r.to = append(r.text, p...), now
	}
	l.wake()
	return len(p), nil
}

// end is told once the engine has ended and its output is read to the end. It waits for
// the file, but not for a disk that stands still: that one gets the rest when it can.
func (l *engineLog) end() {
	l.mu.Lock()
	idle := l.idle
	l.mu.Unlock()
	if idle == nil {
		return
	}
	select {
	case <-idle:
	case <-time.After(logLast):
	}
}

// wake sees to it that there is a writer. The caller holds the lock.
func (l *engineLog) wake() {
	if l.idle == nil {
		l.idle = make(chan struct{})
		go l.write()
	}
}

func (l *engineLog) write() {
	for {
		l.mu.Lock()
		if len(l.runs) == 0 {
			close(l.idle)
			l.idle = nil
			l.mu.Unlock()
			return
		}
		r := l.runs[0]
		l.runs = slices.Delete(l.runs, 0, 1)
		l.mu.Unlock()
		l.put(r)
	}
}

func (l *engineLog) put(r run) {
	l.fresh = l.fresh || r.fresh
	n, err := l.append(r.text)
	if err != nil {
		l.lost.add(lost{lines: linesOf(r.text[n:]), from: r.from, to: r.to})
	}
	l.lost.add(r.dropped)
	if err == nil && r.dropped.lines > 0 {
		_, err = l.append(nil)
	}
	l.tell(err)
}

// append writes p after a line for what was lost before it.
func (l *engineLog) append(p []byte) (int, error) {
	f, err := l.open(l.fresh)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	l.fresh = false
	if l.lost.lines > 0 {
		if _, err := io.WriteString(f, l.lost.String()); err != nil {
			return 0, err
		}
		l.lost = lost{}
	}
	return f.Write(p)
}

// tell has the Hive's own log say it once when the disk begins to refuse the engine's, and
// once when it takes it again.
func (l *engineLog) tell(err error) {
	switch {
	case err != nil && !l.refused:
		l.log.Warn("the video engine's log cannot be written; its lines are lost and counted", "err", err)
	case err == nil && l.refused:
		l.log.Info("the video engine's log is written again")
	}
	l.refused = err != nil
}
