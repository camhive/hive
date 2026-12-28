package update

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ErrNoVersion means there is no version to run or to go back to.
var ErrNoVersion = errors.New("update: no version")

// ErrUnsafeDir means the updater's directory could be written by others.
var ErrUnsafeDir = errors.New("update: directory not private to the updater")

// ErrChanged means a stored bundle no longer matches what was installed.
var ErrChanged = errors.New("update: stored bundle changed since it was installed")

// manifest records the SHA-256 of each file of a version when it is added,
// the bundle's own ManifestName included.
const manifest = "MANIFEST.json"

// Versions is the updater's store under the data directory:
// versions/<version>/ holds a bundle, `current` names the one to run and
// update-state.json remembers the previous one and the versions that failed.
// Every change is one rename, also of both files (stateFile), so a crash leaves
// the old or the new state.
type Versions struct {
	dir   string
	write func(path string, data []byte) error // writeAtomic; tests put a failing disk in its place
}

type versionsState struct {
	Previous string   `json:"previous,omitempty"`
	Failed   []string `json:"failed,omitempty"`
	// A version that hung here after its health check (ADR-0018, amendment
	// 2026-12-27, point 7): Held until the version before has shown whether it
	// hangs too, Cleared each time that it did.
	Held    string   `json:"held,omitempty"`
	Cleared []string `json:"cleared,omitempty"`
}

// stateFile is update-state.json. What is remembered changes at the same moment as
// the version that runs (ADR-0018, amendment 2026-12-28): Next is written first, and
// holds from when `current` names its version.
type stateFile struct {
	versionsState
	Next *nextState `json:"next,omitempty"`
}

type nextState struct {
	Version string `json:"version"`
	versionsState
}

// OpenVersions uses dir (the Hive's data directory) for the store.
func OpenVersions(dir string) *Versions { return &Versions{dir: dir, write: writeAtomic} }

func (s *Versions) root() string          { return filepath.Join(s.dir, "versions") }
func (s *Versions) path(v Version) string { return filepath.Join(s.root(), v.String()) }

// File is the path of one bundle file of version v.
func (s *Versions) File(v Version, name string) string { return filepath.Join(s.path(v), name) }

// Has reports whether a complete bundle of v is stored.
func (s *Versions) Has(v Version) bool {
	for _, n := range append([]string{manifest}, BundleFiles...) {
		if _, err := os.Stat(s.File(v, n)); err != nil {
			return false
		}
	}
	return true
}

// Stored are the names of the versions in the store; none without a store.
func (s *Versions) Stored() ([]string, error) {
	entries, err := os.ReadDir(s.root())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var out []string
	for _, e := range entries {
		if v, bad := ParseVersion(e.Name()); bad == nil && e.IsDir() && s.Has(v) {
			out = append(out, e.Name())
		}
	}
	return out, err
}

// Add copies the bundle in src into the store with a manifest of its
// hashes: the files its bundle.json lists, each checked against it, or the
// known ones when it has none. A bundle that fails leaves the store as it
// was. A directory already there for v is replaced, never trusted:
// whatever put it there was not this updater installing a verified bundle.
func (s *Versions) Add(v Version, src string) error {
	files, raw, err := bundleIn(src)
	if err != nil {
		return fmt.Errorf("update: add %s: %w", v, err)
	}
	tmp := s.path(v) + ".partial"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := os.MkdirAll(tmp, 0o750); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }() // nothing once it is renamed
	if err := copyBundle(src, tmp, files, raw); err != nil {
		return fmt.Errorf("update: add %s: %w", v, err)
	}
	if err := os.RemoveAll(s.path(v)); err != nil {
		return err
	}
	return os.Rename(tmp, s.path(v))
}

// copyBundle copies files and their manifest (nil: none) from src to dst
// and records the hashes of what it wrote.
func copyBundle(src, dst string, files []BundleFile, raw []byte) (err error) {
	sums := map[string]string{}
	for _, f := range files {
		if sums[f.Name], err = copyFile(src, dst, f); err != nil {
			return err
		}
	}
	if raw != nil {
		if sums[ManifestName], err = placeManifest(dst, raw); err != nil {
			return err
		}
	}
	stored, _ := json.Marshal(sums)
	return os.WriteFile(filepath.Join(dst, manifest), stored, 0o600)
}

func copyFile(src, dst string, f BundleFile) (string, error) {
	in, err := os.Open(filepath.Join(src, f.Name)) //nolint:gosec // a checked name in a bundle directory chosen by the updater
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("%w: it lacks %s: %w", ErrBundle, f.Name, err)
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	return Place(dst, f, in)
}

// Verify checks every file of a stored bundle against the hashes written
// by Add.
func (s *Versions) Verify(v Version) error {
	raw, err := os.ReadFile(filepath.Join(s.path(v), manifest))
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrChanged, v, err)
	}
	var sums map[string]string
	if err := json.Unmarshal(raw, &sums); err != nil {
		return fmt.Errorf("%w: %s manifest", ErrChanged, v)
	}
	for _, n := range BundleFiles {
		if sums[n] == "" {
			return fmt.Errorf("%w: %s manifest lacks %s", ErrChanged, v, n)
		}
	}
	for n, want := range sums {
		got, err := fileSHA256(s.File(v, n))
		if err != nil || got != want {
			return fmt.Errorf("%w: %s %s", ErrChanged, v, n)
		}
	}
	return nil
}

func fileSHA256(p string) (string, error) {
	f, err := os.Open(p) //nolint:gosec // a file in the updater's private store
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Current is the version to run.
func (s *Versions) Current() (Version, error) {
	raw, err := os.ReadFile(filepath.Join(s.dir, "current"))
	if errors.Is(err, os.ErrNotExist) {
		return Version{}, ErrNoVersion
	}
	if err != nil {
		return Version{}, err
	}
	return ParseVersion(strings.TrimSpace(string(raw)))
}

// Seed adds the bundle a package installed and selects it unless a newer
// version is already selected (ADR-0018 §5). The package's copy is copied
// again on every start, so the stored one always matches the package.
func (s *Versions) Seed(v Version, src string) error {
	if err := s.Add(v, src); err != nil {
		return err
	}
	cur, err := s.Current()
	if err == nil && cur.Compare(v) >= 0 {
		return nil
	}
	if err != nil && !errors.Is(err, ErrNoVersion) {
		return err
	}
	return s.Switch(v)
}

// Switch selects v and remembers the version it replaces.
func (s *Versions) Switch(v Version) error {
	if !s.Has(v) {
		return fmt.Errorf("update: %s is not stored", v)
	}
	st := s.state()
	if cur, err := s.Current(); err == nil && cur.Compare(v) != 0 {
		st.Previous = cur.String()
	}
	st.Held = "" // the version that was to be compared with it no longer runs
	return s.point(v, st)
}

// point makes v the current version, and st what is remembered of it, at one moment:
// when `current` is renamed. What fails before that has changed nothing.
func (s *Versions) point(v Version, st versionsState) error {
	if err := s.save(stateFile{s.state(), &nextState{v.String(), st}}); err != nil {
		return err
	}
	if err := s.setCurrent(v); err != nil {
		return err
	}
	// Only the form that older updaters read. Without it the file says the same.
	_ = s.save(stateFile{versionsState: st})
	return nil
}

// Unfinished is a going back from the version cur to prev, the one before, that was
// remembered while `current` could not be written, or before the updater ended; back
// does it. It is one only if Rollback or Hold of cur writes just that: whatever else
// put it there, cur is not to be blamed for it.
func (s *Versions) Unfinished() (cur, prev Version, back func() (Version, error), ok bool) {
	f := s.file()
	cur, cerr := s.Current()
	prev, perr := ParseVersion(f.Previous)
	if f.Next == nil || f.Next.Version != f.Previous || cerr != nil || perr != nil || cur.Compare(prev) == 0 || !s.Has(prev) {
		return Version{}, Version{}, nil, false
	}
	switch c := cur.String(); {
	case f.Next.equal(f.left(failedHere, c)):
		return cur, prev, s.Rollback, true
	case f.Next.equal(f.left(heldHere, c)):
		return cur, prev, s.Hold, true
	}
	return Version{}, Version{}, nil, false
}

// Settle removes what is left of a change that was begun and not done, or done but
// for its last write. For the first it says which version was to run.
func (s *Versions) Settle() (begun string, dropped bool, err error) {
	f := s.file()
	if f.Next == nil {
		return "", false, nil
	}
	cur, err := s.Current()
	done := err == nil && cur.String() == f.Next.Version
	return f.Next.Version, !done, s.save(stateFile{versionsState: s.state()})
}

// Rollback marks the current version failed and goes back to the previous one.
func (s *Versions) Rollback() (Version, error) {
	return s.back(failedHere)
}

// Hold goes back to the previous version and leaves open whether the current one
// failed, until Judge.
func (s *Versions) Hold() (Version, error) {
	return s.back(heldHere)
}

// Judge ends that: the version held failed, or is cleared.
func (s *Versions) Judge(failed bool) error {
	st := s.state()
	if failed {
		st.fail(st.Held)
	} else {
		st.Cleared = append(st.Cleared, st.Held)
	}
	st.Held = ""
	return s.save(stateFile{versionsState: st})
}

// Held is the version that Judge is still to decide on.
func (s *Versions) Held() (Version, bool) {
	v, err := ParseVersion(s.state().Held)
	return v, err == nil
}

// Cleared is how often v hung here as the version before it did.
func (s *Versions) Cleared(v Version) (times int) {
	for _, c := range s.state().Cleared {
		if c == v.String() {
			times++
		}
	}
	return times
}

func (st *versionsState) fail(v string) {
	if !slices.Contains(st.Failed, v) {
		st.Failed = append(st.Failed, v)
	}
}

// mark is what a going back remembers of the version it leaves.
type mark func(st *versionsState, left string)

func failedHere(st *versionsState, left string) { st.fail(left) }
func heldHere(st *versionsState, left string)   { st.Held = left }

// left is what is remembered after a going back from cur.
func (st versionsState) left(as mark, cur string) versionsState {
	as(&st, cur)
	st.Previous = ""
	return st
}

func (st versionsState) equal(o versionsState) bool {
	return st.Previous == o.Previous && st.Held == o.Held && slices.Equal(st.Failed, o.Failed) && slices.Equal(st.Cleared, o.Cleared)
}

func (s *Versions) back(as mark) (Version, error) {
	st := s.state()
	prev, err := ParseVersion(st.Previous)
	if st.Previous == "" || err != nil || !s.Has(prev) {
		return Version{}, ErrNoVersion
	}
	if cur, err := s.Current(); err == nil {
		st = st.left(as, cur.String())
	}
	st.Previous = ""
	return prev, s.point(prev, st)
}

// Failed lists the versions that rolled back here.
func (s *Versions) Failed() []Version {
	var out []Version
	for _, f := range s.state().Failed {
		if v, err := ParseVersion(f); err == nil {
			out = append(out, v)
		}
	}
	return out
}

// Prune removes every stored version except the current and the previous
// one, and leftovers of unfinished copies.
func (s *Versions) Prune() error {
	keep := map[string]bool{s.state().Previous: true}
	if cur, err := s.Current(); err == nil {
		keep[cur.String()] = true
	}
	entries, err := os.ReadDir(s.root())
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !keep[e.Name()] {
			if err := os.RemoveAll(filepath.Join(s.root(), e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Versions) file() stateFile {
	var f stateFile
	if raw, err := os.ReadFile(filepath.Join(s.dir, "update-state.json")); err == nil {
		_ = json.Unmarshal(raw, &f)
	}
	return f
}

// state is what is remembered beside the version that runs.
func (s *Versions) state() versionsState {
	f := s.file()
	if f.Next != nil {
		if cur, err := s.Current(); err == nil && cur.String() == f.Next.Version {
			return f.Next.versionsState
		}
	}
	return f.versionsState
}

func (s *Versions) setCurrent(v Version) error {
	return s.write(filepath.Join(s.dir, "current"), []byte(v.String()+"\n"))
}

func (s *Versions) save(f stateFile) error {
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	path := filepath.Join(s.dir, "update-state.json")
	if was, err := os.ReadFile(path); err == nil && bytes.Equal(was, raw) { //nolint:gosec // the updater's own file
		return nil // a going back that is tried twice a minute must not wear out an SD card
	}
	return s.write(path, raw)
}

// writeAtomic replaces a file by renaming a complete temporary copy over it. The
// copy is on the disk before that, and the renames of two calls get there in their
// order: a power cut leaves the old file or the new one, and never only the later
// call's. The rename is the last step that can fail.
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := writeSynced(tmp, data); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	syncDir(dir)
	return nil
}

func writeSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // a file of the updater's private store
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Sync(), f.Close())
}

// syncDir makes a rename in dir durable where the platform can. On Windows the Sync of
// a directory fails, which is ignored: there the rename is as durable as NTFS makes it.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil { //nolint:gosec // the updater's own directory
		_ = errors.Join(d.Sync(), d.Close())
	}
}
