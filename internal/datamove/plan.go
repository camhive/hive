package datamove

import (
	"errors"
	"io/fs"
	"path/filepath"
	"sort"
	"time"

	"github.com/camhive/hive/internal/archive"
)

// Fill is how full the move lets the new disk get with footage: the rest
// is the hive's room to record and the space rule's to work in.
const Fill = 0.8

// segment is one archive file to move.
type segment struct {
	rel   string // below the archive directory
	of    footage
	start time.Time
	size  int64
}

// footage names the segment a file belongs to, wherever it lies.
type footage struct {
	camera, stream string
	start          int64 // Unix nanoseconds
}

// listing is what the archive directory holds.
type listing struct {
	root     string               // where the archive really is (archive_dir with its links resolved)
	segments []segment            // the footage
	thumbs   map[footage][]string // its thumbnails (#205), below the archive directory
	unusual  []string             // entries that are neither directories nor regular files (links, devices), or too large for the thumbnail they are named as: not copied, reported
}

// listSegments lists the archive at its real place: archive_dir may be a
// symbolic link to another disk. Inside it, links are not followed (the
// engine writes none); they are reported. Other files (a seal cut off by
// a crash, the health probe) are not footage. A missing archive is empty.
func listSegments(dir string) (listing, error) {
	root, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return listing{root: dir}, nil
	}
	if err != nil {
		return listing{}, err
	}
	l := listing{root: root, thumbs: map[footage][]string{}}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir():
			return nil
		case !d.Type().IsRegular():
			l.unusual = append(l.unusual, p)
			return nil
		}
		return l.add(p, d)
	})
	return l, err
}

// add takes a segment or a thumbnail; other files are neither.
func (l *listing) add(path string, d fs.DirEntry) error {
	rel, err := filepath.Rel(l.root, path)
	if err != nil {
		return err
	}
	t, isThumb := archive.ParseThumbnail(l.root, path)
	seg, isSegment := archive.ParsePath(l.root, path)
	if !isThumb && !isSegment {
		return nil // looked at no further: the old hive may still make and remove such files
	}
	info, err := d.Info()
	if err != nil {
		return err
	}
	if isThumb {
		if info.Size() > archive.MaxThumbnail+1<<10 { // more than a sealed one adds: no hive wrote it
			l.unusual = append(l.unusual, path)
			return nil
		}
		of := footage{t.Camera, t.Stream, t.Segment.UnixNano()}
		l.thumbs[of] = append(l.thumbs[of], rel)
		return nil
	}
	l.segments = append(l.segments, segment{rel: rel, of: footage{seg.Camera, seg.Stream, seg.Start.UnixNano()}, start: seg.Start, size: info.Size()})
	return nil
}

// fit splits segs into what is copied, newest first, while the disk's used
// bytes stay within limit, and what is left behind: once one does not fit,
// every older one stays too, so the new disk holds the most recent days
// without gaps. A segment the new disk already has (a resumed move) costs
// nothing more and is always kept.
func fit(segs []segment, have map[string]int64, used, limit int64) (take, skip []segment) {
	sorted := append([]segment(nil), segs...)
	sort.Slice(sorted, func(a, b int) bool {
		if !sorted[a].start.Equal(sorted[b].start) {
			return sorted[a].start.After(sorted[b].start)
		}
		return sorted[a].rel < sorted[b].rel
	})
	full := false
	for _, s := range sorted {
		if size, ok := have[s.rel]; ok && size == s.size {
			take = append(take, s)
			continue
		}
		if full || used+s.size > limit {
			full = true
			skip = append(skip, s)
			continue
		}
		used += s.size
		take = append(take, s)
	}
	return take, skip
}

// limit is how many bytes of the disk may be used once the footage is
// copied: Fill of it, and never into the hive's free-space floor, or the
// new hive's sweeper would delete what was just copied.
func limit(total, minFree int64) int64 {
	return min(int64(Fill*float64(total)), total-minFree)
}
