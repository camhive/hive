//go:build linux

package confine

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// `sudo hive install` may have the PATH of whoever called it: what runs as
// root comes from the system's own directories.
func TestToolsAreNotLookedForInPATH(t *testing.T) {
	theirs := t.TempDir()
	ran := filepath.Join(theirs, "ran")
	for _, name := range []string{"true", "camhive-no-such-tool"} {
		if err := os.WriteFile(filepath.Join(theirs, name), []byte("#!/bin/sh\necho \"$0\" >> "+ran+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", theirs+":"+os.Getenv("PATH"))
	if err := runTool("true"); err != nil {
		t.Errorf("the system's: %v", err)
	}
	if err := runTool("camhive-no-such-tool"); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("one that only PATH has: %v", err)
	}
	if raw, err := os.ReadFile(ran); err == nil {
		t.Errorf("ran %s", raw)
	}
}
