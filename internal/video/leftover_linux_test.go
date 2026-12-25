package video

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/camhive/hive/internal/video/enginetest"
)

// left has an earlier hive leave an engine of cfg behind.
func left(t *testing.T, cfg MediaMTXConfig) (pid int) {
	t.Helper()
	hive, pid := another(t, oldRole, cfg)
	if err := hive.Wait(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	eventually(t, "the leftover engine", func() bool { return answers(cfg.APIPort) })
	return pid
}

// orphan runs a program in dir whose parent has ended.
func orphan(t *testing.T, dir string, args ...string) (pid int) {
	t.Helper()
	sh := exec.Command("sh", append([]string{"-c", `"$@" >/dev/null 2>&1 & echo $!`, "sh"}, args...)...)
	sh.Dir = dir
	out, err := sh.Output()
	if err != nil {
		t.Fatal(err)
	}
	if pid, err = strconv.Atoi(strings.TrimSpace(string(out))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

// #233: an engine that an earlier hive of this data directory left behind is
// ended, whether it listens or not, and the owner hears of it.
func TestAnEngineLeftBehindIsEnded(t *testing.T) {
	for _, behaviour := range []string{"", enginetest.Deaf} {
		t.Run("behaviour "+behaviour, func(t *testing.T) {
			m := standIn(t, behaviour)
			var told []int
			finished := false
			WithLeftover(func(pid int) { told, finished = append(told, pid), enginetest.Finished(m.WorkDir) })(m)
			old := left(t, m.MediaMTXConfig)
			if err := m.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = m.Stop() }()
			if runs(old) || m.PID() == old || !answers(m.APIPort) {
				t.Errorf("the leftover %d runs: %v; the engine is %d", old, runs(old), m.PID())
			}
			if !slices.Equal(told, []int{old}) {
				t.Errorf("told of %v, want %d", told, old)
			}
			if behaviour != enginetest.Deaf && !finished {
				t.Error("the leftover was killed before it had closed its segments")
			}
		})
	}
}

// Whatever else runs is left alone, and the start fails with words for the
// owner while it holds a port.
func TestOnlyALeftoverIsEnded(t *testing.T) {
	refused := func(t *testing.T, m *MediaMTX, pid int, words string) {
		t.Helper()
		WithLeftover(func(pid int) { t.Errorf("%d was ended", pid) })(m)
		err := m.Start(t.Context())
		if err == nil || !strings.Contains(err.Error(), words) {
			t.Errorf("Start: %v, want %q", err, words)
			_ = m.Stop()
		}
		if m.PID() != 0 || !runs(pid) {
			t.Errorf("engine %d started; the other process runs: %v", m.PID(), runs(pid))
		}
	}
	taken := func(m *MediaMTX) string { return "port " + strconv.Itoa(m.APIPort) + "/tcp is not free" }

	t.Run("an engine of another data directory", func(t *testing.T) {
		m := standIn(t, "")
		other := m.MediaMTXConfig
		other.WorkDir = filepath.Join(t.TempDir(), "engine")
		refused(t, m, left(t, other), taken(m))
	})
	t.Run("an engine that runs elsewhere, as one in a container does", func(t *testing.T) {
		m := standIn(t, "")
		conf, _, err := m.writeConfig()
		if err != nil {
			t.Fatal(err)
		}
		pid := orphan(t, t.TempDir(), m.Binary, conf)
		eventually(t, "the other engine", func() bool { return answers(m.APIPort) })
		refused(t, m, pid, taken(m))
	})
	t.Run("the engine of a hive that runs", func(t *testing.T) {
		m := standIn(t, "")
		hive, pid := another(t, hiveRole, m.MediaMTXConfig)
		refused(t, m, pid, "another hive runs")
		_ = hive.Process.Kill()
		_ = hive.Wait()
		eventually(t, "the end of the engine", func() bool { return !runs(pid) })
	})
	t.Run("a program that reads the engine's configuration", func(t *testing.T) {
		m := standIn(t, "")
		conf, _, err := m.writeConfig()
		if err != nil {
			t.Fatal(err)
		}
		pid := orphan(t, m.WorkDir, "tail", "-f", conf)
		if err := m.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		_ = m.Stop()
		if !runs(pid) {
			t.Error("it was ended")
		}
	})
}

// In a container whose init collects no children an ended engine stays in the
// process table. This test is such a parent.
func TestAnEngineThatNobodyCollectsHasEnded(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Wait() }()
	p, err := os.FindProcess(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := gone(t.Context(), p, 100*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("while it runs: %v", err)
	}
	_ = p.Kill()
	if err := gone(t.Context(), p, 5*time.Second); err != nil {
		t.Errorf("once it has ended: %v", err)
	}
}

// Each part of the proof counts.
func TestWhatProvesALeftover(t *testing.T) {
	const conf = "/data/engine/mediamtx.yml"
	leftover := look{exe: "/usr/lib/camhive/mediamtx", args: []string{"/usr/lib/camhive/mediamtx", conf}, here: true, parent: "systemd"}
	for name, change := range map[string]func(*look){
		"as it is":                               func(*look) {},
		"of another version":                     func(l *look) { l.exe = "/var/lib/camhive-updater/versions/0.1.12/mediamtx" },
		"replaced by a package":                  func(l *look) { l.exe += " (deleted)" },
		"no: another program":                    func(l *look) { l.exe = "/usr/bin/vim" },
		"no: another program of a like name":     func(l *look) { l.exe += "-old" },
		"no: another configuration":              func(l *look) { l.args[1] = "/other/engine/mediamtx.yml" },
		"no: no configuration":                   func(l *look) { l.args = l.args[:1] },
		"no: more arguments":                     func(l *look) { l.args = append(l.args, "x") },
		"no: the same path in another container": func(l *look) { l.here = false },
		"no: a hive runs it":                     func(l *look) { l.parent = "hive" },
	} {
		l := leftover
		l.args = slices.Clone(leftover.args)
		change(&l)
		got := l.isEngineOf("/opt/new/mediamtx", conf) && !l.hasHive("hive")
		if want := !strings.HasPrefix(name, "no: "); got != want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// A port that a program holds is named, for each of the engine's.
func TestAStartWithoutItsPortsSaysWhichIsTaken(t *testing.T) {
	m := standIn(t, "")
	hold := map[string]func() (io.Closer, error){
		strconv.Itoa(m.APIPort) + "/tcp": func() (io.Closer, error) { return net.Listen("tcp", net.JoinHostPort(m.Host, strconv.Itoa(m.APIPort))) },
		strconv.Itoa(m.WebRTCPort) + "/tcp": func() (io.Closer, error) {
			return net.Listen("tcp", net.JoinHostPort(m.Host, strconv.Itoa(m.WebRTCPort)))
		},
		strconv.Itoa(m.WebRTCUDPPort) + "/udp": func() (io.Closer, error) { return net.ListenPacket("udp", ":"+strconv.Itoa(m.WebRTCUDPPort)) },
	}
	for port, take := range hold {
		held, err := take()
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Start(t.Context()); err == nil || !strings.Contains(err.Error(), "port "+port+" is not free") {
			t.Errorf("%s: %v", port, err)
		}
		_ = held.Close()
	}
	if err := m.Start(t.Context()); err != nil {
		t.Errorf("with its ports free: %v", err)
	}
	_ = m.Stop()
}
