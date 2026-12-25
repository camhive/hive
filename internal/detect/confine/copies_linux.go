package confine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/camhive/hive/internal/detect"
	"github.com/camhive/hive/internal/update"
)

// copies are the sidecar's files where its user can read them:
// <dir>/<version>/<file>.
//
// They are safe by who can write there: root alone, in dir and in every
// directory above it. That is checked from the top down, so nobody else can
// swap a part of the path once it was looked at, and between the last hash of
// a file and its start there is nobody who could change it.
type copies struct {
	dir   string // "/var/lib/camhive-detect"
	top   string // the first directory that is checked: "/"
	owner uint32 // of the directories and the files: 0
}

var systemCopies = copies{dir: "/var/lib/camhive-detect", top: "/"}

const partial = ".partial" // a version that is being copied

func (c copies) version(v string) string { return filepath.Join(c.dir, v) }

// versionName is what the directory of a version may be called; isCopy says
// whether an entry of dir can be one.
var versionName = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+-]*$`)

func isCopy(name string) bool {
	return name[0] >= '0' && name[0] <= '9' || strings.TrimSuffix(name, partial) == devVersion
}

func directoryRefused(format string, args ...any) error {
	return fmt.Errorf("%w: %s", detect.ErrDirectoryRefused, fmt.Sprintf(format, args...))
}

// place makes sure that files lie in the version's directory as their
// manifest says, with the content of source where they do not yet. Every file
// there was hashed when it returns, also the ones it has just written.
func (c copies) place(version, source string, files []update.BundleFile) error {
	if !versionName.MatchString(version) {
		return fmt.Errorf("confine: %q cannot be a version's directory", version)
	}
	if err := c.open(); err != nil {
		return err
	}
	if right, err := c.right(version, files); right || err != nil {
		return err
	}
	if err := c.fetch(version, source, files); err != nil {
		return err
	}
	right, err := c.right(version, files)
	if err == nil && !right {
		err = fmt.Errorf("%w: %s, just written", detect.ErrFilesChanged, c.version(version))
	}
	return err
}

// open creates dir where it is missing and checks it.
func (c copies) open() error {
	if err := c.check(filepath.Dir(c.dir)); err != nil {
		return err
	}
	if err := os.Mkdir(c.dir, 0o755); err != nil && !errors.Is(err, os.ErrExist) { //nolint:gosec // the sidecar's user reads there
		return err
	}
	if err := c.check(c.dir); err != nil {
		return err
	}
	return os.Chmod(c.dir, 0o755) //nolint:gosec // whatever the umask; see above
}

// check refuses dir unless it and all above it, up to top, are directories
// that nobody but the owner can change.
func (c copies) check(dir string) error {
	if dir != c.top && dir != filepath.Dir(dir) {
		if err := c.check(filepath.Dir(dir)); err != nil {
			return err
		}
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	switch {
	case !st.IsDir():
		return directoryRefused("%s is a link or a file", dir)
	case !ok || sys.Uid != c.owner:
		return directoryRefused("%s does not belong to root", dir)
	case st.Mode().Perm()&0o022 != 0:
		return directoryRefused("others than root can write in %s (mode %04o)", dir, st.Mode().Perm())
	}
	return nil
}

// right reports whether the version's directory holds files as the manifest
// says. It is an error when something is in the way that no hive has put
// there.
func (c copies) right(version string, files []update.BundleFile) (bool, error) {
	dir := c.version(version)
	st, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := c.check(dir); err != nil {
		return false, err
	}
	all := st.Mode() == os.ModeDir|0o755
	for _, f := range files {
		ok, err := c.rightFile(filepath.Join(dir, f.Name), f)
		if err != nil {
			return false, err
		}
		all = all && ok
	}
	return all, nil
}

func (c copies) rightFile(path string, f update.BundleFile) (bool, error) {
	in, st, err := openPlain(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case errors.Is(err, errNotPlain):
		return false, directoryRefused("%s: %v", path, err)
	case err != nil:
		return false, err
	}
	defer in.Close() //nolint:errcheck // it was only read
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || sys.Uid != c.owner || st.Mode() != f.Role.Mode() {
		return false, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, in); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == f.SHA256, nil
}

var errNotPlain = errors.New("a link, or not a regular file")

// openPlain opens a regular file for reading. It follows no link and does
// not wait for a pipe.
func openPlain(path string) (*os.File, os.FileInfo, error) {
	in, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // a name of the manifest in a directory of root's
	if errors.Is(err, syscall.ELOOP) {
		return nil, nil, errNotPlain
	}
	if err != nil {
		return nil, nil, err
	}
	st, err := in.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = errNotPlain
	}
	if err != nil {
		_ = in.Close()
		return nil, nil, err
	}
	return in, st, nil
}

// fetch replaces the version's directory by one with files from source, each
// hashed while it is copied. A crash leaves the old one, none or the new one.
func (c copies) fetch(version, source string, files []update.BundleFile) error {
	dir, tmp := c.version(version), c.version(version)+partial
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := os.Mkdir(tmp, 0o755); err != nil { //nolint:gosec // the sidecar's user reads there
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }() // nothing once it is renamed
	for _, f := range files {
		if err := fetchFile(tmp, source, f); err != nil {
			return err
		}
	}
	if err := errors.Join(os.Chmod(tmp, 0o755), os.RemoveAll(dir)); err != nil { //nolint:gosec // whatever the umask
		return err
	}
	return os.Rename(tmp, dir)
}

func fetchFile(dst, source string, f update.BundleFile) error {
	in, _, err := openPlain(filepath.Join(source, f.Name))
	if err == nil {
		defer in.Close() //nolint:errcheck // it was only read
		_, err = update.Place(dst, f, in)
	}
	if errors.Is(err, update.ErrBundle) || errors.Is(err, errNotPlain) || errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %s in %s: %w", detect.ErrFilesChanged, f.Name, source, err)
	}
	return err
}

// prune removes the copies of all versions but keep.
func (c copies) prune(keep []string) error {
	if err := c.check(c.dir); err != nil {
		return err
	}
	entries, err := os.ReadDir(c.dir)
	for _, e := range entries {
		if isCopy(e.Name()) && !slices.Contains(keep, e.Name()) {
			err = errors.Join(err, os.RemoveAll(c.version(e.Name()))) // a link itself, not what it names
		}
	}
	return err
}

// remove removes dir with all copies.
func (c copies) remove() error {
	err := c.check(c.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return os.RemoveAll(c.dir)
}

// RemoveCopies removes every copy of the sidecar, for `hive uninstall`.
func RemoveCopies() error { return systemCopies.remove() }
