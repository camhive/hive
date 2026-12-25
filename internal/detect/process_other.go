//go:build !linux

package detect

import (
	"errors"
	"fmt"
	"runtime"
)

// newSpawner: the sidecar is confined on Linux only so far, and it does not
// run unconfined (docs/dev/known-gaps.md).
func newSpawner(Config) (spawner, error) {
	return nil, fmt.Errorf("detect: no object detector on %s: %w", runtime.GOOS, errors.ErrUnsupported)
}
