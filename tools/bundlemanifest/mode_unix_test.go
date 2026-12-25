//go:build unix

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Archives and packages take the staged files with their modes, so the
// build machine's umask must not show in them.
func TestStagedModesDoNotDependOnTheUmask(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o077))
	const platform = "linux_arm64"
	root := tree(t, platform)
	put(t, root, "build/extra/"+platform+"/executable/camhive-detect")
	put(t, root, "build/extra/"+platform+"/data/model.param")
	for _, n := range []string{"hive", "hive-updater"} {
		if err := hook(t, root, platform, n); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(root, "build", "bundle", platform, "files")
	for _, n := range names(t, dir) {
		want := os.FileMode(0o644)
		if n == "mediamtx" || n == "camhive-detect" {
			want = 0o755
		}
		if st, err := os.Stat(filepath.Join(dir, n)); err != nil || st.Mode().Perm() != want {
			t.Errorf("%s: %v, %v; want %v", n, st.Mode(), err, want)
		}
	}
}
