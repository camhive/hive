package pull

import (
	"bytes"
	"context"
	"fmt"
	"iter"
	"math/rand/v2"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"
)

// recorder is a consumer that finds nobody, as a Replay assumes.
type recorder struct{ got []Keyframe }

func (c *recorder) Take(_ context.Context, k Keyframe) bool {
	c.got = append(c.got, k)
	return false
}

// arrivals are n keyframes of the size, step apart give or take the jitter.
func arrivals(first time.Time, step, jitter time.Duration, n, size int, rnd *rand.Rand) []Keyframe {
	out := make([]Keyframe, n)
	for i := range out {
		at := first.Add(time.Duration(i) * step)
		if jitter > 0 {
			at = at.Add(time.Duration(rnd.Int64N(int64(jitter))))
		}
		out[i] = Keyframe{At: at, Codec: H264, Data: append([]byte{byte(i)}, make([]byte, size-1)...)}
	}
	return out
}

// live is what a real Ring gives an episode for the same keyframes, on the
// bubble's clock.
func live(frames []Keyframe, start, asked, until time.Time) []Keyframe {
	r, c := NewRing(), &recorder{}
	go func() {
		for _, k := range frames {
			time.Sleep(time.Until(k.At))
			r.keep(k)
		}
	}()
	time.Sleep(time.Until(asked))
	synctest.Wait() // a keyframe of this very moment is in
	ctx, cancel := context.WithDeadline(context.Background(), until)
	defer cancel()
	r.Serve(ctx, start, c)
	time.Sleep(time.Hour) // the feeder and the ring's timer end
	return c.got
}

// #231: what a Replay picks out of a recording is what the live detector was
// given, over the keyframe intervals of real cameras.
func TestAReplayGivesWhatTheRingGaveLive(t *testing.T) {
	for _, step := range []time.Duration{500 * time.Millisecond, time.Second, 1500 * time.Millisecond, 2 * time.Second, 2500 * time.Millisecond, 4 * time.Second, 10 * time.Second} {
		for _, confirm := range []time.Duration{0, time.Second, 2 * time.Second, 6 * time.Second} {
			for seed := range uint64(4) {
				t.Run(fmt.Sprintf("%v/%v/%d", step, confirm, seed), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						rnd := rand.New(rand.NewPCG(seed, 1))
						began := time.Now().Add(time.Second)
						size := []int{1 << 10, 300 << 10}[seed%2] // the ring's cap counts too
						frames := arrivals(began, step, time.Duration(seed)*100*time.Millisecond, int(time.Minute/step), size, rnd)
						start := began.Add(15*time.Second + time.Duration(rnd.Int64N(int64(4*time.Second))))
						asked, until := start.Add(confirm), start.Add(confirm+20*time.Second+7*time.Millisecond) // not a moment a keyframe is due: both timers would fire
						want := live(frames, start, asked, until)
						got := slices.Collect(Replay(slices.Values(frames), start, asked, until))
						if fmt.Sprint(times(got, start)) != fmt.Sprint(times(want, start)) || len(want) < 2 {
							t.Fatalf("replayed %v\nlive     %v", times(got, start), times(want, start))
						}
					})
				})
			}
		}
	}
}

func times(ks []Keyframe, start time.Time) []time.Duration {
	out := make([]time.Duration, len(ks))
	for i, k := range ks {
		out[i] = k.At.Sub(start)
	}
	return out
}

func TestAReplayWithoutKeyframesOrStoppedEarlyEnds(t *testing.T) {
	start := time.Now()
	none := func(func(Keyframe) bool) {}
	if got := slices.Collect(Replay(none, start, start, start.Add(time.Minute))); len(got) != 0 {
		t.Fatalf("%d keyframes out of none", len(got))
	}
	stopped := false
	source := iter.Seq[Keyframe](func(yield func(Keyframe) bool) {
		defer func() { stopped = true }()
		for i := 0; yield(Keyframe{At: start.Add(time.Duration(i) * time.Second), Data: []byte{1}}); i++ {
		}
	})
	for range Replay(source, start, start, start.Add(time.Hour)) {
		break
	}
	if !stopped {
		t.Fatal("the recording is still read after the replay was left")
	}
}

// A recorded access unit makes the bytes that the tap made of it live.
func TestARecordedKeyframeIsTheLiveOne(t *testing.T) {
	sps, pps, idr := []byte{0x67, 1, 2, 3}, []byte{0x68, 4, 5}, []byte{0x65, 0x88, 7, 8}
	sei := []byte{0x06, 9, 9}
	ring := NewRing()
	live := newTap(&format.H264{SPS: sps, PPS: pps}, ring)
	at := time.Now()
	live.loss.started, live.loss.next = true, 1
	live.unit(at, &rtp.Packet{Header: rtp.Header{SequenceNumber: 0, Timestamp: 5}}, [][]byte{sps, pps, sei, idr})
	kept := ring.kept(at.Add(-time.Second))
	if len(kept) != 1 {
		t.Fatalf("the tap kept %d", len(kept))
	}
	got, ok := Recorded(at, H264, [][]byte{sps, pps}, [][]byte{sei, idr})
	if !ok || !bytes.Equal(got.Data, kept[0].Data) || got.Codec != H264 || !got.At.Equal(at) {
		t.Fatalf("recorded %v %v\nlive     %v", ok, got.Data, kept[0].Data)
	}
	newer := []byte{0x67, 1, 2, 9}
	if got, _ = Recorded(at, H264, [][]byte{sps, pps}, [][]byte{newer, idr}); !bytes.Contains(got.Data, newer) || bytes.Contains(got.Data, sps) {
		t.Fatalf("the unit's own parameter set is not used: %v", got.Data)
	}
}

func TestWhatTheTapWouldNotKeepIsNoRecordedKeyframe(t *testing.T) {
	h264Sets, h265Sets := [][]byte{{0x67, 1}, {0x68, 1}}, [][]byte{{0x40, 1, 1}, {0x42, 1, 1}, {0x44, 1, 1}}
	idr, cra := []byte{0x65, 0x88}, []byte{0x2A, 1, 0x80}
	for name, c := range map[string]struct {
		codec Codec
		sets  [][]byte
		unit  [][]byte
		want  bool
	}{
		"IDR":                       {H264, h264Sets, [][]byte{idr}, true},
		"CRA":                       {H265, h265Sets, [][]byte{cra}, true},
		"a recovery point":          {H264, h264Sets, [][]byte{{0x06, 6, 1}, {0x41, 0x88}}, false},
		"two pictures in one":       {H264, h264Sets, [][]byte{idr, idr}, false},
		"no parameter sets":         {H264, [][]byte{nil, nil}, [][]byte{idr}, false},
		"larger than the ring":      {H264, h264Sets, [][]byte{append([]byte{0x65, 0x88}, make([]byte, keepBytes)...)}, false},
		"an empty NAL unit is none": {H264, h264Sets, [][]byte{{}, idr}, true},
		"another codec":             {"av1", nil, [][]byte{idr}, false},
	} {
		if _, ok := Recorded(time.Now(), c.codec, c.sets, c.unit); ok != c.want {
			t.Errorf("%s: %v, want %v", name, ok, c.want)
		}
	}
}

// How the keyframes of a recording come is judged as the live Ring judges it.
func TestTheCadenceOfARecording(t *testing.T) {
	first := time.Now()
	for step, want := range map[time.Duration]CadenceState{2 * time.Second: CadenceRegular, 4 * time.Second: CadenceRegular, 5 * time.Second: CadenceSparse, 10 * time.Second: CadenceSparse} {
		frames := arrivals(first, step, 0, 5, 10, nil)
		var got Cadence
		n := 0
		for range Watched(slices.Values(frames), &got) {
			n++
		}
		if n != 5 || got != (Cadence{State: want, Interval: step}) {
			t.Errorf("%v: %d keyframes, %+v, want %s", step, n, got, want)
		}
	}
	var got Cadence
	for range Replay(Watched(slices.Values(arrivals(first, 10*time.Second, 0, 6, 10, nil)), &got), first.Add(25*time.Second), first.Add(27*time.Second), first.Add(45*time.Second)) {
	}
	if got.State != CadenceSparse { // a Replay that has ended has told it too
		t.Errorf("behind a replay: %+v", got)
	}
}
