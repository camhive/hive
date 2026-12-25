//go:build linux

package detect

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/camhive/hive/internal/events"
	"github.com/camhive/hive/internal/pull"
)

// left lists what this package or its sidecars still have running: the
// process's children, and goroutines of the package's own code (its tests'
// aside).
func left() (out []string) {
	stats, _ := filepath.Glob("/proc/[0-9]*/stat")
	for _, f := range stats {
		b, _ := os.ReadFile(f)
		_, after, _ := bytes.Cut(b, []byte(") "))
		if f := strings.Fields(string(after)); len(f) > 1 && f[1] == fmt.Sprint(os.Getpid()) {
			out = append(out, string(b))
		}
	}
	var stacks bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&stacks, 2)
	for g := range strings.SplitSeq(stacks.String(), "\n\n") {
		for _, own := range []string{"detect.(*Detector)", "detect.(*process)", "os/exec."} {
			if strings.Contains(g, own) {
				out = append(out, g)
				break
			}
		}
	}
	return out
}

func wantNothingLeft(t *testing.T) {
	t.Helper()
	var l []string
	for range 200 { // a process's end takes a moment to show in /proc
		if l = left(); len(l) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("left running:\n%s", strings.Join(l, "\n"))
}

func realDetector(t *testing.T, change func(*Config)) (*Detector, *sinkOf, *logged) {
	t.Helper()
	log, sink := &logged{}, &sinkOf{}
	cfg := Config{euid: func() int { return 1000 }, addressSpace: math.MaxUint64, Binary: self(t), Model: "/fake-ok", Sink: sink, Deadline: 5 * time.Second, Logger: slog.New(slog.NewTextHandler(log, nil))}
	if change != nil {
		change(&cfg)
	}
	d, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	return d, sink, log
}

func TestDetectorWithARealProcess(t *testing.T) {
	wantNothingLeft(t)
	d, sink, _ := realDetector(t, nil)
	d.Begin(Episode{Camera: "gate", Start: time.Now(), Keyframes: always("person 0.9")})
	until(t, 20*time.Second, func() bool { return len(sink.decisions()) > 0 }, "a decision")
	if got := left(); len(got) < 2 {
		t.Fatalf("the check for leaks sees nothing of a running detector: %q", got)
	}
	d.Close()
	wantNothingLeft(t)
}

func TestCloseWhileTheSidecarHangsOrStarts(t *testing.T) {
	for _, model := range []string{"/fake-ok", "/fake-silent"} {
		d, _, _ := realDetector(t, func(c *Config) { c.Model, c.Deadline = model, time.Hour })
		d.Begin(Episode{Camera: "gate", Start: time.Now(), Keyframes: always("hang")})
		time.Sleep(500 * time.Millisecond)
		began := time.Now()
		d.Close()
		if took := time.Since(began); took > 3*time.Second {
			t.Errorf("%s: Close took %v", model, took)
		}
		wantNothingLeft(t)
	}
}

// Three crashes with a real process and a real Hive event; the rests are 1
// and 2 s.
func TestThreeCrashesDegradeDetection(t *testing.T) {
	line := &timeline{}
	d, _, log := realDetector(t, func(c *Config) { c.Degraded = events.NewCondition(line, "", KindDegraded) })
	for i := range 3 {
		d.Begin(Episode{Camera: "gate", Start: time.Now(), Keyframes: always("signal SEGV")})
		until(t, 20*time.Second, func() bool { return strings.Count(log.String(), "segmentation fault") == i+1 }, "the crash is noticed")
	}
	until(t, 5*time.Second, func() bool { return strings.Contains(log.String(), "object detection pauses") }, "the pause")
	d.Close()
	if len(line.began) != 1 || line.data[0] != `{"reason":"crash"}` {
		t.Fatalf("%d Hive events, %s\n%s", len(line.began), line.data, log)
	}
	wantNothingLeft(t)
}

// Nothing the Hive calls waits for the sidecar: while one hangs for its whole
// deadline, Begin, End and the Take of a new keyframe return at once.
func TestTheCallsNeverWaitForAHungSidecar(t *testing.T) {
	d, _, log := realDetector(t, func(c *Config) { c.Deadline = 3 * time.Second })
	until(t, 20*time.Second, func() bool { return strings.Contains(log.String(), "ready") }, "the sidecar is up")
	d.Begin(Episode{Camera: "hangs", Start: time.Now(), Keyframes: always("hang")})
	time.Sleep(300 * time.Millisecond) // it has the picture now

	slowest := time.Duration(0)
	measure := func(call func()) {
		began := time.Now()
		call()
		slowest = max(slowest, time.Since(began))
	}
	takes := make(chan pull.Consumer)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for range 20 {
		measure(func() {
			d.Begin(Episode{Camera: "gate", Start: time.Now(), Keyframes: consumer(func(_ context.Context, c pull.Consumer) { takes <- c })})
		})
		c := <-takes
		measure(func() {
			c.Take(ctx, pull.Keyframe{At: time.Now(), Codec: pull.H264, Data: []byte("nobody")})
		})
		measure(func() { d.End("gate") })
	}
	t.Logf("the slowest of 60 calls took %v", slowest)
	if slowest > 100*time.Millisecond { // a few µs; the rest is for a loaded machine
		t.Fatalf("a call took %v: it waited for the sidecar", slowest)
	}
	if strings.Contains(log.String(), "object detector failed") {
		t.Fatalf("the sidecar did not hang all the while:\n%s", log)
	}
	until(t, 10*time.Second, func() bool { return strings.Contains(log.String(), "did not answer in time") }, "the deadline")
}

// The packet path never waits for the sidecar: with a sidecar that hangs,
// crashes, answers garbage or is stopped by the kernel, every packet of the
// camera reaches the engine as fast as with none. What the sidecar holds up
// it holds up for the deadline of 1 s and more; no packet may take half of
// that. This guards internal/pull: the ring keeps this package off the packet
// path, so a call that waits in here is only seen by the test above.
func TestThePacketPathNeverWaitsForTheSidecar(t *testing.T) {
	if testing.Short() {
		t.Skip("measures for 15 s")
	}
	const packets, every = 250, 10 * time.Millisecond
	for _, c := range []struct{ name, picture, logs string }{
		{"no detector", "", ""},
		{"healthy", "person 0.9", "object detector is ready"},
		{"hung", "hang", "did not answer in time"},
		{"crashing", "signal SEGV", "segmentation fault"},
		{"garbage", "garbage", "broke the protocol"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStream(t)
			log := &logged{}
			if c.picture != "" {
				var d *Detector
				d, _, log = realDetector(t, func(c *Config) { c.Deadline = time.Second })
				until(t, 20*time.Second, func() bool { return strings.Contains(log.String(), "ready") }, "the sidecar is up")
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go func() { // episodes begin all the time, on eight Cameras that share the Stream
					for i := 0; ctx.Err() == nil; i++ {
						d.Begin(Episode{Camera: fmt.Sprint(i % 8), Start: time.Now().Add(-3 * time.Second), Keyframes: s.ring})
						time.Sleep(20 * time.Millisecond)
					}
				}()
			}
			sent := map[uint16]time.Time{}
			picture := "\x65" + c.picture + "\n" + strings.Repeat("x", 1200)
			for range packets {
				now := time.Now()
				sent[s.send(t, picture)] = now
				time.Sleep(every)
			}
			delays := make([]time.Duration, 0, packets)
			for seq, at := range sent {
				until(t, 5*time.Second, func() bool { return !s.at(seq).IsZero() }, "every packet arrives")
				delays = append(delays, s.at(seq).Sub(at))
			}
			slices.Sort(delays)
			t.Logf("%s: median %v, 99 %% %v, max %v", c.name, delays[len(delays)/2], delays[len(delays)*99/100], delays[len(delays)-1])
			if m := delays[len(delays)-1]; m > 500*time.Millisecond {
				t.Errorf("a packet took %v", m)
			}
			if !strings.Contains(log.String(), c.logs) {
				t.Errorf("the sidecar was not %s:\n%s", c.name, log)
			}
		})
	}
}
