package archive

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"
)

// Thumbnails beside the footage of their time (ADR-0025 decision 4, #205).

// picture is a JPEG of n bytes as far as the archive looks at one.
func picture(n int) []byte {
	b := bytes.Repeat([]byte{0x5a}, n)
	copy(b, []byte{0xff, 0xd8, 0xff, 0xe0})
	return b
}

// thumbArchive is an archive of one stream: a closed segment of 2 seconds
// in its day directory and the one still written in the stream directory.
type thumbArchive struct {
	idx          *Index
	root, stream string
	day          string
	closed, open time.Time
	closedStem   string
	openStem     string
	keys         *lockable
}

func newThumbArchive(t *testing.T, encrypted bool) *thumbArchive {
	t.Helper()
	a := &thumbArchive{root: t.TempDir(), closed: t0, open: t0.Add(10 * time.Second), keys: &lockable{key: newKey(t)}}
	to := func() (age.Recipient, error) { return nil, nil }
	if encrypted {
		to = func() (age.Recipient, error) { return a.keys.key.Recipient(), nil }
	}
	a.idx = newIndex(t, WithOpener(a.keys.open), WithRecipient(to))
	a.stream = filepath.Join(a.root, "cam_a", "main")
	a.day = filepath.Join(a.stream, "2026-11-09")
	a.closedStem, a.openStem = formatFileTime(a.closed), formatFileTime(a.open)
	writeSegment(t, filepath.Join(a.day, a.closedStem+".mp4"), 2)
	writeSegment(t, filepath.Join(a.stream, a.openStem+".mp4"), 2)
	written := a.open.Add(2 * time.Second)
	if err := os.Chtimes(filepath.Join(a.stream, a.openStem+".mp4"), written, written); err != nil {
		t.Fatal(err)
	}
	watched(t, a.idx, a.root)
	a.reconcile(t)
	return a
}

func (a *thumbArchive) reconcile(t *testing.T) {
	t.Helper()
	if _, err := a.idx.Reconcile(context.Background(), a.root); err != nil {
		t.Fatal(err)
	}
}

func (a *thumbArchive) put(at time.Time, event int64, jpeg []byte) error {
	return a.idx.PutThumbnail(context.Background(), a.root, "cam_a", "main", at, event, jpeg)
}

func (a *thumbArchive) mustPut(t *testing.T, at time.Time, event int64) {
	t.Helper()
	if err := a.put(at, event, picture(2000)); err != nil {
		t.Fatal(err)
	}
}

func (a *thumbArchive) read(at time.Time, event int64) ([]byte, error) {
	return NewReader(a.root, a.keys.open).Thumbnail("cam_a", "main", at, event)
}

// jpgs are the files of the archive with .jpg in their name, by base name.
func (a *thumbArchive) jpgs(t *testing.T) []string {
	t.Helper()
	out := []string{}
	err := filepath.WalkDir(a.root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.Contains(d.Name(), ".jpg") {
			out = append(out, d.Name())
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestThumbnailNamesAndTheirLookAlikes(t *testing.T) {
	root := filepath.Join("/", "archive")
	day := filepath.Join(root, "cam_a", "main", "2026-11-10")
	stem := "2026-11-10_00-30-00-000000_+0100"
	start := time.Date(2026, 11, 9, 23, 30, 0, 0, time.UTC)
	for name, event := range map[string]int64{
		stem + ".7.jpg":                              7,
		stem + ".7.jpg.age":                          7,
		stem + ".9223372036854775807.jpg":            1<<63 - 1,
		"2026-11-10_00-30-00-000000_Z.12.jpg":        12,
		"2026-11-10_00-30-00-000000.12.jpg" + ".age": 12,
	} {
		p := filepath.Join(day, name)
		th, ok := ParseThumbnail(root, p)
		if !ok || th.Camera != "cam_a" || th.Stream != "main" || th.Event != event || th.Path != p {
			t.Errorf("%s: %+v, %v", name, th, ok)
		}
		if strings.HasPrefix(name, stem) && !th.Segment.Equal(start) {
			t.Errorf("%s: segment %v, want %v", name, th.Segment, start)
		}
		if seg, ok := ParsePath(root, p); ok {
			t.Errorf("%s is taken for a segment: %+v", name, seg)
		}
	}
	for _, p := range []string{
		filepath.Join(day, stem+".mp4"),
		filepath.Join(day, stem+".jpg"),
		filepath.Join(day, stem+".0.jpg"),
		filepath.Join(day, stem+".07.jpg"),
		filepath.Join(day, stem+".-7.jpg"),
		filepath.Join(day, stem+".evt_7.jpg"),
		filepath.Join(day, stem+".9223372036854775808.jpg"),
		filepath.Join(day, stem+".7.8.jpg"),
		filepath.Join(day, stem+".7..jpg"),
		filepath.Join(day, stem+".7.jpg.tmp"),
		filepath.Join(day, stem+".7.jpg.age.age"),
		filepath.Join(day, stem+".7.jpeg"),
		filepath.Join(day, stem+".7.mp4"),
		filepath.Join(day, stem+".mp4.7.jpg"),
		filepath.Join(day, "2026-13-10_00-30-00-000000_Z.7.jpg"),
		filepath.Join(day, "2026-11-10_00-30-00-000000_+9900.7.jpg"),
		filepath.Join(root, "cam_a", "main", stem+".7.jpg"),               // not in a day directory
		filepath.Join(root, "cam_a", "main", "2026-11-11", stem+".7.jpg"), // in another day's
		filepath.Join(root, "cam_a", "main", "old", stem+".7.jpg"),
		filepath.Join(day, "x", stem+".7.jpg"),
		filepath.Join("/", "elsewhere", "2026-11-10", stem+".7.jpg"),
	} {
		if th, ok := ParseThumbnail(root, p); ok {
			t.Errorf("%s is taken for a thumbnail: %+v", p, th)
		}
		if _, ok := ParsePath(root, p); ok && !strings.HasSuffix(p, stem+".mp4") {
			t.Errorf("%s is taken for a segment", p)
		}
	}
}

// A thumbnail lies in the day directory of its segment under the
// segment's own timestamp, also while the segment is still written in the
// stream directory, and reads back.
func TestAThumbnailIsStoredBesideItsSegmentAndReadBack(t *testing.T) {
	a := newThumbArchive(t, false)
	for event, at := range map[int64]time.Time{1: a.closed.Add(time.Second), 2: a.open.Add(time.Second)} {
		want := picture(int(1000 * event))
		if err := a.put(at, event, want); err != nil {
			t.Fatal(err)
		}
		if got, err := a.read(at, event); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("event %d: read %d bytes, %v; want the %d stored", event, len(got), err, len(want))
		}
	}
	for _, p := range []string{a.closedStem + ".1.jpg", a.openStem + ".2.jpg"} {
		if !exists(filepath.Join(a.day, p)) {
			t.Errorf("%s is not in the day directory; there: %v", p, a.jpgs(t))
		}
	}
	if _, err := a.read(a.closed, 3); !errors.Is(err, ErrNoThumbnail) {
		t.Fatalf("an event without a thumbnail: %v, want ErrNoThumbnail", err)
	}
	if _, err := NewReader(a.root, a.keys.open).Thumbnail("cam_b", "main", a.closed, 1); !errors.Is(err, ErrNoThumbnail) {
		t.Fatalf("another camera: %v, want ErrNoThumbnail", err)
	}
}

// The segment that began before midnight holds the Event after it: the
// thumbnail lies in the segment's day, and is found by the Event's time.
func TestAThumbnailAfterMidnightLiesInItsSegmentsDay(t *testing.T) {
	idx := newIndex(t)
	root := t.TempDir()
	start := time.Date(2026, 11, 9, 23, 58, 0, 0, berlin)
	name := localName(start, berlin)
	seg := filepath.Join(root, "cam_a", "main", name)
	writeSegment(t, seg, 1)
	at := start.Add(5 * time.Minute)
	if err := os.Chtimes(seg, at, at); err != nil {
		t.Fatal(err)
	}
	if err := idx.PutThumbnail(context.Background(), root, "cam_a", "main", at, 5, picture(100)); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(root, "cam_a", "main", "2026-11-09", strings.TrimSuffix(name, ".mp4")+".5.jpg")) {
		t.Fatal("not in the segment's day directory")
	}
	if _, err := NewReader(root, OpenPlain).Thumbnail("cam_a", "main", at, 5); err != nil {
		t.Fatal(err)
	}
}

// watchful is a recipient that looks at the archive while a file is being
// sealed to it: nothing may lie there in clear then.
type watchful struct {
	age.Recipient
	look func()
}

func (w watchful) Wrap(key []byte) ([]*age.Stanza, error) {
	w.look()
	return w.Recipient.Wrap(key)
}

func TestAThumbnailIsSealedBeforeItReachesTheDisk(t *testing.T) {
	a := newThumbArchive(t, true)
	want := picture(3000)
	inClear := func(when string) {
		_ = filepath.WalkDir(a.root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if b, _ := os.ReadFile(p); bytes.Contains(b, want[:64]) {
					t.Errorf("%s: %s holds the picture in clear", when, p)
				}
			}
			return err
		})
	}
	looked := 0
	a.idx.recipient = func() (age.Recipient, error) {
		return watchful{a.keys.key.Recipient(), func() { looked++; inClear("while sealing") }}, nil
	}
	at := a.open.Add(time.Second)
	if err := a.put(at, 4, want); err != nil {
		t.Fatal(err)
	}
	inClear("afterwards")
	if looked == 0 {
		t.Fatal("nothing was sealed")
	}
	if got := a.jpgs(t); !slices.Equal(got, []string{a.openStem + ".4.jpg.age"}) {
		t.Fatalf("on disk: %v", got)
	}
	raw, err := os.ReadFile(filepath.Join(a.day, a.openStem+".4.jpg.age"))
	if err != nil || !bytes.HasPrefix(raw, []byte("age-encryption.org/v1\n")) {
		t.Fatalf("not an age stream: %.30q, %v", raw, err)
	}

	a.keys.locked = true
	if _, err := a.read(at, 4); !errors.Is(err, ErrLocked) {
		t.Fatalf("while locked: %v, want ErrLocked", err)
	}
	if _, err := a.read(at, 5); !errors.Is(err, ErrNoThumbnail) {
		t.Fatalf("no such thumbnail while locked: %v, want ErrNoThumbnail", err)
	}
	a.keys.locked = false
	if got, err := a.read(at, 4); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("while unlocked: %d bytes, %v", len(got), err)
	}
}

func TestAChangedSealedThumbnailIsAnErrorNotAPicture(t *testing.T) {
	a := newThumbArchive(t, true)
	a.mustPut(t, a.closed, 4)
	p := filepath.Join(a.day, a.closedStem+".4.jpg.age")
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-20] ^= 1
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := a.read(a.closed, 4); err == nil {
		t.Fatalf("read %d bytes of a changed file", len(got))
	}
}

func TestWhatIsNoThumbnailOfThisArchiveIsRefused(t *testing.T) {
	a := newThumbArchive(t, false)
	ctx, ok := context.Background(), picture(100)
	inside := a.closed.Add(time.Second)
	for name, c := range map[string]struct {
		camera string
		at     time.Time
		event  int64
		jpeg   []byte
		want   error
	}{
		"no event id":            {"cam_a", inside, 0, ok, ErrInvalidThumbnail},
		"a negative event id":    {"cam_a", inside, -1, ok, ErrInvalidThumbnail},
		"no picture":             {"cam_a", inside, 1, nil, ErrInvalidThumbnail},
		"not a JPEG":             {"cam_a", inside, 1, []byte("<html></html>"), ErrInvalidThumbnail},
		"over the cap":           {"cam_a", inside, 1, picture(MaxThumbnail + 1), ErrInvalidThumbnail},
		"a camera out of root":   {"../cam_a", inside, 1, ok, ErrNoFootage},
		"an unknown camera":      {"cam_b", inside, 1, ok, ErrNoFootage},
		"before all footage":     {"cam_a", a.closed.Add(-time.Second), 1, ok, ErrNoFootage},
		"between two segments":   {"cam_a", a.closed.Add(5 * time.Second), 1, ok, ErrNoFootage},
		"long after the footage": {"cam_a", a.open.Add(time.Minute), 1, ok, ErrNoFootage},
	} {
		if err := a.idx.PutThumbnail(ctx, a.root, c.camera, "main", c.at, c.event, c.jpeg); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	if got := a.jpgs(t); len(got) != 0 {
		t.Fatalf("refused, but on disk: %v", got)
	}
	if err := a.put(inside, 1, picture(MaxThumbnail)); err != nil {
		t.Fatalf("a picture as large as the cap: %v", err)
	}
	if got, err := a.read(inside, 1); err != nil || len(got) != MaxThumbnail {
		t.Fatalf("read back %d bytes, %v", len(got), err)
	}
}

// Encryption on without a usable key stores nothing rather than a
// picture in clear, and a write that fails leaves nothing behind.
func TestAFailedWriteLeavesNothing(t *testing.T) {
	a := newThumbArchive(t, true)
	if err := os.Rename(filepath.Join(a.day, a.closedStem+".mp4"), filepath.Join(a.stream, a.closedStem+".mp4")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(a.day); err != nil {
		t.Fatal(err)
	}
	broken := errors.New("no public key")
	for name, to := range map[string]func() (age.Recipient, error){
		"no key":          func() (age.Recipient, error) { return nil, broken },
		"a key that cant": func() (age.Recipient, error) { return refusing{}, nil },
	} {
		a.idx.recipient = to
		if err := a.put(a.closed, 1, picture(100)); err == nil {
			t.Fatalf("%s: stored", name)
		}
		if exists(a.day) {
			t.Fatalf("%s: a day directory was left behind", name)
		}
	}
}

// Storing an Event's thumbnail again replaces it, over whatever a crash
// left of an earlier try, and in whichever form the archive has now.
func TestStoringAThumbnailAgainReplacesIt(t *testing.T) {
	a := newThumbArchive(t, false)
	a.mustPut(t, a.closed, 6)
	writeFile(t, filepath.Join(a.day, "."+a.closedStem+".6.jpg.tmp"), []byte("cut off"))
	if err := a.put(a.closed, 6, picture(500)); err != nil {
		t.Fatal(err)
	}
	if got, err := a.read(a.closed, 6); err != nil || len(got) != 500 {
		t.Fatalf("read %d bytes, %v; want the second picture", len(got), err)
	}
	a.idx.recipient = func() (age.Recipient, error) { return a.keys.key.Recipient(), nil }
	if err := a.put(a.closed, 6, picture(700)); err != nil {
		t.Fatal(err)
	}
	if got := a.jpgs(t); !slices.Equal(got, []string{a.closedStem + ".6.jpg.age"}) {
		t.Fatalf("on disk: %v; want the sealed one alone", got)
	}
}

// The better picture of an episode may come from a later segment than the
// first one: it takes its place there too, so an Event never has two, and the
// other Events beside either segment keep theirs.
func TestAThumbnailFromALaterSegmentReplacesTheEarlierOne(t *testing.T) {
	a := newThumbArchive(t, false)
	a.mustPut(t, a.closed, 6)
	a.mustPut(t, a.closed, 7)
	if err := a.put(a.open.Add(time.Second), 6, picture(700)); err != nil {
		t.Fatal(err)
	}
	if got, err := a.read(a.closed, 6); err != nil || len(got) != 700 {
		t.Fatalf("read %d bytes, %v; want the later picture", len(got), err)
	}
	got := a.jpgs(t)
	slices.Sort(got)
	if want := []string{a.closedStem + ".7.jpg", a.openStem + ".6.jpg"}; !slices.Equal(got, want) {
		t.Fatalf("on disk: %v; want %v", got, want)
	}
	if err := a.put(a.open.Add(time.Hour), 6, picture(800)); !errors.Is(err, ErrNoFootage) {
		t.Fatalf("without footage: %v", err)
	}
	if got, err := a.read(a.closed, 6); err != nil || len(got) != 700 {
		t.Fatalf("read %d bytes, %v; a picture that found no footage must leave the one there is", len(got), err)
	}
}

// The index, the timeline and the figures are the same with and without
// thumbnails: no segment, no second copy, no size, no newest segment.
func TestTheIndexIsTheSameWithThumbnails(t *testing.T) {
	ctx := context.Background()
	a := newThumbArchive(t, false)
	before := rowsOf(t, a.idx)
	usage, _ := a.idx.Usage(ctx)
	newest, _ := Newest(a.root)
	for k := range 5 {
		a.mustPut(t, a.closed.Add(time.Second), int64(k+1))
		a.mustPut(t, a.open.Add(2*time.Second), int64(k+11))
	}
	for name, pass := range map[string]func(context.Context, string) (Report, error){"Reconcile": a.idx.Reconcile, "Refresh": a.idx.Refresh} {
		if rep, err := pass(ctx, a.root); err != nil || rep.Added+rep.Removed != 0 {
			t.Fatalf("%s = %+v, %v; want no row added or removed", name, rep, err)
		}
	}
	after := rowsOf(t, a.idx)
	if len(after) != len(before) {
		t.Fatalf("%d rows, want %d", len(after), len(before))
	}
	for k := range after {
		if after[k].Path != before[k].Path || after[k].Bytes != before[k].Bytes || after[k].Duration != before[k].Duration || after[k].Complete != before[k].Complete {
			t.Errorf("row %d: %+v, want %+v", k, after[k], before[k])
		}
	}
	if u, _ := a.idx.Usage(ctx); u != usage {
		t.Errorf("usage %+v, want %+v", u, usage)
	}
	if n, b := a.idx.Strays(); n != 0 || b != 0 {
		t.Errorf("%d strays, %d bytes", n, b)
	}
	if n, _ := Newest(a.root); !n.Equal(newest) {
		t.Errorf("newest segment %v, want %v", n, newest)
	}
	if n, err := a.idx.RemoveOrphanThumbnails(os.Remove); n != 0 || err != nil {
		t.Errorf("%d thumbnails of footage that is there were removed, %v", n, err)
	}
	if len(a.jpgs(t)) != 10 {
		t.Errorf("on disk: %v, want ten thumbnails", a.jpgs(t))
	}
}

// A root that holds thumbnails but no segment is still a missing archive.
func TestThumbnailsAloneAreNoArchive(t *testing.T) {
	a := newThumbArchive(t, false)
	a.mustPut(t, a.closed, 1)
	for _, p := range []string{filepath.Join(a.day, a.closedStem+".mp4"), filepath.Join(a.stream, a.openStem+".mp4")} {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.idx.Reconcile(context.Background(), a.root); !errors.Is(err, ErrRootMissing) {
		t.Fatalf("Reconcile = %v, want ErrRootMissing", err)
	}
	if n, err := a.idx.RemoveOrphanThumbnails(os.Remove); n != 0 || err != nil || len(a.jpgs(t)) != 1 {
		t.Fatalf("removed %d, %v on an archive that may be gone", n, err)
	}
}

// RemoveFile takes a segment's thumbnails, sealed or not, and no other's.
func TestDeletingASegmentDeletesItsThumbnails(t *testing.T) {
	a := newThumbArchive(t, false)
	a.mustPut(t, a.closed, 1)
	a.mustPut(t, a.open, 2)
	a.idx.recipient = func() (age.Recipient, error) { return a.keys.key.Recipient(), nil }
	a.mustPut(t, a.closed, 3)
	odd := filepath.Join(a.day, a.closedStem+".7.8.jpg")
	writeFile(t, odd, picture(10)) // not a thumbnail: stays, as a stray does
	seg := rowsOf(t, a.idx)[0]
	removed, err := a.idx.RemoveFile(seg, os.Remove)
	if err != nil || removed != seg.Path {
		t.Fatalf("RemoveFile = %q, %v; want the segment's path", removed, err)
	}
	if got, want := a.jpgs(t), []string{filepath.Base(odd), a.openStem + ".2.jpg"}; !slices.Equal(got, want) {
		t.Fatalf("left: %v, want %v", got, want)
	}
	if _, err := a.read(a.closed, 1); !errors.Is(err, ErrNoThumbnail) {
		t.Fatalf("a deleted thumbnail: %v, want ErrNoThumbnail", err)
	}
	if err := a.put(a.closed, 4, picture(10)); !errors.Is(err, ErrNoFootage) {
		t.Fatalf("a thumbnail of deleted footage: %v, want ErrNoFootage", err)
	}
}

// The footage goes though a thumbnail of it cannot; the thumbnail is the
// error, and goes as an orphan once it can.
func TestAThumbnailThatCannotGoDoesNotKeepItsSegment(t *testing.T) {
	a := newThumbArchive(t, false)
	a.mustPut(t, a.closed, 1)
	seg := rowsOf(t, a.idx)[0]
	stuck := errors.New("permission denied")
	keep := func(p string) error {
		if strings.HasSuffix(p, ".jpg") {
			return stuck
		}
		return os.Remove(p)
	}
	if removed, err := a.idx.RemoveFile(seg, keep); removed != seg.Path || !errors.Is(err, stuck) || !errors.Is(err, ErrThumbnailStays) {
		t.Fatalf("RemoveFile = %q, %v; want the segment gone and the thumbnail reported", removed, err)
	}
	if removed, err := a.idx.RemoveFile(seg, keep); removed != "" || !errors.Is(err, ErrThumbnailStays) {
		t.Fatalf("RemoveFile again = %q, %v; want nothing removed and the thumbnail reported", removed, err)
	}
	none := func(string) error { return stuck }
	if removed, err := a.idx.RemoveFile(rowsOf(t, a.idx)[1], none); removed != "" || !errors.Is(err, stuck) || errors.Is(err, ErrThumbnailStays) {
		t.Fatalf("RemoveFile = %q, %v; want a segment that stays not taken for a thumbnail", removed, err)
	}
	a.reconcile(t)
	if n, err := a.idx.RemoveOrphanThumbnails(keep); n != 0 || !errors.Is(err, stuck) {
		t.Fatalf("RemoveOrphanThumbnails = %d, %v; want the error", n, err)
	}
	if n, err := a.idx.RemoveOrphanThumbnails(os.Remove); n != 1 || err != nil {
		t.Fatalf("RemoveOrphanThumbnails = %d, %v; want one gone", n, err)
	}
}

// What an older hive, a crash or a hand left: thumbnails whose segment is
// gone and temp files of thumbnails go, and with them the day directory;
// files that only look like thumbnails stay.
func TestThumbnailsWithoutTheirSegmentGo(t *testing.T) {
	a := newThumbArchive(t, false)
	a.mustPut(t, a.closed, 1)
	writeFile(t, filepath.Join(a.day, "."+a.closedStem+".2.jpg.tmp"), []byte("cut off"))
	writeFile(t, filepath.Join(a.day, "."+a.closedStem+".3.jpg.age.tmp"), []byte("cut off"))
	if err := os.Remove(filepath.Join(a.day, a.closedStem+".mp4")); err != nil {
		t.Fatal(err)
	}
	a.reconcile(t)
	remove := func(p string) error {
		err := os.Remove(p)
		RemoveEmptyDay(p)
		return err
	}
	if n, err := a.idx.RemoveOrphanThumbnails(remove); n != 3 || err != nil {
		t.Fatalf("RemoveOrphanThumbnails = %d, %v; want 3; left %v", n, err, a.jpgs(t))
	}
	if exists(a.day) {
		t.Fatalf("the day directory is kept alive by %v", a.jpgs(t))
	}

	if err := os.Mkdir(a.day, 0o750); err != nil {
		t.Fatal(err)
	}
	odd := []string{"." + a.closedStem + ".5.jpg", a.closedStem + ".5.jpg.tmp", a.closedStem + ".x.jpg"}
	for _, name := range odd {
		writeFile(t, filepath.Join(a.day, name), picture(10))
	}
	a.reconcile(t)
	if n, err := a.idx.RemoveOrphanThumbnails(remove); n != 0 || err != nil {
		t.Fatalf("RemoveOrphanThumbnails = %d, %v; want the look-alikes left alone", n, err)
	}
	if got := a.jpgs(t); !slices.Equal(got, odd) {
		t.Fatalf("left: %v, want %v", got, odd)
	}
}

// An orphan noted by one pass is kept in mind while its day directory is
// left unread, and one whose segment turned up meanwhile is no orphan.
func TestOrphansAreRememberedAndCheckedAgain(t *testing.T) {
	ctx := context.Background()
	a := newThumbArchive(t, false)
	a.mustPut(t, a.closed, 1)
	seg := filepath.Join(a.day, a.closedStem+".mp4")
	aside := filepath.Join(t.TempDir(), "aside.mp4")
	if err := os.Rename(seg, aside); err != nil {
		t.Fatal(err)
	}
	long := time.Now().Add(-time.Hour)
	if err := os.Chtimes(a.day, long, long); err != nil {
		t.Fatal(err)
	}
	a.reconcile(t)
	if _, err := a.idx.Refresh(ctx, a.root); err != nil { // the day is unchanged: not read
		t.Fatal(err)
	}
	if err := os.Rename(aside, seg); err != nil {
		t.Fatal(err)
	}
	if n, err := a.idx.RemoveOrphanThumbnails(os.Remove); n != 0 || err != nil {
		t.Fatalf("removed %d, %v though the segment is there", n, err)
	}
	if err := os.Remove(seg); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(a.day, long, long); err != nil {
		t.Fatal(err)
	}
	a.reconcile(t)
	if _, err := a.idx.Refresh(ctx, a.root); err != nil {
		t.Fatal(err)
	}
	if n, err := a.idx.RemoveOrphanThumbnails(os.Remove); n != 1 || err != nil {
		t.Fatalf("removed %d, %v; want the remembered orphan", n, err)
	}
}

// Encryption switched on: the thumbnails already there are sealed like
// the footage, past what a crash left, also in a day directory whose
// segments are all sealed; one that cannot be sealed is tried again.
func TestSealingSealsTheThumbnailsAlreadyThere(t *testing.T) {
	ctx := context.Background()
	a := newThumbArchive(t, false)
	a.mustPut(t, a.closed, 1)
	a.mustPut(t, a.open, 2)
	writeFile(t, filepath.Join(a.day, "."+a.closedStem+".1.jpg.age.tmp"), []byte("half a seal"))
	if _, err := a.idx.Seal(ctx, a.root, refusing{}); err == nil {
		t.Fatal("no error from a key that seals nothing")
	}
	n, err := sealTwice(ctx, a.idx, a.root, a.keys.key.Recipient())
	if err != nil || n != 2 {
		t.Fatalf("Seal = %d, %v; want the two segments counted", n, err)
	}
	if got, want := a.jpgs(t), []string{a.closedStem + ".1.jpg.age", a.openStem + ".2.jpg.age"}; !slices.Equal(got, want) {
		t.Fatalf("on disk: %v, want %v", got, want)
	}
	if got, err := a.read(a.closed, 1); err != nil || !bytes.Equal(got, picture(2000)) {
		t.Fatalf("read %d bytes, %v", len(got), err)
	}
}

// Sealing segments clears the temp files of segments only: a thumbnail's
// may be a write in progress.
func TestSealingLeavesAThumbnailsTempFileAlone(t *testing.T) {
	a := newThumbArchive(t, true)
	tmp := filepath.Join(a.day, "."+a.closedStem+".9.jpg.age.tmp")
	writeFile(t, tmp, []byte("being written"))
	if _, err := a.idx.Seal(context.Background(), a.root, a.keys.key.Recipient()); err != nil {
		t.Fatal(err)
	}
	if !exists(tmp) {
		t.Fatal("the sealer removed a thumbnail's temp file")
	}
}

// One that could not be sealed is an error and is tried again, also where
// its directory's modification time says nothing changed.
func TestAThumbnailThatCannotBeSealedIsTriedAgain(t *testing.T) {
	ctx := context.Background()
	a := newThumbArchive(t, false)
	to := a.keys.key.Recipient()
	if n, err := sealTwice(ctx, a.idx, a.root, to); n != 2 || err != nil { // no plain segment is left
		t.Fatalf("Seal = %d, %v", n, err)
	}
	a.mustPut(t, a.closed, 1)
	long := time.Now().Add(-time.Hour)
	for _, key := range []age.Recipient{refusing{}, to} {
		if err := os.Chtimes(a.day, long, long); err != nil {
			t.Fatal(err)
		}
		if _, err := sealTwice(ctx, a.idx, a.root, key); (err != nil) != (key != to) {
			t.Fatalf("Seal = %v", err)
		}
	}
	if got := a.jpgs(t); !slices.Equal(got, []string{a.closedStem + ".1.jpg.age"}) {
		t.Fatalf("on disk: %v", got)
	}
}

// The index's length of a segment still written, or never read, is not
// where its footage ends: the file's last write is.
func TestTheFootageOfAnUnsettledSegmentEndsWithItsLastWrite(t *testing.T) {
	ctx := context.Background()
	a := newThumbArchive(t, false)
	written := a.open.Add(time.Minute) // the engine wrote on; the row still says 2 seconds
	if err := os.Chtimes(filepath.Join(a.stream, a.openStem+".mp4"), written, written); err != nil {
		t.Fatal(err)
	}
	a.mustPut(t, a.open.Add(50*time.Second), 1)
	seg := rowsOf(t, a.idx)[1]
	seg.Complete, seg.Duration = true, 0 // sealed while the archive was locked
	if err := a.idx.Upsert(ctx, seg); err != nil {
		t.Fatal(err)
	}
	a.mustPut(t, a.open.Add(50*time.Second), 2)
	if err := a.put(a.open.Add(2*time.Minute), 3, picture(10)); !errors.Is(err, ErrNoFootage) {
		t.Fatalf("after the last write: %v, want ErrNoFootage", err)
	}
}

// The footage of a file the engine writes on reaches further than its row
// and, where a file's time stands still until it is closed, than that (#268).
// A file named ahead of the clock (it stepped back) is the newest of the
// stream, so the reconcile takes the one being written for closed. What is
// taken for footage without a word of the file's own time ends a pass and
// writeLag after the last pass that succeeded.
func TestWhereTheFootageOfAFileWrittenOnEnds(t *testing.T) {
	const s = time.Second
	for name, c := range map[string]struct {
		ahead   bool          // a file of a later time lies in the stream directory
		row     int           // seconds in the file when the pass read it, 20 s after its beginning; 0: no file yet
		seconds int           // in the file now
		touched time.Duration // the file's time
		failing bool          // the passes since then failed
		in, out time.Duration // the last time that has footage, the first that has none
	}{
		"written on":                               {row: 20, seconds: 50, touched: 50 * s, in: 60 * s, out: 61 * s},
		"a file named ahead of the clock":          {ahead: true, row: 20, seconds: 50, touched: 50 * s, in: 60 * s, out: 61 * s},
		"not written on":                           {row: 20, seconds: 20, touched: 20 * s, in: 30 * s, out: 31 * s},
		"a time that stands still":                 {row: 20, seconds: 50, touched: 1 * s, in: 90 * s, out: 91 * s},
		"a time that stands still, a file ahead":   {ahead: true, row: 20, seconds: 50, touched: 1 * s, in: 90 * s, out: 91 * s},
		"a time that stands still, shorter":        {row: 20, seconds: 10, touched: 1 * s, in: 90 * s, out: 91 * s},
		"a time that stands still, passes failing": {row: 20, seconds: 50, touched: 1 * s, failing: true, in: 90 * s, out: 3 * time.Hour},
		"begun after the pass":                     {seconds: 50, touched: 50 * s, in: 60 * s, out: 61 * s},
		"begun after the pass, stands still":       {seconds: 50, touched: 21 * s, in: 90 * s, out: 91 * s},
		"a time that moved until the pass":         {row: 20, seconds: 50, touched: 15 * s, in: 90 * s, out: 91 * s},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			a := newThumbArchive(t, false)
			begin := t0.Add(24 * time.Hour)
			if c.row == 0 {
				begin = begin.Add(11 * time.Second) // 9 s before the pass was done, not seen by it
			}
			stem := formatFileTime(begin)
			file := filepath.Join(a.stream, stem+".mp4")
			now := t0.Add(24*time.Hour + 20*s)
			a.idx.now = func() time.Time { return now }
			a.idx.every.Store(int64(time.Minute))
			if c.ahead {
				writeSegment(t, filepath.Join(a.stream, formatFileTime(begin.Add(48*time.Hour))+".mp4"), 2)
			}
			write := func(seconds int, touched time.Duration) {
				writeSegment(t, file, seconds)
				at := t0.Add(24*time.Hour + touched)
				if err := os.Chtimes(file, at, at); err != nil {
					t.Fatal(err)
				}
			}
			if c.row > 0 {
				write(c.row, min(c.touched, 20*s))
			}
			a.reconcile(t)
			write(c.seconds, c.touched)
			if c.failing {
				a.idx.readDir = func(string) ([]os.DirEntry, error) { return nil, errors.New("input/output error") }
				now = now.Add(3 * time.Hour)
				if _, err := a.idx.Refresh(ctx, a.root); err == nil {
					t.Fatal("the pass did not fail")
				}
			}
			if err := a.put(t0.Add(24*time.Hour+c.in), 1, picture(10)); err != nil {
				t.Fatalf("at %v: %v", c.in, err)
			}
			if got := a.jpgs(t); !slices.Equal(got, []string{stem + ".1.jpg"}) {
				t.Fatalf("on disk: %v", got)
			}
			if err := a.put(t0.Add(24*time.Hour+c.out), 2, picture(10)); !errors.Is(err, ErrNoFootage) {
				t.Fatalf("at %v: %v, want ErrNoFootage", c.out, err)
			}
		})
	}
}

// The next pass is due an interval of Run after the last one was done, which
// can take long over a large archive.
func TestTheBoundOfAFileWrittenOnFollowsThePassesOfRun(t *testing.T) {
	a := newThumbArchive(t, false)
	a.idx.passed.Store(nil)
	began := a.open.Add(5 * time.Second)
	var clock atomic.Int64 // seconds the pass has taken
	a.idx.now = func() time.Time { return began.Add(time.Duration(clock.Load()) * time.Second) }
	a.idx.readDir = func(dir string) ([]os.DirEntry, error) {
		clock.Store(30)
		return os.ReadDir(dir)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { a.idx.Run(ctx, a.root, 2*time.Minute); close(stopped) }()
	for deadline := time.Now().Add(10 * time.Second); a.idx.passed.Load() == nil && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-stopped
	if a.idx.passed.Load() == nil {
		t.Fatal("Run noted no pass that succeeded within 10 s")
	}
	open := filepath.Join(a.stream, a.openStem+".mp4")
	writeSegment(t, open, 50)
	if err := os.Chtimes(open, a.open, a.open); err != nil {
		t.Fatal(err)
	}
	due := began.Add(30*time.Second + 2*time.Minute + writeLag)
	a.mustPut(t, due, 1)
	if err := a.put(due.Add(time.Second), 2, picture(10)); !errors.Is(err, ErrNoFootage) {
		t.Fatalf("%v, want ErrNoFootage", err)
	}
}

// A recording that stopped while the pass still read other files was written
// since the pass began: its time moves, and its footage ends with it.
func TestARecordingThatStoppedDuringThePassEndsWithItsLastWrite(t *testing.T) {
	a := newThumbArchive(t, false)
	a.idx.every.Store(int64(time.Minute))
	file := filepath.Join(a.stream, a.openStem+".mp4")
	touch := func(after time.Duration) {
		t.Helper()
		if err := os.Chtimes(file, a.open.Add(after), a.open.Add(after)); err != nil {
			t.Fatal(err)
		}
	}
	writeSegment(t, file, 20)
	touch(20 * time.Second)
	now := a.open.Add(20 * time.Second)
	a.idx.now = func() time.Time { return now }
	a.idx.readDir = func(dir string) ([]os.DirEntry, error) {
		now = a.open.Add(50 * time.Second) // the pass takes 30 s
		return os.ReadDir(dir)
	}
	a.reconcile(t)
	if p := a.idx.passed.Load(); p == nil || p.done.Sub(p.began) != 30*time.Second {
		t.Fatalf("the pass noted %+v, want one of 30 s", p)
	}
	writeSegment(t, file, 30)
	touch(30 * time.Second)
	a.mustPut(t, a.open.Add(30*time.Second+writeLag), 1)
	if err := a.put(a.open.Add(31*time.Second+writeLag), 2, picture(10)); !errors.Is(err, ErrNoFootage) {
		t.Fatalf("after the recording stopped: %v, want ErrNoFootage", err)
	}
}

// The first pass of a new hive finds no archive yet: that is a good pass over
// an empty one, and the first recording holds its Events before the second.
func TestTheFirstRecordingOfANewHiveHoldsTheEvent(t *testing.T) {
	root := filepath.Join(t.TempDir(), "archive")
	idx := newIndex(t)
	idx.every.Store(int64(time.Minute))
	idx.now = func() time.Time { return t0 }
	if _, err := idx.Refresh(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	begin := t0.Add(5 * time.Second)
	file := filepath.Join(root, "cam_a", "main", formatFileTime(begin)+".mp4")
	writeSegment(t, file, 30)
	if err := os.Chtimes(file, begin, begin); err != nil { // it stands still
		t.Fatal(err)
	}
	if err := idx.PutThumbnail(context.Background(), root, "cam_a", "main", begin.Add(30*time.Second), 1, picture(10)); err != nil {
		t.Fatal(err)
	}
}

// While the passes fail, the bound of the last good one is long over; a
// segment begun since still holds what its own time says.
func TestASegmentBegunWhileThePassesFail(t *testing.T) {
	a := newThumbArchive(t, false)
	a.idx.every.Store(int64(time.Minute))
	a.idx.now = func() time.Time { return a.open }
	a.reconcile(t)
	begin := a.open.Add(3 * time.Hour)
	file := filepath.Join(a.stream, formatFileTime(begin)+".mp4")
	writeSegment(t, file, 5)
	if err := os.Chtimes(file, begin, begin); err != nil {
		t.Fatal(err)
	}
	a.mustPut(t, begin.Add(10*time.Second), 1)
	if err := a.put(begin.Add(11*time.Second), 2, picture(10)); !errors.Is(err, ErrNoFootage) {
		t.Fatalf("%v, want ErrNoFootage", err)
	}
}

// A file without a row that the last pass should have seen is not one the
// engine has begun since: an old one, put there by hand or not readable, does
// not take the picture, where the endpoint would not find it.
func TestAnOldFileWithoutARowIsNotBeingWritten(t *testing.T) {
	a := newThumbArchive(t, false)
	a.idx.every.Store(int64(time.Minute))
	now := a.closed.Add(4 * 24 * time.Hour)
	a.idx.now = func() time.Time { return now }
	old := filepath.Join(a.root, "cam_b", "main", a.closedStem+".mp4")
	put := func(t *testing.T) {
		t.Helper()
		writeSegment(t, old, 2)
		if err := os.Chtimes(old, a.open, a.open); err != nil {
			t.Fatal(err)
		}
		if err := a.idx.PutThumbnail(context.Background(), a.root, "cam_b", "main", now, 1, picture(10)); !errors.Is(err, ErrNoFootage) {
			t.Fatalf("%v, want ErrNoFootage", err)
		}
	}
	a.reconcile(t)
	t.Run("after a pass", put)
	a.idx = newIndex(t)
	a.idx.now = func() time.Time { return now }
	t.Run("before the first", put)
}

// After a small step back of the clock two segments overlap; the row that
// counts is the one of the segment itself.
func TestOverlappingSegmentsEndByTheirOwnRows(t *testing.T) {
	a := newThumbArchive(t, false)
	first, second := t0.Add(24*time.Hour), t0.Add(24*time.Hour+5*time.Second)
	writeSegment(t, filepath.Join(a.stream, formatFileTime(first)+".mp4"), 30)
	writeSegment(t, filepath.Join(a.stream, formatFileTime(second)+".mp4"), 2)
	writeSegment(t, filepath.Join(a.stream, formatFileTime(first.Add(time.Hour))+".mp4"), 2)
	a.idx.every.Store(int64(time.Minute))
	watched(t, a.idx, a.root)
	a.reconcile(t)
	a.mustPut(t, second.Add(time.Second), 1)
	if err := a.put(second.Add(10*time.Second), 2, picture(10)); !errors.Is(err, ErrNoFootage) {
		t.Fatalf("after the second one's end: %v, want ErrNoFootage", err)
	}
}

// ErrNoFootage says what was looked at: a picture is lost by it, and the
// log is where the owner reads why (#268).
func TestNoFootageSaysWhatWasLookedAt(t *testing.T) {
	a := newThumbArchive(t, false)
	for _, c := range []struct {
		stream string
		at     time.Time
		want   []string
	}{
		{"main", a.closed.Add(5 * time.Second), []string{"stream main", a.closedStem + ".mp4, ends at " + instant(a.closed.Add(2*time.Second)), "the next, " + a.openStem + ".mp4, begins after it"}},
		{"main", a.open.Add(time.Hour), []string{a.openStem + ".mp4, ends at "}},
		// The clock stepped back beyond the beginning of the open segment.
		{"main", a.closed.Add(-time.Hour), []string{"the first recording", "stream main", a.closedStem + ".mp4, begins after it"}},
		{"sub", a.open, []string{"no recording", "stream sub"}},
	} {
		err := a.idx.PutThumbnail(context.Background(), a.root, "cam_a", c.stream, c.at, 1, picture(10))
		if !errors.Is(err, ErrNoFootage) {
			t.Fatalf("%s at %v: %v, want ErrNoFootage", c.stream, c.at, err)
		}
		for _, want := range c.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s at %v: no %q in %q", c.stream, c.at, want, err)
			}
		}
	}
	if err := a.put(a.open.Add(time.Hour), 1, picture(10)); strings.Contains(err.Error(), "the next") {
		t.Errorf("there is no later one: %v", err)
	}
}

// A day directory that cannot be read is an error, not "no thumbnail",
// and a deletion says it may have left some.
func TestAnUnreadableDayIsNotADayWithoutThumbnails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	a := newThumbArchive(t, false)
	a.mustPut(t, a.closed, 1)
	seg := rowsOf(t, a.idx)[0]
	for _, dir := range []string{a.day, a.stream} {
		if err := os.Chmod(dir, 0o300); err != nil { // files open, but it does not list
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // a test directory
		if _, err := a.read(a.closed, 1); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("reading with %s unreadable: %v", dir, err)
		}
		if dir == a.day {
			if removed, err := a.idx.RemoveFile(seg, os.Remove); removed != seg.Path || !errors.Is(err, fs.ErrPermission) {
				t.Errorf("RemoveFile = %q, %v; want the segment gone and the error", removed, err)
			}
			_ = os.Chmod(dir, 0o700) //nolint:gosec // a test directory
		}
	}
}

func TestAThumbnailIsNeverReadOutsideTheArchive(t *testing.T) {
	a := newThumbArchive(t, false)
	a.mustPut(t, a.closed, 1)
	r := NewReader(filepath.Join(a.root, "cam_a"), OpenPlain)
	for _, c := range [][2]string{{"../cam_a", "main"}, {"main", "../main"}, {"..", "main"}, {"", "main"}} {
		if _, err := r.Thumbnail(c[0], c[1], a.closed, 1); !errors.Is(err, ErrNoThumbnail) {
			t.Errorf("%q: %v, want ErrNoThumbnail", c, err)
		}
	}
}

// sparse makes path a file of n bytes that takes no room.
func sparse(t *testing.T, path string, n int64) {
	t.Helper()
	writeFile(t, path, picture(100))
	if err := os.Truncate(path, n); err != nil {
		t.Fatal(err)
	}
}

// A file under a thumbnail's name that no hive wrote (planted, damaged)
// is not read into memory, whatever its size.
func TestAFileOverTheCapIsNotReadAsAThumbnail(t *testing.T) {
	a := newThumbArchive(t, false)
	sparse(t, filepath.Join(a.day, a.closedStem+".1.jpg"), MaxThumbnail+1)
	sealed := filepath.Join(a.day, a.closedStem+".2.jpg")
	writeFile(t, sealed, picture(MaxThumbnail+1))
	if _, err := SealFile(sealed, a.keys.key.Recipient()); err != nil {
		t.Fatal(err)
	}
	for _, event := range []int64{1, 2} {
		if got, err := a.read(a.closed, event); !errors.Is(err, ErrInvalidThumbnail) {
			t.Errorf("event %d: read %d bytes, %v; want ErrInvalidThumbnail", event, len(got), err)
		}
	}
}

// Nor is a link under such a name, plain or sealed: it leads out of the
// archive.
func TestALinkIsNotReadAsAThumbnail(t *testing.T) {
	a := newThumbArchive(t, false)
	outside := filepath.Join(t.TempDir(), "outside.jpg")
	writeFile(t, outside, picture(100))
	if err := os.Symlink(outside, filepath.Join(a.day, a.closedStem+".1.jpg")); err != nil {
		t.Skip("no links here")
	}
	sealed, err := SealFile(outside, a.keys.key.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, outside, picture(100)) // sealing took it
	if err := os.Symlink(sealed, filepath.Join(a.day, a.closedStem+".2.jpg.age")); err != nil {
		t.Fatal(err)
	}
	for _, event := range []int64{1, 2} {
		if got, err := a.read(a.closed, event); !errors.Is(err, ErrInvalidThumbnail) {
			t.Errorf("event %d: read %d bytes, %v; want ErrInvalidThumbnail", event, len(got), err)
		}
	}
}

// Such a file is not sealed either: that would read it whole while
// deletions wait. It is reported once, not on every pass, and goes with
// its footage; so does a link, which leads out of the archive.
func TestAFileOverTheCapIsNotSealedAndGoesWithItsFootage(t *testing.T) {
	ctx := context.Background()
	a := newThumbArchive(t, false)
	var out bytes.Buffer
	a.idx.log = slog.New(slog.NewTextHandler(&out, nil))
	if err := a.put(a.closed, 1, picture(MaxThumbnail)); err != nil { // the largest there is, is one
		t.Fatal(err)
	}
	big, link := a.closedStem+".2.jpg", a.closedStem+".3.jpg"
	sparse(t, filepath.Join(a.day, big), MaxThumbnail+1)
	outside := filepath.Join(t.TempDir(), "outside.jpg")
	writeFile(t, outside, picture(100))
	if err := os.Symlink(outside, filepath.Join(a.day, link)); err != nil {
		t.Skip("no links here")
	}
	long := time.Now().Add(-time.Hour)
	for pass := range 3 {
		if err := os.Chtimes(a.day, long, long); err != nil { // so the second pass leaves the day unread
			t.Fatal(err)
		}
		if pass == 2 {
			a.idx.sealFull = time.Now().Add(-2 * FullEvery) // the hourly pass reads every directory
		}
		if _, err := a.idx.Seal(ctx, a.root, a.keys.key.Recipient()); err != nil {
			t.Fatalf("pass %d: %v; want the file left alone, not a failure", pass, err)
		}
	}
	if got, want := a.jpgs(t), []string{a.closedStem + ".1.jpg.age", big, link}; !slices.Equal(got, want) {
		t.Fatalf("on disk: %v, want %v", got, want)
	}
	for _, name := range []string{big, link} {
		if n := strings.Count(out.String(), name); n != 1 {
			t.Errorf("%s is logged %d times, want once:\n%s", name, n, out.String())
		}
	}
	a.reconcile(t)
	if _, err := a.idx.RemoveFile(rowsOf(t, a.idx)[0], os.Remove); err != nil {
		t.Fatal(err)
	}
	if got := a.jpgs(t); len(got) != 0 {
		t.Fatalf("left after the deletion: %v", got)
	}
	if !exists(outside) {
		t.Fatal("the deletion followed the link")
	}
}

// A sealed thumbnail wins over a plain one of the same Event, whichever
// is found first: the plain one is a leftover.
func TestTheSealedThumbnailWinsOverAPlainLeftover(t *testing.T) {
	for name, days := range map[string][2]string{"beside it": {"2026-11-09", "2026-11-09"}, "in the next day": {"2026-11-09", "2026-11-10"}, "in the day before": {"2026-11-10", "2026-11-09"}} {
		a := newThumbArchive(t, false)
		path := func(day string) string {
			return filepath.Join(a.stream, day, day+"_10-00-00-000000.1.jpg")
		}
		for _, d := range days {
			if err := os.MkdirAll(filepath.Join(a.stream, d), 0o750); err != nil {
				t.Fatal(err)
			}
		}
		writeFile(t, path(days[0]), picture(700))
		if _, err := SealFile(path(days[0]), a.keys.key.Recipient()); err != nil {
			t.Fatal(err)
		}
		writeFile(t, path(days[1]), picture(500))
		if got, err := a.read(a.closed, 1); err != nil || len(got) != 700 {
			t.Errorf("plain %s: read %d bytes, %v; want the sealed 700", name, len(got), err)
		}
		a.keys.locked = true
		if _, err := a.read(a.closed, 1); !errors.Is(err, ErrLocked) {
			t.Errorf("plain %s, locked: %v, want ErrLocked", name, err)
		}
	}
}

// Finding the segment holds nothing up; what became of it meanwhile
// counts: deleted, there is no thumbnail; filed or sealed, it lies beside.
func TestTheSegmentIsLookedAtAgainBeforeTheThumbnailIsWritten(t *testing.T) {
	ctx := context.Background()
	at := t0.Add(time.Second)
	flat := func(a *thumbArchive) Segment { // the closed segment, not filed yet
		p := filepath.Join(a.stream, a.closedStem+".mp4")
		if err := os.Rename(filepath.Join(a.day, a.closedStem+".mp4"), p); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(a.day); err != nil {
			t.Fatal(err)
		}
		a.reconcile(t)
		return rowsOf(t, a.idx)[0]
	}
	for name, c := range map[string]struct {
		meanwhile func(a *thumbArchive, seg Segment) error
		want      error
	}{
		"deleted": {func(a *thumbArchive, seg Segment) error {
			_, err := a.idx.RemoveFile(seg, os.Remove)
			return err
		}, ErrNoFootage},
		"filed": {func(a *thumbArchive, _ Segment) error {
			_, err := a.idx.File(ctx)
			return err
		}, nil},
		"sealed": {func(a *thumbArchive, _ Segment) error {
			_, err := a.idx.Seal(ctx, a.root, a.keys.key.Recipient())
			return err
		}, nil},
	} {
		a := newThumbArchive(t, false)
		seg := flat(a)
		a.idx.foundDuring = func() {
			within(t, name+" while the segment was looked for", func() {
				if err := c.meanwhile(a, seg); err != nil {
					t.Errorf("%s: %v", name, err)
				}
			})
		}
		if err := a.put(at, 1, picture(100)); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
		if _, err := a.read(at, 1); (err == nil) != (c.want == nil) {
			t.Errorf("%s: reading it back: %v", name, err)
		}
		if c.want != nil && exists(a.day) {
			t.Errorf("%s: a day directory was made for footage that is gone", name)
		}
	}
}

// The end of a segment that moved since it was listed is read where it
// lies now; of one that is gone there is none.
func TestTheEndOfASegmentFiledMeanwhile(t *testing.T) {
	ctx := context.Background()
	a := newThumbArchive(t, false)
	listed := Segment{Camera: "cam_b", Stream: "main", Start: a.closed, Path: filepath.Join(a.root, "cam_b", "main", a.closedStem+".mp4")}
	if _, err := a.idx.endOf(ctx, listed); !errors.Is(err, ErrNoFootage) {
		t.Fatalf("gone: %v, want ErrNoFootage", err)
	}
	filed := filepath.Join(a.root, "cam_b", "main", "2026-11-09", a.closedStem+".mp4.age")
	writeSegment(t, filed, 1)
	written := a.closed.Add(time.Minute)
	if err := os.Chtimes(filed, written, written); err != nil {
		t.Fatal(err)
	}
	if end, err := a.idx.endOf(ctx, listed); err != nil || !end.Equal(written.Add(writeLag)) {
		t.Fatalf("filed and sealed: %v, %v", end, err)
	}
}
