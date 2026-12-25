package video

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/camhive/hive/internal/testports"
	"github.com/camhive/hive/internal/video/enginetest"
)

// another starts this test's binary in a role with an engine of cfg and
// returns the process and its engine's id.
func another(t *testing.T, role string, cfg MediaMTXConfig) (*exec.Cmd, int) {
	t.Helper()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), roleEnv+"="+role, configEnv+"="+string(raw))
	cmd.Stderr = os.Stderr
	if _, err := cmd.StdinPipe(); err != nil { // it ends with this test
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(out).ReadString('\n')
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("the other process said %q", line)
	}
	return cmd, pid
}

func answers(port int) bool {
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(context.Background(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not within 10 s: " + what)
		}
	}
}

// #233: a Hive that is killed takes its engine along: the kernel signals the
// engine on Linux, the job object ends it on Windows.
func TestAKilledHiveLeavesNoEngine(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("nothing on this system ends the engine of a killed hive")
	}
	dir, ports := t.TempDir(), testports.Get(t, 3)
	hive, pid := another(t, hiveRole, MediaMTXConfig{Binary: enginetest.Install(t, dir), APIPort: ports[0], WebRTCPort: ports[1], WebRTCUDPPort: ports[2],
		WorkDir: filepath.Join(dir, "engine"), ArchiveDir: filepath.Join(dir, "archive")})
	if !answers(ports[0]) {
		t.Fatal("no engine")
	}
	_ = hive.Process.Kill()
	_ = hive.Wait()
	defer func() {
		if p, err := os.FindProcess(pid); err == nil && t.Failed() {
			_ = p.Kill()
		}
	}()
	eventually(t, "the end of the engine", func() bool { return !answers(ports[0]) })
}
