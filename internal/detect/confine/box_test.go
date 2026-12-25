//go:build linux

package confine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/camhive/hive/internal/detect"
	"github.com/camhive/hive/internal/hiveconfig"
	"github.com/camhive/hive/internal/update"
	"github.com/camhive/hive/internal/update/journal"
)

var sidecarFiles = []string{"camhive-detect", "nanodet_plus_m_320.ncnn.param", "nanodet_plus_m_320.ncnn.bin"}

type logged struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logged) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *logged) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// release is a directory with an installed version that has the sidecar: the
// built one from dir, or files with only a name.
func release(t *testing.T, dir string) string {
	t.Helper()
	out := t.TempDir()
	put := func(name string, role update.Role, content []byte) update.BundleFile {
		sum, err := update.Place(out, update.BundleFile{Name: name, Role: role}, bytes.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}
		return update.BundleFile{Name: name, Role: role, SHA256: sum}
	}
	files := make([]update.BundleFile, 0, len(update.BundleFiles)+len(sidecarFiles))
	for _, n := range update.BundleFiles {
		files = append(files, put(n, update.Executable, []byte(n)))
	}
	for i, n := range sidecarFiles {
		content, role := []byte(n), update.Data
		if i == 0 {
			role = update.Executable
		}
		if dir != "" {
			var err error
			if content, err = os.ReadFile(filepath.Join(dir, n)); err != nil {
				t.Fatal(err)
			}
		}
		files = append(files, put(n, role, content))
	}
	raw, err := json.Marshal(map[string]any{"files": files})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, update.ManifestName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return out
}

// newBox is a box as New makes it for source, but for this test's users,
// directory, control group and updater's store.
func newBox(t *testing.T, source string) (*Box, *kernel, *logged) {
	t.Helper()
	log := &logged{}
	b, err := New("1.0.0", source, sidecarFiles, slog.New(slog.NewTextHandler(log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	b.users = writeAccounts(t, users+good, groups, locked)
	b.copies = newShop(t).copies
	k := newKernel(t, "/system.slice/"+service, 100)
	b.group = k.group
	b.stored = func() ([]string, error) { return []string{"0.9.0"}, nil }
	return b, k, log
}

func TestAVersionWithoutTheSidecarHasNoBox(t *testing.T) {
	bare := t.TempDir()
	if _, err := New("1.0.0", bare, sidecarFiles, slog.Default()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("without a manifest: %v", err)
	}
	if _, err := New("1.0.0", release(t, ""), append([]string{"another"}, sidecarFiles...), slog.Default()); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "another") {
		t.Errorf("with a manifest that lacks a file: %v", err)
	}
	broken := release(t, "")
	if err := os.WriteFile(filepath.Join(broken, update.ManifestName), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New("1.0.0", broken, sidecarFiles, slog.Default()); !errors.Is(err, update.ErrBundle) {
		t.Errorf("with a broken manifest: %v", err)
	}
	b, err := New("", release(t, ""), sidecarFiles, slog.Default())
	if err != nil || b.version != "dev" || b.copies != systemCopies || b.users != system || b.group.fs != "/sys/fs/cgroup" || b.group.service != "camhive-hive.service" {
		t.Errorf("%+v, %v", b, err)
	}
}

func TestTheBoxPreparesEveryStart(t *testing.T) {
	source := release(t, "")
	b, k, log := newBox(t, source)
	cfg, err := b.Configure(detect.Config{Binary: filepath.Join(source, sidecarFiles[0]), Model: filepath.Join(source, "nanodet_plus_m_320.ncnn")})
	if err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(b.copies.dir, "1.0.0")
	if cfg.Binary != filepath.Join(copied, "camhive-detect") || cfg.Model != filepath.Join(copied, "nanodet_plus_m_320.ncnn") || cfg.User == nil || *cfg.User != (detect.User{UID: 990, GID: 991}) {
		t.Fatalf("%+v", cfg)
	}
	for _, old := range []string{"0.8.0", "0.9.0"} {
		if err := os.MkdirAll(filepath.Join(b.copies.dir, old), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		dir, err := cfg.Prepare()
		if err != nil {
			t.Fatal(err)
		}
		k.wantDivided(dir, "100")
		if raw, err := os.ReadFile(cfg.Binary); err != nil || string(raw) != "camhive-detect" {
			t.Fatalf("%q, %v", raw, err)
		}
		if err := os.WriteFile(cfg.Binary, []byte("changed"), 0o755); err != nil { // the next start puts it right
			t.Fatal(err)
		}
	}
	if got := b.copies.entries(); got != "0.9.0 1.0.0" { // the one the updater keeps, and its own
		t.Errorf("copies: %s", got)
	}
	if log.String() != "" {
		t.Errorf("logged: %s", log)
	}
}

// A program beside the hive (tools/detectscore) has its copies to itself and
// leaves the hive's alone, also those that the updater does not list.
func TestABoxWithCopiesOfItsOwnTouchesNoOther(t *testing.T) {
	source := release(t, "")
	b, _, log := newBox(t, source)
	hives := b.copies
	if err := os.MkdirAll(filepath.Join(hives.dir, "0.8.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	own := filepath.Join(filepath.Dir(hives.dir), "own")
	if err := os.Mkdir(own, 0o700); err != nil { // as os.MkdirTemp makes it
		t.Fatal(err)
	}
	b.CopyTo(own)
	cfg, err := b.Configure(detect.Config{Binary: filepath.Join(source, sidecarFiles[0]), Model: filepath.Join(source, "nanodet_plus_m_320.ncnn")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Prepare(); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(cfg.Binary); err != nil || string(raw) != "camhive-detect" || cfg.Binary != filepath.Join(own, "1.0.0", "camhive-detect") {
		t.Errorf("%s: %q, %v", cfg.Binary, raw, err)
	}
	if got := hives.entries(); got != "0.8.0" {
		t.Errorf("the hive's copies: %s", got)
	}
	if log.String() != "" {
		t.Errorf("logged: %s", log)
	}
}

// What can fail and leave detection as it is: it starts all the same, and the
// log says why, once.
func TestTheBoxGoesOnWithoutAControlGroup(t *testing.T) {
	source := release(t, "")
	b, k, log := newBox(t, source)
	k.fail["detect"] = os.ErrPermission
	b.group = k.group
	b.stored = func() ([]string, error) { return nil, errors.New("the store cannot be read") }
	cfg, err := b.Configure(detect.Config{Binary: "camhive-detect", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(b.copies.dir, "0.9.0")
	if err := os.MkdirAll(old, 0o755); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if dir, err := cfg.Prepare(); err != nil || dir != "" {
			t.Fatalf("%q, %v", dir, err)
		}
	}
	if n := strings.Count(log.String(), "bound and no cap"); n != 1 {
		t.Errorf("said %d times:\n%s", n, log)
	}
	if _, err := os.Stat(old); err != nil || !strings.Contains(log.String(), "the store cannot be read") {
		t.Errorf("without knowing what the updater keeps nothing may go: %v\n%s", err, log)
	}
}

func TestTheBoxStartsNothingWithoutItsUserOrFiles(t *testing.T) {
	source := release(t, "")
	b, _, _ := newBox(t, source)
	cfg, err := b.Configure(detect.Config{Binary: "camhive-detect", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, u := range map[string]string{
		"gone": users, "another uid": users + strings.Replace(good, "990", "989", 1), "a shell since": users + strings.Replace(good, "nologin", "bash", 1),
	} {
		write(b.users.passwd, u)
		if _, err := cfg.Prepare(); !errors.Is(err, detect.ErrUserRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := os.Stat(cfg.Binary); err == nil {
		t.Error("copied for a user that is refused")
	}
	write(b.users.passwd, users)
	if _, err := b.Configure(detect.Config{}); !errors.Is(err, detect.ErrNoUser) {
		t.Errorf("no user: %v", err)
	}
	write(b.users.passwd, users+good)
	if err := os.WriteFile(filepath.Join(source, "camhive-detect"), []byte("another"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Prepare(); !errors.Is(err, detect.ErrFilesChanged) {
		t.Errorf("a file that is not the manifest's: %v", err)
	}
}

type nobody struct{}

func (nobody) Found(context.Context, detect.Decision) {}

// pidOf is the process that runs binary.
func pidOf(t *testing.T, binary string) string {
	t.Helper()
	lines, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, l := range lines {
		if raw, _ := os.ReadFile(l); strings.HasPrefix(string(raw), binary+"\x00") {
			return filepath.Base(filepath.Dir(l))
		}
	}
	t.Fatalf("nothing runs %s", binary)
	return ""
}

func proc(t *testing.T, pid, file string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("/proc", pid, file))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func waitReady(t *testing.T, d *detect.Detector, log *logged) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); !d.Ready(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the sidecar is not ready:\n%s", log)
		}
	}
}

func builtSidecar(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("CAMHIVE_DETECT_DIR")
	if dir == "" {
		t.Skip("CAMHIVE_DETECT_DIR is not set: no built sidecar (task detect:build)")
	}
	return dir
}

// boxForReal is a box for the built sidecar. As root everything is the
// system's own: the test must run in a container then (tools/detect-root.sh),
// and `hive install`'s way to the user is tested with it. Anybody else has
// copies in a directory of the test, and the sidecar runs as nobody else.
func boxForReal(t *testing.T) (*Box, detect.Config, *logged) {
	t.Helper()
	root := os.Geteuid() == 0
	if root && os.Getenv("CAMHIVE_ROOT_CONTAINER") == "" {
		t.Skip("as root this changes the system: run tools/detect-root.sh")
	}
	source := release(t, builtSidecar(t))
	b, _, log := newBox(t, source)
	if root {
		b.users, b.copies = system, systemCopies
		for range 2 {
			if err := CreateUser(); err != nil {
				t.Fatal(err)
			}
		}
	}
	b.group = systemGroup
	cfg, err := b.Configure(detect.Config{Binary: filepath.Join(source, sidecarFiles[0]), Model: filepath.Join(source, "nanodet_plus_m_320.ncnn"), Sink: nobody{}, Logger: b.log})
	if err != nil {
		t.Fatal(err)
	}
	if !root {
		cfg.User = nil
	}
	return b, cfg, log
}

func startForReal(t *testing.T, cfg detect.Config, log *logged) (pid string) {
	t.Helper()
	d, err := detect.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	waitReady(t, d, log)
	t.Logf("%s", log)
	return pidOf(t, cfg.Binary)
}

// wantUser: the sidecar is the dedicated user and nothing else.
func wantUser(t *testing.T, pid string, u *detect.User) {
	t.Helper()
	status := strings.Join(strings.Fields(proc(t, pid, "status")), " ")
	for _, want := range []string{
		fmt.Sprintf(" Uid: %d %[1]d %[1]d %[1]d Gid: %d %[2]d %[2]d %[2]d ", u.UID, u.GID), " Groups: NStgid: ",
		" CapPrm: 0000000000000000 CapEff: 0000000000000000 ", " NoNewPrivs: 1 ", " Seccomp: 2 ",
	} {
		if !strings.Contains(status, want) {
			t.Errorf("no %q in\n%s", want, status)
		}
	}
}

// On a real cgroup v2 that was handed over: the test's own processes move into
// main, and the sidecar starts in detect under the cap. Without root by
// tools/detect-delegated.sh, as root and as the dedicated user by
// tools/detect-root.sh.
func TestTheBoxForReal(t *testing.T) {
	if os.Getenv("CAMHIVE_DELEGATED") == "" {
		t.Skip("CAMHIVE_DELEGATED is not set: no control group of its own (tools/detect-delegated.sh)")
	}
	b, cfg, log := boxForReal(t)
	own := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(proc(t, "self", "cgroup")), "0::"), "/main")
	b.group.service = filepath.Base(own)
	dir := filepath.Join("/sys/fs/cgroup", own)
	if !delegated(dir) { // the user's systemd does not mark what it hands over; the system's does
		if err := unix.Setxattr(dir, "user.delegate", []byte("1"), 0); err != nil {
			t.Fatal(err)
		}
	}
	pid := startForReal(t, cfg, log)
	if cfg.User != nil {
		wantUser(t, pid, cfg.User)
	}
	if got := strings.TrimSpace(proc(t, pid, "cgroup")); got != "0::"+own+"/detect" {
		t.Errorf("the sidecar is in %s", got)
	}
	if got := strings.TrimSpace(proc(t, "self", "cgroup")); got != "0::"+own+"/main" {
		t.Errorf("the hive is in %s", got)
	}
	for file, want := range map[string]string{"cgroup.procs": "", "cgroup.subtree_control": "memory", "detect/memory.max": "314572800", "detect/memory.swap.max": "0", "detect/cgroup.procs": pid, "main/memory.max": "max"} {
		if raw, err := os.ReadFile(filepath.Join(dir, file)); err != nil || strings.TrimSpace(string(raw)) != want {
			t.Errorf("%s: %q, %v; want %q", file, raw, err, want)
		}
	}
	if !strings.Contains(log.String(), "capped in "+dir+"/detect") || strings.Contains(log.String(), "level=WARN") {
		t.Errorf("log:\n%s", log)
	}
	if script := os.Getenv("CAMHIVE_BOX_SCRIPT"); script != "" {
		ownerScript(t, script, own)
	}
}

// ownerScript runs tools/detect-box.sh against the running sidecar, with a
// stand-in for systemctl, which a container does not have.
func ownerScript(t *testing.T, script, group string) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\necho "+group+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", script)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil || !strings.Contains(string(out), "\nOK: ") {
		t.Errorf("the owner's script: %v", err)
	}
}

// as runs a shell command as the user.
func as(t *testing.T, u detect.User, command string) (string, error) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: u.UID, Gid: u.GID}}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func needsRootContainer(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 || os.Getenv("CAMHIVE_ROOT_CONTAINER") == "" {
		t.Skip("needs root in a container: tools/detect-root.sh")
	}
}

// A hive that is root outside its service, so without a control group: the
// user that `hive install` makes runs the copy in /var/lib, under RLIMIT_AS.
// Neither that user nor any other can change what runs, and a changed copy is
// put right by the next start.
func TestAsRootTheSidecarRunsFromItsCopy(t *testing.T) {
	needsRootContainer(t)
	b, cfg, log := boxForReal(t)
	b.group.service = "not-this-one.service"
	if cfg.Binary != "/var/lib/camhive-detect/1.0.0/camhive-detect" {
		t.Fatalf("would run %s", cfg.Binary)
	}
	pid := startForReal(t, cfg, log)
	wantUser(t, pid, cfg.User)
	if l := strings.Join(strings.Fields(proc(t, pid, "limits")), " "); !strings.Contains(l, "Max address space 201326592 201326592 bytes") {
		t.Errorf("limits: %s", l)
	}
	if n := strings.Count(log.String(), "level=WARN"); n != 1 || !strings.Contains(log.String(), "not the service's") {
		t.Errorf("log:\n%s", log)
	}
	for _, u := range []detect.User{*cfg.User, {UID: 1000, GID: 1000}} {
		for _, attack := range []string{
			"echo x > camhive-detect", "echo x >> nanodet_plus_m_320.ncnn.bin", "chmod u+s camhive-detect", "rm -f camhive-detect",
			"mv camhive-detect x", "ln -s /bin/sh sh", "touch ../1.0.0.partial", "mkdir ../2.0.0", "mv ../1.0.0 ../2.0.0", "ln -s / ../2.0.0", "mv /var/lib/camhive-detect /var/lib/x",
		} {
			if out, err := as(t, u, "cd /var/lib/camhive-detect/1.0.0 && "+attack); err == nil {
				t.Errorf("uid %d could: %s\n%s", u.UID, attack, out)
			}
		}
		if out, err := as(t, u, "cat /var/lib/camhive-detect/1.0.0/* > /dev/null"); err != nil {
			t.Errorf("uid %d cannot read the copy: %s", u.UID, out)
		}
	}
	(&shop{t: t, copies: b.copies, files: b.files}).wantModes("1.0.0")

	if err := os.WriteFile(cfg.Model+".param", []byte("root's own mistake"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(cfg.Binary, int(cfg.User.UID), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Prepare(); err != nil {
		t.Fatal(err)
	}
	(&shop{t: t, copies: b.copies, files: b.files}).wantModes("1.0.0") // root's again
	if raw, _ := os.ReadFile(cfg.Model + ".param"); strings.HasPrefix(string(raw), "root's") {
		t.Error("a changed copy stayed")
	}
	if err := RemoveCopies(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("/var/lib/camhive-detect"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after hive uninstall: %v", err)
	}
	if _, err := system.lookup(); err != nil {
		t.Errorf("the user went too: %v", err)
	}
}

// The owner of a file can change it, whatever its mode: a copy that belongs to
// the sidecar's user is replaced, not handed back to root, also when its
// content is right.
func TestAsRootACopyOfAnotherOwnerIsReplaced(t *testing.T) {
	needsRootContainer(t)
	_, cfg, _ := boxForReal(t)
	look := func() *syscall.Stat_t {
		t.Helper()
		if _, err := cfg.Prepare(); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(cfg.Binary)
		if err != nil {
			t.Fatal(err)
		}
		return st.Sys().(*syscall.Stat_t)
	}
	first := look()
	if again := look(); again.Ino != first.Ino {
		t.Fatal("a copy that is right was replaced")
	}
	open, err := os.Open(cfg.Binary) // so that its inode is not used again
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	if err := os.Chown(cfg.Binary, int(cfg.User.UID), 0); err != nil {
		t.Fatal(err)
	}
	if now := look(); now.Uid != 0 || now.Ino == first.Ino {
		t.Errorf("uid %d, inode %d; it was %d", now.Uid, now.Ino, first.Ino)
	}
	if err := RemoveCopies(); err != nil {
		t.Fatal(err)
	}
}

// Somebody planted the directory before the hive ever ran, and left a sidecar
// of their own in it: nothing of it is used.
func TestAsRootAPlantedDirectoryIsRefused(t *testing.T) {
	needsRootContainer(t)
	b, cfg, _ := boxForReal(t)
	for name, plant := range map[string]string{
		"of the sidecar's user": "install -d -o camhive-detect /var/lib/camhive-detect",
		"of another user":       "install -d -o 1000 /var/lib/camhive-detect",
		"writable by all":       "install -d -m 1777 /var/lib/camhive-detect",
		"a link":                "install -d /tmp/theirs && ln -s /tmp/theirs /var/lib/camhive-detect",
		"a version of theirs":   "install -d /var/lib/camhive-detect && install -d -o 1000 /var/lib/camhive-detect/1.0.0",
		"below a parent of all": "chmod 777 /var/lib",
	} {
		if err := errors.Join(os.RemoveAll(b.copies.dir), os.Chmod("/var/lib", 0o755)); err != nil {
			t.Fatal(err)
		}
		if out, err := as(t, detect.User{}, plant); err != nil {
			t.Fatalf("%s: %s", name, out)
		}
		if _, err := cfg.Prepare(); !errors.Is(err, detect.ErrDirectoryRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := errors.Join(os.RemoveAll(b.copies.dir), os.Chmod("/var/lib", 0o755)); err != nil {
		t.Fatal(err)
	}
}

// The sidecar's user reaches nothing of an installed hive: not the data
// directory with keys, cloud.json, database and archive, not the
// configuration, not the updater's store.
func TestAsRootTheSidecarsUserReadsNothingOfTheHive(t *testing.T) {
	needsRootContainer(t)
	if err := CreateUser(); err != nil {
		t.Fatal(err)
	}
	u, err := system.lookup()
	if err != nil {
		t.Fatal(err)
	}
	paths := hiveconfig.DefaultPaths()
	if _, _, err := hiveconfig.Load(paths); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hiveconfig.LoadOrCreateKey(paths); err != nil {
		t.Fatal(err)
	}
	if err := update.EnsurePrivate(journal.DefaultDir()); err != nil {
		t.Fatal(err)
	}
	one, _ := update.ParseVersion("1.0.0")
	if err := update.OpenVersions(journal.DefaultDir()).Add(one, release(t, "")); err != nil {
		t.Fatal(err)
	}
	files := []string{paths.Config, paths.Key, paths.Link, paths.DB, filepath.Join(paths.Archive, "segment.mp4"), filepath.Join(paths.Logs, "hive.log"),
		filepath.Join(journal.DefaultDir(), "versions", "1.0.0", "hive"), filepath.Join(journal.DefaultDir(), "versions", "1.0.0", "camhive-detect")}
	for _, f := range files {
		if _, err := os.Stat(f); errors.Is(err, os.ErrNotExist) { // as open as a program may leave it: the directories must do
			err = os.WriteFile(f, []byte("secret"), 0o644)
			if err != nil {
				t.Fatal(err)
			}
		}
		if out, err := as(t, u, "cat "+f); err == nil {
			t.Errorf("reads %s: %.40q", f, out)
		}
		if out, err := as(t, u, "ls "+filepath.Dir(f)); err == nil {
			t.Errorf("lists %s: %s", filepath.Dir(f), out)
		}
	}
	if out, err := as(t, u, "find /etc/camhive /var/lib/camhive /var/lib/camhive-updater -readable -o -writable -o -executable 2>/dev/null"); out != "" {
		t.Errorf("reaches %s (%v)", out, err)
	}
}
