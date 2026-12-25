//go:build linux

package detect

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain lets the test binary stand in for camhive-detect: it gets no
// environment, so the model's name says what it does.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 {
		if mode, ok := strings.CutPrefix(filepath.Base(os.Args[1]), "fake-"); ok {
			fake(mode)
			os.Exit(0)
		}
		if spec, ok := strings.CutPrefix(os.Args[1], "hive:"); ok {
			hive(spec)
		}
	}
	os.Exit(m.Run())
}

// fake speaks docs/protocol/detect.md, as well or as badly as mode says.
func fake(mode string) {
	switch mode {
	case "silent":
		select {} // never ready
	case "exit1":
		fmt.Fprint(os.Stderr, "camhive-detect: no such model") // no line end
		os.Exit(1)
	case "sigsys":
		die("SYS")
	case "protocol2":
		say(strings.Replace(readyText, `"protocol":1`, `"protocol":2`, 1), nil)
	case "unconfined":
		say(strings.Replace(readyText, `"seccomp":true`, `"seccomp":false`, 1), nil)
	case "chatty":
		for range 1000 {
			fmt.Fprintln(os.Stderr, strings.Repeat("x", 1000))
		}
		say(readyText, nil)
	default:
		say(readyText, nil)
	}
	in := bufio.NewReader(os.Stdin)
	last := uint32(0)
	for {
		var head [16]byte
		if _, err := io.ReadFull(in, head[:]); err != nil {
			if mode == "deaf" {
				select {} // stdin ended, and it does not care
			}
			return
		}
		payload := make([]byte, binary.BigEndian.Uint32(head[:4])-12)
		if _, err := io.ReadFull(in, payload); err != nil {
			os.Exit(2)
		}
		id := binary.BigEndian.Uint32(head[4:8])
		if id == 0 || id == last {
			say(fmt.Sprintf(`{"id":%d,"status":"error","code":"bad_request","message":"id"}`, id), nil)
			continue
		}
		last = id
		if head[8] == 2 {
			fakeSelfTest(mode, id)
			continue
		}
		obey(id, scene(payload))
	}
}

func fakeSelfTest(mode string, id uint32) {
	if mode == "selftest" {
		say(fmt.Sprintf(`{"id":%d,"status":"error","code":"self_test_failed","message":"person at 0.1"}`, id), nil)
		return
	}
	say(fmt.Sprintf(`{"id":%d,"status":"ok"}`, id), nil)
}

const (
	personText = `{"id":%d,"status":"ok","width":640,"height":360,"detections":[{"class":"person","score":%s,"box":[0.1,0.2,0.3,0.9]}],"crop":{"detection":0,"width":2,"height":2}}`
	nobodyText = `{"id":%d,"status":"ok","width":640,"height":360,"detections":[]}`
)

// obey does what the picture says: a command and its argument. Anything
// after a line break only makes the picture larger.
func obey(id uint32, picture string) {
	line, _, _ := strings.Cut(picture, "\n")
	command, arg, _ := strings.Cut(line, " ")
	rgb := make([]byte, 12)
	switch command {
	case "person": // with a score
		say(fmt.Sprintf(personText, id, arg), rgb)
	case "nobody":
		say(fmt.Sprintf(nobodyText, id), nil)
	case "refuse":
		say(fmt.Sprintf(`{"id":%d,"status":"no_decision","code":%q,"message":"m"}`, id, arg), nil)
	case "bad": // the client's own mistake
		say(fmt.Sprintf(`{"id":%d,"status":"error","code":"bad_request","message":"m"}`, id), nil)
	case "internal":
		say(fmt.Sprintf(`{"id":%d,"status":"error","code":"internal","message":"out of memory"}`, id), nil)
		os.Exit(3)
	case "hang":
		select {}
	case "late":
		d, _ := time.ParseDuration(arg)
		time.Sleep(d)
		say(fmt.Sprintf(nobodyText, id), nil)
	case "wrongid":
		say(fmt.Sprintf(nobodyText, id+1), nil)
	case "garbage":
		_, _ = os.Stdout.WriteString("HTTP/1.1 200 OK\r\n\r\n")
		select {}
	case "oversized":
		say(fmt.Sprintf(personText, id, "0.9"), make([]byte, 1<<20))
	case "exit":
		code := 0
		_, _ = fmt.Sscan(arg, &code)
		os.Exit(code)
	case "signal":
		die(arg)
	case "cut": // half an answer, then a crash
		b := frame(fmt.Sprintf(personText, id, "0.9"), rgb)
		_, _ = os.Stdout.Write(b[:len(b)/2])
		die("SEGV")
	case "cutexit": // half an answer, then an exit as if all were well
		b := frame(fmt.Sprintf(personText, id, "0.9"), rgb)
		_, _ = os.Stdout.Write(b[:len(b)/2])
		os.Exit(0)
	case "mute": // closes stdout and stays
		_ = os.Stdout.Close()
		select {}
	case "eat": // MiB, and answers
		mib := 0
		_, _ = fmt.Sscan(arg, &mib)
		eaten = make([]byte, mib<<20)
		for i := 0; i < len(eaten); i += 4096 {
			eaten[i] = 1
		}
		say(fmt.Sprintf(nobodyText, id), nil)
	case "later": // answers, then dies while nobody asks
		say(fmt.Sprintf(nobodyText, id), nil)
		time.Sleep(100 * time.Millisecond)
		die(arg)
	}
}

var eaten []byte

func say(text string, rest []byte) { _, _ = os.Stdout.Write(frame(text, rest)) }

// die ends the process by a signal. Go's runtime would catch it, a shell in
// its place does not; no core is dumped.
func die(signal string) {
	_ = syscall.Exec("/bin/sh", []string{"sh", "-c", "ulimit -c 0; kill -s " + signal + " $$"}, nil)
}
