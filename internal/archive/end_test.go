package archive

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
)

// soundFor is sound alone from decode time base on, in packets of half a
// second.
func soundFor(base uint64, length time.Duration) []fmp4.Part {
	var out []fmp4.Part
	for d := time.Duration(0); d < length; d += 500 * time.Millisecond {
		out = append(out, fmp4.Part{Tracks: []*fmp4.PartTrack{{ID: 2, BaseTime: base,
			Samples: []*fmp4.Sample{{Duration: uint32(min(length-d, 500*time.Millisecond) / (125 * time.Microsecond)), Payload: make([]byte, 100)}}}}})
		base += 4000
	}
	return out
}

// oddities are recordings of about ten seconds that end, or go on, in ways a
// row could miss.
func oddities(t *testing.T) map[string][]byte {
	t.Helper()
	pic := []byte{0, 0, 0, 1, 0x65}
	good := moved(t, func(_ int, base uint64, _ bool) uint64 { return base })
	stepped := func(by float64, both bool) []byte {
		return moved(t, func(s int, base uint64, sound bool) uint64 {
			if s < 5 || sound && !both {
				return base
			}
			return uint64(int64(base) + int64(by*map[bool]float64{true: 8000, false: 90000}[sound]))
		})
	}
	out := map[string][]byte{
		"as recorded":                  good,
		"video a tick back":            stepped(-1.0/90000, false),
		"video two seconds back":       stepped(-2, false),
		"video 4.4 seconds back":       stepped(-4.4, false),
		"both two seconds back":        stepped(-2, true),
		"both three seconds ahead":     stepped(3, true),
		"both a day ahead":             stepped(25*3600, true),
		"half a second of sound more":  with(t, good, soundFor(80000, 500*time.Millisecond)...),
		"0.9 seconds of sound more":    with(t, good, soundFor(80000, 900*time.Millisecond)...),
		"three seconds of sound more":  with(t, good, soundFor(80000, 3*time.Second)...),
		"a picture that takes no time": with(t, good, run(10.5*90000, 1, 0, pic)),
		"a last picture of a tick":     with(t, good, run(10.5*90000, 1, 1, pic)),
		"no time, then a step back":    with(t, good, run(10.5*90000, 1, 0, pic), run(0, 1, 0, pic)),
	}
	// A fragment that only a full read refuses, or only the length does, and
	// good ones behind it.
	stranger := run(900000, 1, 90000, pic)
	stranger.Tracks[0].ID = 7
	behind := []fmp4.Part{run(11*90000, 1, 90000, pic), run(12*90000, 1, 90000, pic), run(13*90000, 1, 90000, pic), run(15*3600*90000, 1, 90000, pic)}
	for _, p := range behind {
		p.Tracks[0].Samples[0].IsNonSyncSample = false // a seek resumes at any of them
	}
	for name, bad := range map[string]fmp4.Part{
		"a track without a name":        stranger,
		"pictures of thirteen hours":    run(900000, 2, 1<<32-1, pic),
		"sound that lasts for two days": {Tracks: []*fmp4.PartTrack{run(900000, 1, 90000, pic).Tracks[0], {ID: 2, BaseTime: 80000, Samples: []*fmp4.Sample{{Duration: 1 << 31, Payload: pic}}}}},
	} {
		out[name] = with(t, good, append([]fmp4.Part{bad}, behind...)...)
	}
	// Without sound a seek resumes behind the bad fragment.
	out["pictures alone, of thirteen hours"] = with(t, buildSegment(t, segmentSpec{seconds: 10, gop: 1}), append([]fmp4.Part{run(900000, 2, 1<<32-1, pic)}, behind...)...)
	for name, d := range damages() {
		data := buildSegment(t, segmentSpec{seconds: 10, gop: 1, sound: true, payload: 100})
		moofs, mdats := layout(t, data)
		out[name] = d.do(t, data, moofs[5], mdats[5])
	}
	for name, change := range map[string]func(data []byte, moof, trun int){
		"samples that begin outside":    func(data []byte, _, trun int) { put32(data, trun+16, 1<<30) },
		"samples that begin before it":  func(data []byte, _, trun int) { put32(data, trun+16, 1<<32-8) },
		"samples longer than there are": func(data []byte, _, trun int) { put32(data, trun+24, 1<<20) },
		"samples without a byte":        func(data []byte, _, trun int) { put32(data, trun+24, 0) },
		"samples that do not say where": func(data []byte, _, trun int) { data[trun+11] &^= 1 },
		"a fragment without its number": func(data []byte, moof, _ int) { copy(data[inside(data, moof, "mfhd")+4:], "free") },
		"a track without its number": func(data []byte, moof, _ int) {
			copy(data[inside(data, inside(data, moof, "traf"), "tfhd")+4:], "free")
		},
		"a track that says no time": func(data []byte, moof, _ int) {
			copy(data[inside(data, inside(data, moof, "traf"), "tfdt")+4:], "free")
		},
		"something else for the samples": func(data []byte, moof, _ int) { copy(data[moof+int(be32(data[moof:]))+4:], "free") },
	} {
		data := buildSegment(t, segmentSpec{seconds: 10, gop: 1, sound: true, payload: 100})
		moofs, _ := layout(t, data)
		change(data, moofs[5], inside(data, inside(data, moofs[5], "traf"), "trun"))
		out[name] = data
	}
	return out
}

func be32(b []byte) uint32 {
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

// samplesIn is how many samples of a span's answer there are, with sound, and
// how many bytes of WAV.
func samplesIn(t *testing.T, r *Reader, start time.Time, length time.Duration) (all, pictures, wav int) {
	t.Helper()
	body, err := r.Span(context.Background(), "cam_a", "main", start, length)
	if err != nil {
		if !errors.Is(err, ErrNoFootage) && !errors.Is(err, ErrDamaged) {
			t.Fatal(err)
		}
		return 0, 0, 0
	}
	defer func() { _ = body.Close() }()
	raw, _ := io.ReadAll(body) // what comes before a damage was served
	count := func(data []byte) int { d, _ := FMP4SampleDurations(memFile{bytes.NewReader(data)}); return len(d) }
	for b := range boxes(raw) {
		if b.typ == "moof" {
			all += bytes.Count(b.raw, []byte("trun"))
		}
	}
	var playable seekablebuffer.Buffer
	_ = CopyPlayable(&playable, bytes.NewReader(raw))
	sound, _ := AudioWAV(bytes.NewReader(raw))
	return all, count(playable.Bytes()), max(0, len(sound)-44)
}

// Nothing of a recording is served for a time behind the end that its row,
// the look at its headers and a deletion go by (#281, #272): not a picture,
// not sound, not an export, no person's picture, and no thumbnail is put
// there. So whoever deletes a time deletes all that could be seen or heard
// of it.
func TestNobodyServesWhatADeletionLeaves(t *testing.T) {
	for name, data := range oddities(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			nobodyServesMore(t, data, false)
		})
	}
	// Damage in the pictures of a sealed recording shows only to who decrypts
	// them, and a seek passes over them.
	data := buildSegment(t, segmentSpec{seconds: 10, gop: 1, payload: 200_000})
	t.Run("a sealed recording", func(t *testing.T) { nobodyServesMore(t, data, true) })
}

// nobodyServesMore puts data, sealed and with a bit changed in its sixth second or
// not, into two archives, one of which is indexed, and asks every reader for
// every half second.
func nobodyServesMore(t *testing.T, data []byte, sealed bool) {
	const step = 500 * time.Millisecond
	ctx := context.Background()
	indexed, unknown := newHeld(t), newHeld(t)
	var path string
	for _, h := range []*heldAt{indexed, unknown} {
		path = h.put(t, "", t0, t0.Add(30*time.Minute), data)
		if sealed {
			path = h.seal(t, path, t0.Add(30*time.Minute))
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			raw[len(raw)*11/20] ^= 1
			writeFile(t, path, raw)
		}
		h.put(t, "", t0.Add(47*time.Hour), t0.Add(47*time.Hour), buildSegment(t, segmentSpec{seconds: 1, gop: 1}))
		h.now = t0.Add(48 * time.Hour)
		h.closed(t)
	}
	for range 2 {
		if _, err := indexed.idx.Reconcile(ctx, indexed.root); err != nil {
			t.Fatal(err)
		}
		indexed.now = indexed.now.Add(time.Hour)
	}
	row := rowsOf(t, indexed.idx)[0]
	if d := unknown.idx.lengthOf(quiet, Segment{Path: path}); d.Truncate(time.Millisecond) != row.Duration {
		t.Errorf("the row says %v, the headers %v", row.Duration, d)
	}
	probes := []time.Duration{row.Duration, 15 * time.Hour, 25*time.Hour + 7*time.Second}
	for p := time.Duration(0); p < 16*time.Second; p += step {
		probes = append(probes, p)
	}
	r := NewReader(indexed.root, indexed.keys.open)
	behind := false
	for _, p := range probes {
		from, to := t0.Add(p), t0.Add(p+step)
		served := map[string]int{}
		served["export"], served["play"], served["sound"] = samplesIn(t, r, from, step)
		behind = behind || p > 7*time.Second && served["play"] > 0
		for _, err := range r.SyncSamples(ctx, "cam_a", "main", from, to) {
			if err == nil {
				served["person's picture"]++
			}
		}
		if p >= row.Duration && indexed.idx.PutThumbnail(ctx, indexed.root, "cam_a", "main", from, 1, []byte{0xff, 0xd8, 0xff}) == nil {
			served["thumbnail"] = 1
		}
		for what, n := range served {
			for how, h := range map[string]*heldAt{"with": indexed, "without": unknown} {
				if n > 0 && len(h.in(t, from, to)) == 0 {
					t.Errorf("%s from %v serves %d, and a deletion of that time %s a row leaves the file; the row says %v", what, p, n, how, row.Duration)
				}
			}
		}
	}
	if sealed && !behind {
		t.Error("nothing plays behind the damage: the test shows nothing")
	}
}

// Whoever goes by the headers of a fragment refuses what the full read
// refuses, and reads the same times: of a good fragment with bytes changed at
// random, in every field there is.
func TestTheHeadersAreReadAsTheWhole(t *testing.T) {
	data := buildSegment(t, segmentSpec{seconds: 1, gop: 1, sound: true, payload: 40})
	moofs, mdats := layout(t, data)
	said := data[moofs[0]:]
	header := mdats[0] - moofs[0] + 8
	// The same with the duration, size and flags of its samples said once, in
	// the header of their track.
	once, traf := bytes.Clone(said), 0
	for range 2 {
		traf = inside(once, traf+8, "traf")
		tfhd, trun := inside(once, traf, "tfhd"), inside(once, traf, "trun")
		first := bytes.Clone(once[trun+20 : trun+32])
		put32(once, trun+8, 1<<24|trunDataOffsetPresent)
		put32(once, tfhd+8, 0x20038) // which of them there are
		once = insert(once, tfhd+16, first, 0, traf, tfhd)
	}
	if runs, _, err := nextMoof(memFile{bytes.NewReader(once)}, 0); err != nil || len(runs) != 2 || runs[0].total != 90000 {
		t.Fatalf("%+v, %v", runs, err)
	}
	rnd := rand.New(rand.NewPCG(272, 4))
	values := []byte{0, 1, 2, 4, 8, 0x7f, 0x80, 0xff}
	names := []string{"moof", "mfhd", "traf", "tfhd", "tfdt", "trun", "mdat", "free"}
	refused := 0
	const tries = 15_000
	for range tries {
		frag := bytes.Clone([][]byte{said, once}[rnd.IntN(2)])
		if rnd.IntN(4) == 0 { // an empty box where one can be
			at := []int{8, inside(frag, 0, "traf"), inside(frag, 0, "tfdt"), inside(frag, 0, "trun")}[rnd.IntN(4)]
			parents := []int{0}
			if at > inside(frag, 0, "traf") {
				parents = append(parents, inside(frag, 0, "traf"))
			}
			frag = insert(frag, at, append([]byte{0, 0, 0, 8}, names[rnd.IntN(len(names))]...), parents...)
		}
		for range rnd.IntN(3) {
			at := rnd.IntN(header)
			if rnd.IntN(4) > 0 {
				frag[at] = values[rnd.IntN(len(values))]
				continue
			}
			for at > 0 && !slices.Contains(names, string(frag[at:min(at+4, len(frag))])) {
				at--
			}
			if at > 0 {
				copy(frag[at:], names[rnd.IntN(len(names))])
			}
		}
		parts, _, full := nextFragment(memFile{bytes.NewReader(frag)}, 0)
		runs, _, heads := nextMoof(memFile{bytes.NewReader(frag)}, 0)
		if (full == nil) != (heads == nil) {
			t.Fatalf("the whole: %v; its headers: %v\n%x", full, heads, frag[:header])
		}
		if full != nil {
			refused++
			continue
		}
		for k, want := range runsIn(parts) {
			got := *runs[k]
			got.sync = false
			if len(runs) != len(runsIn(parts)) || got != *want {
				t.Fatalf("run %d: %+v; the whole says %+v\n%x", k, got, *want, frag[:header])
			}
		}
	}
	if refused < tries/10 || refused > tries*9/10 {
		t.Errorf("%d of %d refused", refused, tries)
	}
}
