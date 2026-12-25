package confine

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

// CreateUser makes the dedicated user for `hive install`, unless there is one.
// It fails when that one is not for the sidecar alone.
func CreateUser() error { return system.create(runTool) }

// runTool runs a program of the system's, never one from PATH: that may be the
// PATH of whoever called sudo.
func runTool(name string, args ...string) error {
	tool, err := findTool(name)
	if err != nil {
		return err
	}
	cmd := exec.Command(tool, args...) //nolint:gosec,noctx // userAdd
	cmd.Env = []string{"PATH=" + strings.Join(systemDirs, ":")}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", tool, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func findTool(name string) (string, error) {
	for _, dir := range systemDirs {
		if tool, err := exec.LookPath(filepath.Join(dir, name)); err == nil { // a path: PATH is not looked at
			return tool, nil
		}
	}
	return "", fmt.Errorf("%s in %s: %w", name, strings.Join(systemDirs, ", "), exec.ErrNotFound)
}
