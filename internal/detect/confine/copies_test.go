//go:build linux

package confine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/camhive/hive/internal/detect"
	"github.com/camhive/hive/internal/update"
)

// shop is a hive's own directory, the source, and the place for the copies,
// both below a directory that only the test's user can change.
type shop struct {
	copies
	t      *testing.T
	source string
	files  []update.BundleFile
}

func newShop(t *testing.T) *shop {
	t.Helper()
	top := t.TempDir()
	if err := os.Chmod(top, 0o755); err != nil {
		t.Fatal(err)
	}
	s := &shop{t: t, source: filepath.Join(top, "source"), copies: copies{dir: filepath.Join(top, "lib", "camhive-detect"), top: top, owner: uint32(os.Geteuid())}}
	for _, d := range []string{s.source, filepath.Dir(s.dir)} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, role := range map[string]update.Role{"camhive-detect": update.Executable, "model.param": update.Data} {
		content := "the " + name
		if err := os.WriteFile(filepath.Join(s.source, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(content))
		s.files = append(s.files, update.BundleFile{Name: name, Role: role, SHA256: hex.EncodeToString(sum[:])})
	}
	return s
}

func (s *shop) place(version string) error { return s.copies.place(version, s.source, s.files) }

func (s *shop) mustPlace(version string) {
	s.t.Helper()
	if err := s.place(version); err != nil {
		s.t.Fatal(err)
	}
	s.wantRight(version)
}

// wantRight checks the version's copy: these files and their content, and
// what wantModes does.
func (s *shop) wantRight(version string) {
	s.t.Helper()
	for _, f := range s.files {
		path := filepath.Join(s.version(version), f.Name)
		if raw, err := os.ReadFile(path); err != nil || string(raw) != "the "+f.Name {
			s.t.Errorf("%s: %q, %v", path, raw, err)
		}
	}
	s.wantModes(version)
}

// wantModes checks the owner and the mode of the copy, and that nothing else
// is beside it.
func (s *shop) wantModes(version string) {
	s.t.Helper()
	want := map[string]os.FileMode{s.dir: 0o755, s.version(version): 0o755}
	for _, f := range s.files {
		mode := os.FileMode(0o644)
		if f.Role == update.Executable {
			mode = 0o755
		}
		want[filepath.Join(s.version(version), f.Name)] = mode
	}
	for path, mode := range want {
		st, err := os.Lstat(path)
		if err != nil {
			s.t.Error(err)
			continue
		}
		sys := st.Sys().(*syscall.Stat_t)
		if st.Mode()&(os.ModePerm|os.ModeSetgid|os.ModeSetuid) != mode || st.Mode()&os.ModeSymlink != 0 || sys.Uid != s.owner {
			s.t.Errorf("%s: %v of uid %d, want %v of %d", path, st.Mode(), sys.Uid, mode, s.owner)
		}
	}
	if entries, _ := os.ReadDir(s.version(version)); len(entries) != len(s.files) {
		s.t.Errorf("%d entries, want %d", len(entries), len(s.files))
	}
}

// entries are the names in the directory of the copies.
func (c copies) entries() string {
	names, _ := filepath.Glob(filepath.Join(c.dir, "*"))
	for i, n := range names {
		names[i] = filepath.Base(n)
	}
	return strings.Join(names, " ")
}

func inode(t *testing.T, path string) uint64 {
	t.Helper()
	st, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Sys().(*syscall.Stat_t).Ino
}

func TestTheCopyIsTheManifestsAndForRootAlone(t *testing.T) {
	for _, umask := range []int{0o022, 0o077, 0} {
		old := syscall.Umask(umask)
		s := newShop(t)
		s.mustPlace("0.1.13")
		s.mustPlace("0.1.14-dev+abc")
		s.mustPlace("dev")
		syscall.Umask(old)
	}
}

func TestARightCopyIsLeftAlone(t *testing.T) {
	s := newShop(t)
	s.mustPlace("1.0.0")
	binary := filepath.Join(s.version("1.0.0"), "camhive-detect")
	was := inode(t, binary)
	s.mustPlace("1.0.0")
	if inode(t, binary) != was {
		t.Error("copied again although nothing had changed")
	}
}

// Whatever is wrong with a copy, it is replaced before anything runs it.
func TestAWrongCopyIsReplaced(t *testing.T) {
	for name, spoil := range map[string]func(dir, file string) error{
		"changed":         func(_, f string) error { return os.WriteFile(f, []byte("somebody else's"), 0o755) },
		"cut":             func(_, f string) error { return os.Truncate(f, 3) },
		"gone":            func(_, f string) error { return os.Remove(f) },
		"writable by all": func(_, f string) error { return os.Chmod(f, 0o777) },
		"setuid":          func(_, f string) error { return os.Chmod(f, 0o755|os.ModeSetuid) },
		"not executable":  func(_, f string) error { return os.Chmod(f, 0o644) },
		"closed":          func(d, _ string) error { return os.Chmod(d, 0o700) },
		"a stopped start": func(d, _ string) error { return os.Rename(d, d+".partial") },
	} {
		s := newShop(t)
		s.mustPlace("1.0.0")
		file := filepath.Join(s.version("1.0.0"), "camhive-detect")
		if err := spoil(filepath.Dir(file), file); err != nil {
			t.Fatal(err)
		}
		if err := s.place("1.0.0"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		s.wantRight("1.0.0")
	}
}

// Nothing is ever read or written through a link, on either side, nor in a
// directory somebody else could change.
func TestWhatLiesInTheWayIsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		lay  func(s *shop, elsewhere string) error
		want error
	}{
		"a link for the file": {func(s *shop, e string) error {
			f := filepath.Join(s.version("1.0.0"), "camhive-detect")
			return errors.Join(os.Remove(f), os.Symlink(filepath.Join(e, "camhive-detect"), f))
		}, detect.ErrDirectoryRefused},
		"a link to nowhere for the file": {func(s *shop, e string) error {
			f := filepath.Join(s.version("1.0.0"), "model.param")
			return errors.Join(os.Remove(f), os.Symlink(filepath.Join(e, "none"), f))
		}, detect.ErrDirectoryRefused},
		"a directory for the file": {func(s *shop, _ string) error {
			f := filepath.Join(s.version("1.0.0"), "camhive-detect")
			return errors.Join(os.Remove(f), os.Mkdir(f, 0o755))
		}, detect.ErrDirectoryRefused},
		"a pipe for the file": {func(s *shop, _ string) error {
			f := filepath.Join(s.version("1.0.0"), "camhive-detect")
			return errors.Join(os.Remove(f), syscall.Mkfifo(f, 0o755))
		}, detect.ErrDirectoryRefused},
		"a link for the version": {func(s *shop, e string) error {
			return errors.Join(os.RemoveAll(s.version("1.0.0")), os.Symlink(e, s.version("1.0.0")))
		}, detect.ErrDirectoryRefused},
		"a version others can write in": {func(s *shop, _ string) error { return os.Chmod(s.version("1.0.0"), 0o777) }, detect.ErrDirectoryRefused},
		"a link for the directory": {func(s *shop, e string) error {
			return errors.Join(os.RemoveAll(s.dir), os.Symlink(e, s.dir))
		}, detect.ErrDirectoryRefused},
		"a file for the directory": {func(s *shop, _ string) error {
			return errors.Join(os.RemoveAll(s.dir), os.WriteFile(s.dir, nil, 0o600))
		}, detect.ErrDirectoryRefused},
		"a directory others can write in":    {func(s *shop, _ string) error { return os.Chmod(s.dir, 0o1777) }, detect.ErrDirectoryRefused},
		"a directory its group can write in": {func(s *shop, _ string) error { return os.Chmod(s.dir, 0o775) }, detect.ErrDirectoryRefused},
		"a parent others can write in":       {func(s *shop, _ string) error { return os.Chmod(filepath.Dir(s.dir), 0o757) }, detect.ErrDirectoryRefused},
		"a grandparent others can write in":  {func(s *shop, _ string) error { return os.Chmod(s.top, 0o757) }, detect.ErrDirectoryRefused},
		"a link for the source's file":       {func(s *shop, e string) error { return s.sourceLink(e) }, detect.ErrFilesChanged},
		"a source's file that is another":    {func(s *shop, _ string) error { return s.spoilSource() }, detect.ErrFilesChanged},
		"a source's file that is not there":  {func(s *shop, _ string) error { return s.loseSource() }, detect.ErrFilesChanged},
		"a pipe for the source's file":       {func(s *shop, _ string) error { return s.pipeSource() }, detect.ErrFilesChanged},
	} {
		t.Run(name, func(t *testing.T) {
			s := newShop(t)
			s.mustPlace("1.0.0")
			elsewhere := t.TempDir()
			theirs := filepath.Join(elsewhere, "camhive-detect")
			if err := os.WriteFile(theirs, []byte("the camhive-detect"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := c.lay(s, elsewhere); err != nil {
				t.Fatal(err)
			}
			if err := s.place("1.0.0"); !errors.Is(err, c.want) {
				t.Fatalf("%v, want %v", err, c.want)
			}
			if entries, _ := os.ReadDir(elsewhere); len(entries) != 1 {
				t.Errorf("wrote through the link: %v", entries)
			}
			if raw, _ := os.ReadFile(theirs); string(raw) != "the camhive-detect" {
				t.Errorf("wrote through the link: %q", raw)
			}
			if left, _ := filepath.Glob(filepath.Join(s.dir, "*.partial")); len(left) != 0 {
				t.Errorf("left %v", left)
			}
		})
	}
}

// loseCopy makes the next place need the source.
func (s *shop) loseCopy() error { return os.RemoveAll(s.version("1.0.0")) }

func (s *shop) sourceLink(elsewhere string) error {
	f := filepath.Join(s.source, "camhive-detect")
	return errors.Join(s.loseCopy(), os.Remove(f), os.Symlink(filepath.Join(elsewhere, "camhive-detect"), f))
}

func (s *shop) spoilSource() error {
	return errors.Join(s.loseCopy(), os.WriteFile(filepath.Join(s.source, "camhive-detect"), []byte("another"), 0o600))
}

func (s *shop) loseSource() error {
	return errors.Join(s.loseCopy(), os.Remove(filepath.Join(s.source, "camhive-detect")))
}

func (s *shop) pipeSource() error {
	f := filepath.Join(s.source, "camhive-detect")
	return errors.Join(s.loseCopy(), os.Remove(f), syscall.Mkfifo(f, 0o600))
}

// The directory of another user is refused: what is in it is theirs.
func TestADirectoryOfSomebodyElseIsRefused(t *testing.T) {
	s := newShop(t)
	s.mustPlace("1.0.0")
	if os.Geteuid() == 0 {
		if err := os.Lchown(s.dir, 1000, 1000); err != nil {
			t.Fatal(err)
		}
	} else {
		s.owner++ // not root: everybody else's then
	}
	if err := s.place("1.0.0"); !errors.Is(err, detect.ErrDirectoryRefused) {
		t.Fatal(err)
	}
}

func TestAVersionIsNoPath(t *testing.T) {
	s := newShop(t)
	for _, v := range []string{"", ".", "..", "../x", "a/b", "/etc", ".hidden", "1.0.0/../../x", "1.0 0"} {
		if err := s.place(v); err == nil {
			t.Errorf("%q was taken", v)
		}
	}
}

// What an updated hive leaves behind goes; what is not a copy stays.
func TestOldVersionsAreRemoved(t *testing.T) {
	s := newShop(t)
	for _, v := range []string{"1.0.0", "1.1.0", "1.2.0", "dev"} {
		s.mustPlace(v)
	}
	elsewhere := t.TempDir()
	if err := os.WriteFile(filepath.Join(elsewhere, "keep"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		os.Mkdir(filepath.Join(s.dir, "lost+found"), 0o700),
		os.Mkdir(filepath.Join(s.dir, "1.2.0.partial"), 0o700),
		os.Symlink(elsewhere, filepath.Join(s.dir, "0.9.0")),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := s.prune([]string{"1.1.0", "1.2.0"}); err != nil {
		t.Fatal(err)
	}
	if got := s.entries(); got != "1.1.0 1.2.0 lost+found" {
		t.Errorf("left: %s", got)
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "keep")); err != nil {
		t.Errorf("followed a link: %v", err)
	}
	if err := os.Chmod(s.dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := s.prune(nil); !errors.Is(err, detect.ErrDirectoryRefused) {
		t.Errorf("in a directory that is not root's alone: %v", err)
	}
}

func TestRemoveTakesAllCopies(t *testing.T) {
	s := newShop(t)
	if err := s.remove(); err != nil {
		t.Fatalf("none there: %v", err)
	}
	s.mustPlace("1.0.0")
	if err := s.remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(s.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, s.dir); err != nil {
		t.Fatal(err)
	}
	if err := s.remove(); !errors.Is(err, detect.ErrDirectoryRefused) {
		t.Fatalf("a link: %v", err)
	}
}

func TestACopyThatCannotBeWrittenIsAnError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write everywhere")
	}
	s := newShop(t)
	if err := os.Chmod(filepath.Dir(s.dir), 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Dir(s.dir), 0o755)
	if err := s.place("1.0.0"); !errors.Is(err, os.ErrPermission) || errors.Is(err, detect.ErrDirectoryRefused) || errors.Is(err, detect.ErrFilesChanged) {
		t.Fatal(err)
	}
}
