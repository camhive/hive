package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/camhive/hive/internal/update"
)

// tree is a checkout as GoReleaser's hooks see it: the pinned engine
// fetched, the binaries of one platform built.
func tree(t *testing.T, platform string) string {
	t.Helper()
	root := t.TempDir()
	ext := ""
	if strings.HasPrefix(platform, "windows") {
		ext = ".exe"
	}
	for _, p := range []string{
		"LICENSE", "THIRD_PARTY_NOTICES.md", "README.md",
		"build/mediamtx/" + platform + "/mediamtx" + ext, "build/mediamtx/" + platform + "/LICENSE.mediamtx",
		"dist/hive" + ext, "dist/hive-updater" + ext,
	} {
		put(t, root, p)
	}
	return root
}

func put(t *testing.T, root, p string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(p))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("content of "+filepath.Base(p)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func hook(t *testing.T, root, platform, binary string) error {
	t.Helper()
	var errb bytes.Buffer
	if code := run([]string{"-root", root, "-platform", platform, filepath.Join(root, "dist", binary)}, &errb); code != 0 {
		return errors.New(errb.String())
	}
	return nil
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// #204: once both binaries are built, build/bundle/<platform>/files holds
// everything else of the archive and the manifest of all of it. An updater
// installs the result: here through the package's way, the files side by side.
func TestTheLastBinaryBuiltCompletesABundleAnUpdaterInstalls(t *testing.T) {
	platform := update.Platform()
	root := tree(t, platform)
	put(t, root, "build/extra/"+platform+"/executable/camhive-detect")
	put(t, root, "build/extra/"+platform+"/data/model.param")
	bin := update.BundleFiles // hive, mediamtx, hive-updater
	files := filepath.Join(root, "build", "bundle", platform, "files")

	if err := hook(t, root, platform, bin[2]); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(files); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a manifest without the hive: %v", err)
	}
	if err := hook(t, root, platform, bin[0]); err != nil {
		t.Fatal(err)
	}
	want := []string{"LICENSE", "LICENSE.mediamtx", "README.md", "THIRD_PARTY_NOTICES.md", "bundle.json", "camhive-detect", bin[1], "model.param"}
	slices.Sort(want)
	if got := names(t, files); !slices.Equal(got, want) {
		t.Fatalf("staged %v, want %v", got, want)
	}

	for _, n := range []string{bin[0], bin[2]} { // GoReleaser puts them beside the staged files
		if err := os.Rename(filepath.Join(root, "dist", n), filepath.Join(files, n)); err != nil {
			t.Fatal(err)
		}
	}
	v, _ := update.ParseVersion("0.1.13")
	vs := update.OpenVersions(t.TempDir())
	if err := vs.Seed(v, files); err != nil {
		t.Fatal(err)
	}
	listed, err := update.Files(filepath.Dir(vs.File(v, bin[0])))
	if err != nil {
		t.Fatal(err)
	}
	executables := []string{}
	for _, f := range listed {
		if f.Role == update.Executable {
			executables = append(executables, f.Name)
		}
	}
	slices.Sort(executables)
	wantExec := append([]string{"camhive-detect"}, bin...)
	slices.Sort(wantExec)
	if len(listed) != 9 || !slices.Equal(executables, wantExec) {
		t.Fatalf("listed %+v", listed)
	}
}

// GoReleaser runs the hooks of a platform's builds side by side.
func TestHooksRunningSideBySideCompleteItOnce(t *testing.T) {
	const platform = "linux_amd64"
	for range 20 {
		root := tree(t, platform)
		errs := make(chan error, 2)
		for _, n := range []string{"hive", "hive-updater"} {
			go func() { errs <- hook(t, root, platform, n) }()
		}
		for range 2 {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
		if got := names(t, filepath.Join(root, "build", "bundle", platform, "files")); !slices.Contains(got, "bundle.json") {
			t.Fatalf("staged %v", got)
		}
	}
}

func TestAWindowsBundleIsWrittenOnAnySystem(t *testing.T) {
	root := tree(t, "windows_amd64")
	for _, n := range []string{"hive.exe", "hive-updater.exe"} {
		if err := hook(t, root, "windows_amd64", n); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(root, "build", "bundle", "windows_amd64", "files", "bundle.json"))
	if err != nil || !strings.Contains(string(raw), `"mediamtx.exe"`) {
		t.Fatalf("%s, %v", raw, err)
	}
}

// A release stops when a file would be left out or refused by the updater.
func TestABundleThatWouldNotInstallStopsTheRelease(t *testing.T) {
	const platform = "linux_arm64"
	for name, spoil := range map[string]func(t *testing.T, root string){
		"no engine": func(t *testing.T, root string) {
			_ = os.Remove(filepath.Join(root, "build/mediamtx", platform, "mediamtx"))
		},
		"no licence":              func(t *testing.T, root string) { _ = os.Remove(filepath.Join(root, "LICENSE")) },
		"an extra without a role": func(t *testing.T, root string) { put(t, root, "build/extra/"+platform+"/camhive-detect") },
		"an extra with a bad name": func(t *testing.T, root string) {
			put(t, root, "build/extra/"+platform+"/data/a model")
		},
		"an extra directory": func(t *testing.T, root string) { put(t, root, "build/extra/"+platform+"/data/models/a") },
		"an extra that is a link": func(t *testing.T, root string) {
			put(t, root, "build/extra/"+platform+"/data/a")
			if err := os.Symlink("a", filepath.Join(root, "build/extra", platform, "data/b")); err != nil {
				t.Skip(err)
			}
		},
		"an extra under a name taken": func(t *testing.T, root string) { put(t, root, "build/extra/"+platform+"/data/LICENSE") },
		"an extra hive":               func(t *testing.T, root string) { put(t, root, "build/extra/"+platform+"/executable/hive") },
	} {
		t.Run(name, func(t *testing.T) {
			root := tree(t, platform)
			spoil(t, root)
			if err := hook(t, root, platform, "hive"); err != nil {
				t.Fatal(err)
			}
			if err := hook(t, root, platform, "hive-updater"); err == nil {
				t.Fatalf("staged %v", names(t, filepath.Join(root, "build", "bundle", platform, "files")))
			}
		})
	}
	if code := run([]string{"-platform", platform}, &bytes.Buffer{}); code != 2 {
		t.Fatalf("no binary named: exit %d", code)
	}
	if err := hook(t, t.TempDir(), platform, "hive"); err == nil {
		t.Fatal("a binary that is not there")
	}
}
