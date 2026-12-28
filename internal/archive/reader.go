package archive

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ErrNoFootage means nothing was recorded in the span asked for.
var ErrNoFootage = errors.New("archive: no footage in the span")

// Reader serves spans of the archive as fragmented MP4 for playback, sound
// and export (ADR-0009, ADR-0019 §6): it opens the segments itself through
// a SegmentOpener, cuts them to the span and joins them across segment
// boundaries, without transcoding. Memory stays bounded by about one
// fragment and one group of pictures per track, however long the span.
type Reader struct {
	root string
	open SegmentOpener
	log  *slog.Logger
}

// ReaderOption customises a Reader.
type ReaderOption func(*Reader)

// WithReaderLogger is told of recordings that do not play to their end.
func WithReaderLogger(l *slog.Logger) ReaderOption { return func(r *Reader) { r.log = l } }

// NewReader reads the archive under root (ARCHIVE/<camera>/<stream>/ and
// its day directories).
func NewReader(root string, open SegmentOpener, opts ...ReaderOption) *Reader {
	r := &Reader{root: root, open: followFiled(open), log: slog.New(slog.DiscardHandler)}
	for _, o := range opts {
		o(r)
	}
	return r
}

// followFiled opens a segment where it was listed or, when it was filed
// into its day directory since, there: a file only ever moves that way.
func followFiled(open SegmentOpener) SegmentOpener {
	return func(seg Segment) (SegmentFile, error) {
		f, err := open(seg)
		if to := placed(seg); errors.Is(err, fs.ErrNotExist) && to != seg.Path {
			seg.Path = to
			return open(seg)
		}
		return f, err
	}
}

// Span returns the footage of a stream from start for length. The answer
// streams as the caller reads it; Close it to stop early. Errors found
// before the first byte (no footage, an unreadable first segment) are
// returned here; later ones end the stream with that error.
func (r *Reader) Span(ctx context.Context, camera, stream string, start time.Time, length time.Duration) (io.ReadCloser, error) {
	all, err := r.segments(camera, stream, start, start.Add(length))
	if err != nil {
		return nil, err
	}
	segs := pickSegments(all, start, start.Add(length))
	if len(segs) == 0 {
		return nil, ErrNoFootage
	}
	last := segs[len(segs)-1]
	closed := last.Sealed() || last.Start.Before(all[len(all)-1].Start) // the engine writes the newest
	return streamOut(ctx, func(w io.Writer) error { return r.writeSpan(ctx, w, segs, closed, start, length) })
}

// segments lists a stream's segment files that can hold [from, to), oldest
// first. The files are the truth (ADR-0009): the one being written is there
// before the index knows it. The stream directory is read first, then the
// day directories named from two days before from to one day after to (a
// local date is within a day of the UTC one, a segment shorter than a
// day): a segment filed meanwhile is found in its day.
func (r *Reader) segments(camera, stream string, from, to time.Time) ([]Segment, error) {
	if !plainName(camera) || !plainName(stream) {
		return nil, ErrNoFootage
	}
	dir := filepath.Join(r.root, camera, stream)
	out, days, err := r.list(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoFootage
	}
	if err != nil {
		return nil, err
	}
	for _, d := range around(days, from, to) {
		segs, _, err := r.list(filepath.Join(dir, d))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		out = append(out, segs...)
	}
	out = oneEach(out)
	sort.Slice(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	return out, nil
}

// around keeps the day directories that can hold [from, to): from two
// days before from to one day after to.
func around(days []string, from, to time.Time) []string {
	first, last := from.UTC().AddDate(0, 0, -2).Format(dayLayout), to.UTC().AddDate(0, 0, 1).Format(dayLayout)
	var out []string
	for _, d := range days {
		if d >= first && d <= last {
			out = append(out, d)
		}
	}
	return out
}

// list reads one directory: its segment files and its day directories.
func (r *Reader) list(dir string) ([]Segment, []string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	var segs []Segment
	var days []string
	for _, e := range entries {
		if e.IsDir() {
			if isDay(e.Name()) {
				days = append(days, e.Name())
			}
			continue
		}
		if seg, ok := ParsePath(r.root, filepath.Join(dir, e.Name())); ok {
			segs = append(segs, seg)
		}
	}
	return segs, days, nil
}

// plainName is a single path element: no separators, not "." or "..".
func plainName(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, `/\`)
}

// streamOut runs write in the background and returns what it writes. It
// returns once the first byte is ready, or with write's error when it ends
// without writing anything.
func streamOut(ctx context.Context, write func(io.Writer) error) (io.ReadCloser, error) {
	pr, pw := io.Pipe()
	first := &firstWrite{w: pw, ready: make(chan struct{})}
	done := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() { _ = pw.CloseWithError(ctx.Err()) }) // ends a blocked write too
	go func() {
		defer stop()
		err := write(first)
		_ = pw.CloseWithError(err)
		done <- err
	}()
	select {
	case <-first.ready:
		return pr, nil
	case err := <-done:
		_ = pr.Close()
		if err == nil {
			err = ErrNoFootage
		}
		return nil, err
	}
}

// firstWrite tells when the first byte is about to be written.
type firstWrite struct {
	w     io.Writer
	ready chan struct{}
	once  bool
}

func (f *firstWrite) Write(p []byte) (int, error) {
	if !f.once {
		f.once = true
		close(f.ready)
	}
	return f.w.Write(p)
}
