package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
)

// member is one entry of a release archive.
type member struct {
	name    string // as archived, with forward slashes (eachMember)
	size    int64  // as declared
	regular bool
	dir     bool
	body    io.Reader
}

func (m member) base() string { return path.Base(m.name) }

// unpack writes the files of the bundle in a tar.gz or zip archive for goos
// into dst, by base name only: those its manifest lists, or the known ones
// when it has none. Every other file is dropped.
func unpack(data []byte, goos, dst string) error {
	raw, err := findManifest(data)
	if err != nil {
		return err
	}
	files := unlisted(goos)
	if raw != nil {
		if files, err = parseManifest(goos, raw); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dst, 0o750); err != nil {
		return err
	}
	u := unpacking{dst: dst, strict: raw != nil, want: map[string]BundleFile{}, done: map[string]bool{}}
	for _, f := range files {
		u.want[f.Name] = f
	}
	if err := eachMember(data, u.take); err != nil {
		return err
	}
	for _, f := range files {
		if !u.done[f.Name] {
			return fmt.Errorf("%w: it lacks %s", ErrBundle, f.Name)
		}
	}
	if raw == nil {
		return nil
	}
	_, err = placeManifest(dst, raw)
	return err
}

// CheckBundle takes a release archive for platform (linux_arm64) apart as
// that hive's updater will, and keeps nothing: what it accepts installs.
func CheckBundle(data []byte, platform string) error {
	dir, err := os.MkdirTemp("", "camhive-bundle-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	goos, _, _ := strings.Cut(platform, "_")
	return unpack(data, goos, dir)
}

// findManifest is the content of the archive's manifest, nil when nothing
// in it has that name. A link or a directory of that name counts: the
// archive then has a manifest, and what follows refuses it.
func findManifest(data []byte) ([]byte, error) {
	var raw []byte
	err := eachMember(data, func(m member) error {
		if m.base() != ManifestName {
			return nil
		}
		if raw != nil {
			return fmt.Errorf("%w: the archive holds %s twice", ErrBundle, ManifestName)
		}
		var err error
		raw, err = io.ReadAll(io.LimitReader(m.body, maxManifest+1)) // never nil without an error; parseManifest judges it
		return err
	})
	return raw, err
}

// unpacking is one pass over an archive.
type unpacking struct {
	dst    string
	strict bool // the archive has a manifest: refuse what no release contains
	want   map[string]BundleFile
	done   map[string]bool
}

func (u *unpacking) take(m member) error {
	if u.strict {
		if err := m.check(); err != nil {
			return err
		}
	}
	f, ok := u.want[m.base()]
	if !ok || !m.regular {
		return nil
	}
	if u.done[f.Name] {
		if u.strict {
			return fmt.Errorf("%w: the archive holds %s twice", ErrBundle, f.Name)
		}
		return nil // the first one counts, as in every updater before
	}
	u.done[f.Name] = true
	_, err := Place(u.dst, f, m.body)
	return err
}

// check refuses links, devices and paths that leave the archive's own
// directory: nothing of them would be written, but no release has them.
func (m member) check() error {
	if m.dir {
		return nil
	}
	if !m.regular {
		return fmt.Errorf("%w: %.100q in the archive is not a regular file", ErrBundle, m.name)
	}
	if !fs.ValidPath(strings.TrimPrefix(m.name, "./")) {
		return fmt.Errorf("%w: the archive holds the path %.100q", ErrBundle, m.name)
	}
	return nil
}

// eachMember calls visit for every entry of a tar.gz or zip archive, as
// long as they stay under MaxBundle together: the sizes are the declared
// ones, read before the content, and both formats fail one that is wrong.
func eachMember(data []byte, visitOne func(member) error) error {
	left := int64(MaxBundle)
	visit := func(m member) error {
		if left -= m.size; left < 0 {
			return fmt.Errorf("%w: larger than %d bytes unpacked", ErrBundle, int64(MaxBundle))
		}
		m.name = strings.ReplaceAll(m.name, `\`, "/") // as Windows reads it, on every system
		return visitOne(m)
	}
	if bytes.HasPrefix(data, []byte("PK")) {
		return eachZipped(data, visit)
	}
	return eachTarred(data, visit)
}

func eachTarred(data []byte, visit func(member) error) error {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		// By type: the mode of a hard link says it is a regular file.
		m := member{name: h.Name, size: h.Size, regular: h.Typeflag == tar.TypeReg, dir: h.Typeflag == tar.TypeDir, body: tr}
		if err := visit(m); err != nil {
			return err
		}
	}
}

func eachZipped(data []byte, visit func(member) error) error {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	for _, f := range zr.File {
		if err := visitZipped(f, visit); err != nil {
			return err
		}
	}
	return nil
}

func visitZipped(f *zip.File, visit func(member) error) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	mode := f.Mode()
	size := int64(min(f.UncompressedSize64, MaxBundle+1)) //nolint:gosec // bounded by min
	return visit(member{name: f.Name, size: size, regular: mode.IsRegular(), dir: mode.IsDir(), body: rc})
}
