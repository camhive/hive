package video

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// disk is where the logs go. It answers only while its gate is open, and refuses new files
// and writes while it is full.
type disk struct {
	t     *testing.T
	gate  chan struct{}
	full  bool
	room  int             // bytes that it still takes when it is full
	files []*bytes.Buffer // one for each start whose log was opened
	open  int             // now: more than one is two writers
}

func (d *disk) enter() error {
	<-d.gate
	if d.full {
		return errors.New("no space left on device")
	}
	return nil
}

type diskFile struct {
	buf *bytes.Buffer
	d   *disk
}

func (d *disk) log(fresh bool) (io.WriteCloser, error) {
	if err := d.enter(); err != nil && fresh { // there is no room for a new file
		return nil, err
	}
	if d.open++; d.open > 1 {
		d.t.Error("two files are open")
	}
	if fresh {
		d.files = append(d.files, &bytes.Buffer{})
	}
	return diskFile{d.files[len(d.files)-1], d}, nil
}

func (f diskFile) Write(p []byte) (int, error) {
	if err := f.d.enter(); err != nil {
		n, _ := f.buf.Write(p[:min(len(p), f.d.room)])
		f.d.room -= n
		return n, err
	}
	return f.buf.Write(p)
}
func (f diskFile) Close() error { f.d.open--; return nil }

// logTo is an engine's log on such a disk, and what the hive's own log says of it.
func logTo(t *testing.T) (*engineLog, *disk, *bytes.Buffer) {
	d, own := &disk{t: t, gate: make(chan struct{})}, &bytes.Buffer{}
	return &engineLog{open: d.log, log: slog.New(slog.NewTextHandler(own, nil))}, d, own
}

func (l *engineLog) say(s string) { _, _ = l.Write([]byte(s)) }

func line(n int) string { return fmt.Sprintf("line %06d %s\n", n, strings.Repeat("x", 100)) }

// at is a time as MediaMTX writes it.
func at(t time.Time) string { return t.Format("2006/01/02 15:04:05") }

// #294: MediaMTX writes its log under the lock that its API and its recorders take, so it
// must not wait for the log's disk; what the Hive could not keep is counted.
func TestTheEngineDoesNotWaitForItsLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, d, _ := logTo(t)
		l.begin()
		synctest.Wait() // the writer waits for the file to open
		began := time.Now()
		const lines = 5000 // twice the backlog
		for n := range lines {
			if got, err := l.Write([]byte(line(n))); got != len(line(n)) || err != nil {
				t.Fatalf("line %d: %d, %v", n, got, err)
			}
		}
		if waited := time.Since(began); waited != 0 {
			t.Errorf("it waited %v", waited)
		}
		time.Sleep(3 * time.Second)
		l.say("one\ntwo\nthree\n") // a read of the pipe has many lines; and these would fit, before lines that did not
		close(d.gate)
		synctest.Wait()
		l.say("after\n")
		l.end()
		out := d.files[0].String()
		kept := strings.Count(out, "line ")
		var want strings.Builder
		for n := range kept {
			want.WriteString(line(n))
		}
		fmt.Fprintf(&want, "\n[the hive dropped %d lines here, %s to %s: the disk did not take them]\nafter\n", lines-kept+3, at(began), at(began.Add(3*time.Second)))
		if out != want.String() {
			t.Errorf("the log has %d lines and ends in %q", kept, out[max(0, len(out)-200):])
		}
		if size := kept * len(line(0)); size < logBacklog-1000 || size > logBacklog {
			t.Errorf("%d bytes waited, want about %d", size, logBacklog)
		}
		if d.open != 0 || len(d.files) != 1 {
			t.Errorf("%d of %d files are open", d.open, len(d.files))
		}

		// The end says it too, and from when the oldest of the lost lines is.
		d.gate = make(chan struct{})
		l.begin()
		synctest.Wait()
		l.say("a\n")
		began = time.Now()
		time.Sleep(time.Second)
		l.say("b\n")
		time.Sleep(time.Second)
		l.say(strings.Repeat("c\n", logBacklog/2))
		d.full = true
		close(d.gate)
		synctest.Wait()
		d.full = false
		l.say("d\n")
		l.say(strings.Repeat("e\n", logBacklog))
		l.end()
		want.Reset()
		said := fmt.Sprintf("\n[the hive dropped %d lines here, %s to %s: the disk did not take them]\n", 2+logBacklog/2, at(began), at(began.Add(2*time.Second)))
		later := fmt.Sprintf("\n[the hive dropped %d lines here, %s to %s: the disk did not take them]\n", logBacklog, at(began.Add(2*time.Second)), at(began.Add(2*time.Second)))
		if out := d.files[1].String(); out != said+"d\n"+later {
			t.Errorf("%q, want %q", out, said+"d\n"+later)
		}
	})
}

// The end of an engine waits for the last lines, but not for a disk that stands still:
// that has them later, and no goroutine is left then (synctest would say so).
func TestTheEndOfAnEngineWaitsBrieflyForItsLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, d, _ := logTo(t)
		l.begin()
		l.say("the last words\n")
		began := time.Now()
		l.end()
		if waited := time.Since(began); waited != logLast {
			t.Errorf("it waited %v, want %v", waited, logLast)
		}
		close(d.gate)
		synctest.Wait()
		if out := d.files[0].String(); out != "the last words\n" || d.open != 0 {
			t.Errorf("%q, %d open", out, d.open)
		}
	})
}

// Engines that die one after the other while the disk stands still: none waits, there is
// one writer, and what is kept is what would be on the disk without that, the logs of the
// last two that said something.
func TestEnginesThatStartWhileTheLogStandsStill(t *testing.T) {
	for name, tc := range map[string]struct {
		said []string // by each engine, after the first line of the first
		want []string // the files on the disk
	}{
		"one":                   {[]string{"b\n"}, []string{"first\n-\na\n", "b\n"}},
		"a silent one":          {[]string{""}, []string{"first\n-\na\n", ""}},
		"two":                   {[]string{"b\n", "c\n"}, []string{"first\n-\n", "b\n", "c\n"}},
		"silent ones before it": {[]string{"", "", "b\n"}, []string{"first\n-\na\n", "b\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l, d, _ := logTo(t)
				open := d.gate
				close(open)
				l.begin()
				l.say("first\n")
				synctest.Wait()
				d.gate = make(chan struct{})
				l.say("-\n")
				synctest.Wait() // the writer waits with it
				l.say("a\n")
				l.end()
				for _, s := range tc.said {
					l.begin()
					l.say(s)
					l.end()
				}
				close(d.gate)
				synctest.Wait()
				got := make([]string, 0, len(d.files))
				for _, f := range d.files {
					got = append(got, f.String())
				}
				if strings.Join(got, "|") != strings.Join(tc.want, "|") || len(got) != len(tc.want) || d.open != 0 {
					t.Errorf("%q, want %q; %d open", got, tc.want, d.open)
				}
			})
		})
	}
}

// Nothing grows with the number of engines that start meanwhile.
func TestAThousandStartsWhileTheLogStandsStill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, d, _ := logTo(t)
		for range 1000 {
			l.begin()
			l.say(strings.Repeat(line(0), 4000))
			for n := range 10 {
				l.say(line(n))
			}
			if len(l.runs) > 2 {
				t.Fatalf("%d starts are kept", len(l.runs))
			}
			l.end()
		}
		close(d.gate)
		synctest.Wait()
		if len(d.files) > 3 || d.open != 0 {
			t.Errorf("%d files, %d open", len(d.files), d.open)
		}
	})
}

// A disk that is full: what it does not take is counted like what was dropped, and said
// once, in the engine's log when that can be written again and in the hive's at once.
func TestALogThatCannotBeWritten(t *testing.T) {
	for name, tc := range map[string]struct {
		fullAtStart bool
		room        int
		out         string
	}{
		"from its start": {true, 0, "\n[the hive dropped 10 lines"},
		"later":          {false, len(line(0)) + 4, line(0) + "line\n[the hive dropped 9 lines"}, // of the second it has a part
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l, d, own := logTo(t)
				close(d.gate)
				d.full = tc.fullAtStart
				l.begin()
				synctest.Wait()
				d.full, d.room = true, tc.room
				began := time.Now()
				for n := range 5 {
					time.Sleep(time.Second)
					l.say(line(n) + line(n))
					synctest.Wait()
				}
				if n := strings.Count(own.String(), "\n"); n != 1 || !strings.Contains(own.String(), "no space left on device") {
					t.Errorf("the hive's log says %q", own)
				}
				d.full = false
				l.say("after\n")
				l.say("more\n")
				l.end()
				out := d.files[0].String()
				if want := tc.out + " here, " + at(began.Add(time.Second)) + " to " + at(began.Add(5*time.Second)) + ": the disk did not take them]\nafter\nmore\n"; out != want {
					t.Errorf("%q, want %q", out, want)
				}
				if n := strings.Count(own.String(), "\n"); n != 2 {
					t.Errorf("the hive's log says %q", own)
				}
			})
		})
	}
}
