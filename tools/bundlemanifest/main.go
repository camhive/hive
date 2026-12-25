// Command bundlemanifest completes a release bundle with its manifest
// (bundle.json, ADR-0025 decision 2, #204). GoReleaser runs it after each
// binary it builds (.goreleaser.yaml):
//
//	bundlemanifest -platform linux_arm64 dist/hive_linux_arm64/hive
//
// The run that finds both hive and hive-updater of the platform built puts
// every other file of the bundle into build/bundle/<platform>/files, with
// the manifest of all of them; archives and packages take that directory
// as it is. What goes in:
//
//	LICENSE, THIRD_PARTY_NOTICES.md, README.md   data
//	build/mediamtx/<platform>/                   the engine and its licence
//	build/extra/<platform>/executable/           more executables
//	build/extra/<platform>/data/                 more data files
//
// build/bundle must be empty when a release starts. It fails the release
// when an updater would refuse the bundle.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/camhive/hive/internal/update"
)

func main() { os.Exit(run(os.Args[1:], os.Stderr)) }

func run(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("bundlemanifest", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "the checkout GoReleaser runs in")
	platform := fs.String("platform", "", "<os>_<arch> the binary was built for")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *platform == "" || fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: bundlemanifest [-root DIR] -platform <os>_<arch> BINARY")
		return 2
	}
	b := bundle{root: *root, platform: *platform}
	if err := b.built(fs.Arg(0)); err != nil {
		fmt.Fprintf(stderr, "bundlemanifest: %s: %v\n", *platform, err)
		return 1
	}
	return 0
}

type bundle struct{ root, platform string }

func (b bundle) goos() string { goos, _, _ := strings.Cut(b.platform, "_"); return goos }

func (b bundle) dir(elem ...string) string {
	return filepath.Join(append([]string{b.root, "build", "bundle", b.platform}, elem...)...)
}

// built records a binary and completes the bundle when it was the last.
// GoReleaser runs the hooks of a platform side by side: each records its
// own before it looks for the other's, so the later one sees both, and the
// claim lets one of two that do go on.
func (b bundle) built(binary string) error {
	if err := b.record(binary); err != nil {
		return err
	}
	known := update.KnownFiles(b.goos())
	files, err := b.recorded(known[0], known[2])
	if errors.Is(err, fs.ErrNotExist) {
		return nil // the other binary's hook completes the bundle
	}
	if err != nil {
		return err
	}
	if err := os.Mkdir(b.dir("claimed"), 0o750); errors.Is(err, fs.ErrExist) {
		return nil
	} else if err != nil {
		return err
	}
	return b.complete(files, known[1])
}

// record notes a binary's checksum, whole or not at all.
func (b bundle) record(binary string) error {
	sum, err := sha256Of(binary)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(b.dir("built"), 0o750); err != nil {
		return err
	}
	note := b.dir("built", filepath.Base(binary))
	if err := os.WriteFile(note+".tmp", []byte(sum), 0o600); err != nil {
		return err
	}
	return os.Rename(note+".tmp", note)
}

func (b bundle) recorded(names ...string) ([]update.BundleFile, error) {
	var out []update.BundleFile
	for _, n := range names {
		sum, err := os.ReadFile(b.dir("built", n))
		if err != nil {
			return nil, err
		}
		out = append(out, update.BundleFile{Name: n, Role: update.Executable, SHA256: string(sum)})
	}
	return out, nil
}

// source is a file on its way into the bundle.
type source struct {
	path string
	role update.Role
}

// complete stages the other files and writes the manifest of all.
func (b bundle) complete(files []update.BundleFile, engine string) error {
	sources, err := b.sources(engine)
	if err != nil {
		return err
	}
	if err := os.Mkdir(b.dir("files"), 0o750); err != nil {
		return err
	}
	for _, s := range sources {
		f, err := b.stage(s)
		if err != nil {
			return err
		}
		files = append(files, f)
	}
	raw, err := update.NewManifest(b.goos(), files)
	if err != nil {
		return err
	}
	_, err = update.Place(b.dir("files"), update.BundleFile{Name: update.ManifestName, Role: update.Data}, bytes.NewReader(raw))
	return err
}

func (b bundle) sources(engine string) ([]source, error) {
	var out []source
	for _, n := range []string{"LICENSE", "THIRD_PARTY_NOTICES.md", "README.md"} {
		out = append(out, source{filepath.Join(b.root, n), update.Data})
	}
	fetched := filepath.Join(b.root, "build", "mediamtx", b.platform)
	names, err := list(fetched)
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		role := update.Data
		if n == engine {
			role = update.Executable
		}
		out = append(out, source{filepath.Join(fetched, n), role})
	}
	extra, err := b.extra()
	return append(out, extra...), err
}

// extra are the files somebody put into build/extra for this platform; a
// file outside the roles' directories has none and stops the release.
func (b bundle) extra() ([]source, error) {
	dir := filepath.Join(b.root, "build", "extra", b.platform)
	roles, err := list(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []source
	for _, r := range roles {
		role := update.Role(r)
		if !slices.Contains([]update.Role{update.Executable, update.Data}, role) {
			return nil, fmt.Errorf("%s is neither %s/ nor %s/", filepath.Join(dir, r), update.Executable, update.Data)
		}
		names, err := list(filepath.Join(dir, r))
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			out = append(out, source{filepath.Join(dir, r, n), role})
		}
	}
	return out, nil
}

func list(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out, nil
}

// stage copies one file into the bundle with the mode an updater gives it.
func (b bundle) stage(s source) (update.BundleFile, error) {
	f := update.BundleFile{Name: filepath.Base(s.path), Role: s.role}
	st, err := os.Lstat(s.path)
	if err != nil {
		return f, err
	}
	if !st.Mode().IsRegular() {
		return f, fmt.Errorf("%s is not a regular file", s.path)
	}
	in, err := os.Open(s.path)
	if err != nil {
		return f, err
	}
	defer func() { _ = in.Close() }()
	f.SHA256, err = update.Place(b.dir("files"), f, in)
	return f, err
}

func sha256Of(p string) (string, error) {
	f, err := os.Open(p)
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
