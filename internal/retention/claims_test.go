package retention_test

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/retention"
)

// run is n pictures of dur ticks each, from decode time base on.
type run struct {
	base uint64
	n    int
	dur  uint32
}

// timed writes a recording of runs, a tick a second.
func (d *disk) timed(t *testing.T, cam string, start time.Time, runs ...run) string {
	t.Helper()
	sps := []byte{0x67, 0x42, 0xc0, 0x28, 0xd9, 0x00, 0x78, 0x02, 0x27, 0xe5, 0x84, 0x00, 0x00, 0x03, 0x00, 0x04, 0x00, 0x00, 0x03, 0x00, 0xf0, 0x3c, 0x60, 0xc9, 0x20}
	var buf seekablebuffer.Buffer
	if err := (&fmp4.Init{Tracks: []*fmp4.InitTrack{{ID: 1, TimeScale: 1, Codec: &codecs.H264{SPS: sps, PPS: []byte{8}}}}}).Marshal(&buf); err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		pt := &fmp4.PartTrack{ID: 1, BaseTime: r.base}
		for range r.n {
			pt.Samples = append(pt.Samples, &fmp4.Sample{Duration: r.dur, Payload: []byte{0, 0, 0, 1, 0x65}})
		}
		if err := (fmp4.Part{Tracks: []*fmp4.PartTrack{pt}}).Marshal(&buf); err != nil {
			t.Fatal(err)
		}
	}
	path := d.write(t, cam, start)
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, d.now, d.now); err != nil {
		t.Fatal(err)
	}
	return path
}

// A recording whose decode times step back plays to its end, so the owner's
// deletion of its last seconds takes it, indexed or not, and its age counts
// from there (#272, #281).
func TestARecordingThatStepsBackGoesWithItsLastSeconds(t *testing.T) {
	// Ten seconds, then ten more from the third on: 19 play, and what is due
	// from 10 to 12 s lies behind the step.
	stepsBack := []run{{0, 5, 1}, {5, 5, 1}, {2, 5, 1}, {7, 5, 1}}
	for _, indexed := range []bool{true, false} {
		for name, tc := range map[string]struct {
			from  time.Duration
			taken bool
		}{"what plays behind the step": {10 * time.Second, true}, "behind its end": {21 * time.Second, false}} {
			d := newDisk(t)
			began := d.now.Add(-time.Minute)
			path := d.timed(t, "cam_a", began, stepsBack...)
			d.write(t, "cam_a", d.now)
			for range 2 { // two looks tell that nothing writes it any more
				if indexed {
					d.reconcile(t)
				} else if _, err := d.idx.Holding(context.Background(), d.root, "cam_a", began, d.now); err != nil {
					t.Fatal(err)
				}
				d.now = d.now.Add(archive.WritingWindow)
			}
			sc := retention.Scope{Cameras: []string{"cam_a"}, From: began.Add(tc.from), To: began.Add(tc.from + 2*time.Second)}
			if _, err := d.sweeper(retention.Policy{}).Delete(context.Background(), sc, false); err != nil {
				t.Fatal(err)
			}
			if there(path) == tc.taken {
				t.Errorf("indexed %v, %s deleted: the file is there: %v", indexed, name, tc.taken)
			}
		}
	}
	d := newDisk(t)
	began := d.now
	path := d.timed(t, "cam_a", began, stepsBack...)
	d.write(t, "cam_a", d.now.Add(time.Hour))
	d.now = d.now.Add(2 * time.Hour)
	d.reconcile(t)
	d.now = d.now.Add(archive.WritingWindow)
	d.reconcile(t)
	s := d.sweeper(retention.Policy{DefaultDays: 7})
	d.now = began.Add(7*24*time.Hour + 18*time.Second)
	if d.sweep(t, s); !there(path) {
		t.Fatal("deleted before its last second was a week old")
	}
	d.now = d.now.Add(2 * time.Second)
	if d.sweep(t, s); there(path) {
		t.Fatal("kept beyond its days")
	}
}

// What a damaged recording claims of its length neither keeps it for ever
// nor deletes it before its time, and an owner's deletion takes it only
// where it has footage (#272).
func TestNoRuleGoesByALengthThatCannotBe(t *testing.T) {
	day := 24 * time.Hour
	for name, n := range map[string]int{"longer than any": 1, "longer than can be counted": 3} {
		t.Run(name, func(t *testing.T) {
			d := newDisk(t)
			path := d.timed(t, "cam_a", d.now.Add(-time.Minute), run{0, 10, 1}, run{10, n, math.MaxUint32}) // 136 years each
			d.write(t, "cam_a", d.now)                                                                      // the camera records on
			d.reconcile(t)
			d.now = d.now.Add(archive.WritingWindow)
			d.reconcile(t)

			s := d.sweeper(retention.Policy{DefaultDays: 7})
			if d.sweep(t, s); !there(path) {
				t.Fatal("deleted on its first day")
			}
			later := retention.Scope{Cameras: []string{"cam_a"}, From: d.now.Add(-time.Minute / 2), To: d.now}
			if _, err := s.Delete(context.Background(), later, false); err != nil {
				t.Fatal(err)
			}
			if !there(path) {
				t.Fatal("deleted with a time after its footage")
			}
			d.now = d.now.Add(8 * day)
			if d.sweep(t, s); there(path) {
				t.Fatal("kept beyond its days")
			}
		})
	}
}

// The engine names a recording by its beginning, and the pictures of the one
// before it end a little later. So an owner's deletion that begins exactly
// where a recording begins takes the one before too, and the preview says so
// before anything is gone.
func TestThePreviewShowsTheRecordingBeforeTheRange(t *testing.T) {
	d := newDisk(t)
	src := filepath.Join("..", "archive", "testdata", "recording", "cam_gold", "main") // MediaMTX's, one after the other
	files, err := os.ReadDir(src)
	if err != nil || len(files) != 3 {
		t.Fatalf("%v, %v", files, err)
	}
	recordings := make([]archive.Segment, 0, len(files))
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(src, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(d.root, "cam_gold", "main", f.Name())
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o750), os.WriteFile(path, data, 0o600)); err != nil {
			t.Fatal(err)
		}
		seg, _ := archive.ParsePath(d.root, path)
		recordings = append(recordings, seg)
	}
	for range 3 {
		d.reconcile(t)
		d.now = d.now.Add(time.Hour)
	}
	for k, seg := range recordings[1:] {
		before := recordings[k]
		sc := retention.Scope{Cameras: []string{"cam_gold"}, From: seg.Start, To: seg.Start.Add(100 * time.Millisecond)}
		plan, err := d.sweeper(retention.Policy{}).Delete(context.Background(), sc, true)
		if err != nil || len(plan.Cameras) != 1 {
			t.Fatalf("%+v, %v", plan, err)
		}
		if c := plan.Cameras[0]; c.Segments != 2 || !c.From.Equal(before.Start) {
			t.Errorf("the preview from %v on: %+v; want the recording from %v on too", seg.Start, c, before.Start)
		}
		if !there(before.Path) {
			t.Error("a preview deleted it")
		}
	}
}
