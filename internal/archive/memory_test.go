package archive

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
)

// What the index holds of a recording while it fills its row (#293): a
// fragment, however large the file is or says it is.

// inPieces refuses a read of more than a fragment, so that a reader of the
// whole file fails here and does not take the memory of the computer.
type inPieces struct{ SegmentFile }

func (f inPieces) ReadAt(p []byte, off int64) (int, error) {
	if len(p) > maxFragmentBytes {
		return 0, fmt.Errorf("%d MiB asked for at once", len(p)/mebibyte)
	}
	return f.SegmentFile.ReadAt(p, off)
}

// recordingAt writes a recording of seconds seconds with sound, each of which has two
// pictures of picture bytes. With holes, the pictures are not on the disk.
func recordingAt(t *testing.T, path string, seconds, picture int, holes bool) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	f := newLongGOP(t, seconds, picture)
	if !holes {
		if _, err := io.Copy(out, io.NewSectionReader(f, 0, f.Size())); err != nil {
			t.Fatal(err)
		}
		return
	}
	head := make([]byte, 2048)
	for off := int64(0); off < f.Size(); {
		n, _ := f.ReadAt(head, off)
		if _, err := out.WriteAt(head[:n], off); err != nil {
			t.Fatal(err)
		}
		if off == 0 {
			off = int64(len(f.head))
			continue
		}
		off += int64(len(f.frag))
	}
	if err := out.Truncate(f.Size()); err != nil {
		t.Fatal(err)
	}
}

// asked counts the reads of a segment.
type asked struct {
	SegmentFile
	n *int
}

func (f asked) ReadAt(p []byte, off int64) (int, error) {
	*f.n++
	return f.SegmentFile.ReadAt(p, off)
}

// Boxes of eight bytes in a recording as it lies on the disk: the index does
// not ask the disk for each of them.
func TestTheIndexReadsSmallBoxesTogether(t *testing.T) {
	data := buildSegment(t, segmentSpec{seconds: 2, gop: 1})
	moofs, _ := layout(t, data)
	root, reads := t.TempDir(), 0
	putSegment(t, root, t0, insert(data, moofs[1], bytes.Repeat([]byte{0, 0, 0, 8, 'f', 'r', 'e', 'e'}, 100_000)))
	i := newIndex(t, WithOpener(func(s Segment) (SegmentFile, error) {
		f, err := OpenPlain(s)
		return asked{f, &reads}, err
	}))
	if _, err := i.Reconcile(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	if row := rowsOf(t, i)[0]; row.Duration != 2*time.Second || reads > 40 {
		t.Errorf("%v after %d reads", row.Duration, reads)
	}
}

func TestTheIndexDoesNotHoldARecording(t *testing.T) {
	if testing.Short() {
		t.Skip("writes 400 MB")
	}
	if runtime.GOOS == "windows" {
		t.Skip("a file with holes takes its whole size there")
	}
	grown := func(t *testing.T, path string) {
		if err := os.Truncate(path, 6<<30); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name             string
		seconds, picture int
		holes            bool
		after            func(t *testing.T, path string) // it was written, and sealed
		row, sealed      time.Duration
		most             uint64
	}{
		{name: "200 MB", seconds: 40, picture: 2_500_000, row: 40 * time.Second, sealed: 40 * time.Second, most: 32},
		{name: "a file of 6 GiB with nothing in it but its first seconds", seconds: 10, picture: 1000, after: grown, row: 10 * time.Second, most: 32},
		{name: "the largest fragments there can be, 3 GiB", seconds: 50, picture: 32_000_000, holes: true, row: 50 * time.Second, most: 100},
	} {
		for _, sealed := range []bool{false, true} {
			if sealed && tc.holes {
				continue // a seal has no holes
			}
			t.Run(fmt.Sprintf("%s, sealed %v", tc.name, sealed), func(t *testing.T) {
				root := t.TempDir()
				path := filepath.Join(root, "cam_1", "main", formatFileTime(t0)+".mp4")
				recordingAt(t, path, tc.seconds, tc.picture, tc.holes)
				key, want := newKey(t), tc.row
				if sealed {
					var err error
					if path, err = SealFile(path, key.Recipient()); err != nil {
						t.Fatal(err)
					}
					want = tc.sealed
				}
				if tc.after != nil {
					tc.after(t, path)
				}
				i := newIndex(t, WithOpener(func(seg Segment) (SegmentFile, error) {
					f, err := OpenPlain(seg)
					if seg.Sealed() {
						f, err = OpenSealed(seg.Path, key)
					}
					return inPieces{f}, err
				}))
				most := peak(func() {
					if _, err := i.Reconcile(context.Background(), root); err != nil {
						t.Error(err)
					}
				})
				t.Logf("%d MiB held at once", most/mebibyte)
				if most > tc.most*mebibyte {
					t.Errorf("%d MiB held at once; want %d at most", most/mebibyte, tc.most)
				}
				if row := rowsOf(t, i)[0]; row.Duration != want || row.Analysis != AnalysisVersion {
					t.Errorf("the row says %v, analysis %d; want %v", row.Duration, row.Analysis, want)
				}
			})
		}
	}
}

// Fragments that grow leave little behind them: the memory of the ones before
// is not all free yet when the next one asks for more.
func TestGrowingFragmentsShareTheirMemory(t *testing.T) {
	parts := make([]fmp4.Part, 40) // 80 MB together, the last of 4
	for k := range parts {
		parts[k] = run(uint64(k+1)*90000, 1, 90000, make([]byte, 100_000*(k+1)))
	}
	data := with(t, buildSegment(t, segmentSpec{seconds: 1, gop: 1}), parts...)
	wantSmall(t, func() {
		if m, err := measure(memFile{bytes.NewReader(data)}); err != nil || m.duration != 41*time.Second {
			t.Errorf("%v, %v", m.duration, err)
		}
	})
}

// The room a buffer grows by ends where fragments end: 60 MiB after 40 take
// the 64 a fragment may have, not 80. The samples are not on the disk, so
// nobody holds them.
func TestABufferGrowsToTheLargestFragmentOnly(t *testing.T) {
	data := with(t, nil, run(0, 1, 90000, []byte{1}))
	_, mdats := layout(t, data)
	put32(data, mdats[0], 60*mebibyte)
	f := claiming{memFile{bytes.NewReader(data)}, int64(mdats[0]) + 60*mebibyte}
	r := fragmentReader{f: f, buf: make([]byte, 40*mebibyte)}
	if _, _, err := r.next(0); err == nil {
		t.Error("samples that are not there were read")
	}
	if len(r.buf) != maxFragmentBytes {
		t.Errorf("a buffer of %d MiB; want %d", len(r.buf)/mebibyte, maxFragmentBytes/mebibyte)
	}
}

// claiming is a segment that says it has size bytes.
type claiming struct {
	SegmentFile
	size int64
}

func (f claiming) Size() int64 { return f.size }
