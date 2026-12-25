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
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// ManifestName is the bundle manifest (ADR-0025, decision 2): the file of a
// release archive that lists every other one with its role and SHA-256. The
// signed target covers the whole archive, so it needs no signature.
const ManifestName = "bundle.json"

// Limits of what a bundle may hold.
const (
	MaxBundle    = 1 << 30 // bytes unpacked, all files together
	maxManifest  = 64 << 10
	maxFiles     = 100
	maxNameBytes = 100
)

// ErrBundle means a bundle is not what its manifest says, or its manifest
// or archive holds something the updater does not accept.
var ErrBundle = errors.New("update: bundle refused")

// Role is what a bundle file is for: it decides the file's mode.
type Role string

// The roles. An updater refuses a role it does not know, so a release that
// needs a new one raises min_updater.
const (
	Executable Role = "executable"
	Data       Role = "data" // models, licences: never the execute bit
)

// Mode is the mode of a file with this role.
func (r Role) Mode() os.FileMode {
	if r == Executable {
		return 0o755
	}
	return 0o644
}

// BundleFile is one file of a bundle, as its manifest lists it.
type BundleFile struct {
	Name   string `json:"name"` // a plain file name, never a path
	Role   Role   `json:"role"`
	SHA256 string `json:"sha256"` // lower-case hex
}

type bundleManifest struct {
	Files []BundleFile `json:"files"`
}

// KnownFiles are the executables every bundle for goos has (ADR-0018 §1),
// the hive first. A bundle without a manifest is these three.
func KnownFiles(goos string) []string {
	ext := ""
	if goos == "windows" {
		ext = ".exe"
	}
	return []string{"hive" + ext, "mediamtx" + ext, "hive-updater" + ext}
}

// BundleFiles are KnownFiles of this machine.
var BundleFiles = KnownFiles(runtime.GOOS)

// NewManifest is the content of ManifestName for these files of a bundle
// for goos; it writes nothing an updater would refuse.
func NewManifest(goos string, files []BundleFile) ([]byte, error) {
	raw, err := json.MarshalIndent(bundleManifest{Files: files}, "", "  ")
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')
	_, err = parseManifest(goos, raw)
	return raw, err
}

// parseManifest reads a manifest for goos: afterwards every name is a plain
// file name of its own, every role is known, and the known files are listed
// as executables. Unknown fields are ignored: this updater stays on a hive
// while releases go on.
func parseManifest(goos string, raw []byte) ([]BundleFile, error) {
	if len(raw) > maxManifest {
		return nil, fmt.Errorf("%w: %s is larger than %d bytes", ErrBundle, ManifestName, maxManifest)
	}
	var m bundleManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrBundle, ManifestName, err)
	}
	if len(m.Files) > maxFiles {
		return nil, fmt.Errorf("%w: %s lists more than %d files", ErrBundle, ManifestName, maxFiles)
	}
	// Names are compared without case: Windows would write both to one file.
	seen := map[string]bool{strings.ToLower(ManifestName): true, strings.ToLower(manifest): true}
	for _, f := range m.Files {
		if err := f.check(); err != nil {
			return nil, err
		}
		if lower := strings.ToLower(f.Name); seen[lower] {
			return nil, fmt.Errorf("%w: %s lists %s twice, or a name the updater uses", ErrBundle, ManifestName, f.Name)
		} else {
			seen[lower] = true
		}
	}
	for _, n := range KnownFiles(goos) {
		if !slices.ContainsFunc(m.Files, func(f BundleFile) bool { return f.Name == n && f.Role == Executable }) {
			return nil, fmt.Errorf("%w: %s does not list %s as an executable", ErrBundle, ManifestName, n)
		}
	}
	return m.Files, nil
}

// plainName is what a bundle file may be called: no separator, no drive or
// stream, not hidden, no trailing dot. deviceName is what Windows opens as a
// device, whatever follows the first dot. Both hold on every system: the
// release is checked on Linux for the hives of all.
var (
	plainName  = regexp.MustCompile(`^[A-Za-z0-9_]([A-Za-z0-9._+-]*[A-Za-z0-9_+-])?$`)
	deviceName = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])(\.|$)`)
	hexSHA256  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func (f BundleFile) check() error {
	switch {
	case len(f.Name) > maxNameBytes || !plainName.MatchString(f.Name) || deviceName.MatchString(f.Name):
		return fmt.Errorf("%w: %s lists %.100q, not a plain file name", ErrBundle, ManifestName, f.Name)
	case f.Role != Executable && f.Role != Data:
		return fmt.Errorf("%w: %s has the unknown role %.100q", ErrBundle, f.Name, f.Role)
	case !hexSHA256.MatchString(f.SHA256):
		return fmt.Errorf("%w: %s has no SHA-256", ErrBundle, f.Name)
	}
	return nil
}

// bundleIn is what the bundle in dir consists of, and its manifest as
// written. Without a manifest (nil) it is the known files, unchecked.
func bundleIn(dir string) ([]BundleFile, []byte, error) {
	raw, err := os.ReadFile(filepath.Join(dir, ManifestName)) //nolint:gosec // a directory of the updater or of the package
	if errors.Is(err, os.ErrNotExist) {
		return unlisted(runtime.GOOS), nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	files, err := parseManifest(runtime.GOOS, raw)
	return files, raw, err
}

// Files lists what the installed version in dir consists of, as its
// bundle.json does: names in dir, roles and checksums. dir is where the hive
// runs from: the executable's own directory. It is for whoever takes a file
// out of there (the detector client, ADR-0025 decision 7). Files checks no
// integrity: it trusts dir and reads nothing but the manifest, so the caller
// hashes each file while copying it and compares. The error
// is os.ErrNotExist where there is none: a release without the detector, a
// version installed by an updater that knows no manifest, a bare binary.
func Files(dir string) ([]BundleFile, error) {
	files, raw, err := bundleIn(dir)
	if err == nil && raw == nil {
		err = fmt.Errorf("update: %s has no %s: %w", dir, ManifestName, os.ErrNotExist)
	}
	if err != nil {
		return nil, err
	}
	return files, nil
}

// unlisted is what a bundle without a manifest consists of.
func unlisted(goos string) []BundleFile {
	out := make([]BundleFile, 0, 3)
	for _, n := range KnownFiles(goos) {
		out = append(out, BundleFile{Name: n, Role: Executable})
	}
	return out
}

// Place writes r as the new file f in dir, with the mode of its role
// whatever the umask, and returns its SHA-256; it fails when the manifest
// named another one.
func Place(dir string, f BundleFile, r io.Reader) (string, error) {
	mode := f.Role.Mode()
	out, err := os.OpenFile(filepath.Join(dir, f.Name), os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode) //nolint:gosec // a checked name; executables need their bit
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, h), r)
	if err = errors.Join(err, out.Chmod(mode)); err != nil {
		_ = out.Close()
		return "", err
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if f.SHA256 != "" && got != f.SHA256 {
		return "", fmt.Errorf("%w: %s has SHA-256 %s, its manifest says %s", ErrBundle, f.Name, got, f.SHA256)
	}
	return got, nil
}

// placeManifest writes the manifest beside the files it lists.
func placeManifest(dir string, raw []byte) (string, error) {
	return Place(dir, BundleFile{Name: ManifestName, Role: Data}, bytes.NewReader(raw))
}
