//go:build !linux

package confine

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/camhive/hive/internal/detect"
)

// Box is for Linux only so far (docs/dev/known-gaps.md).
type Box struct{}

// New fails.
func New(string, string, []string, *slog.Logger) (*Box, error) {
	return nil, fmt.Errorf("confine: %w", errors.ErrUnsupported)
}

// CopyTo changes nothing.
func (*Box) CopyTo(string) {}

// Configure changes nothing.
func (*Box) Configure(cfg detect.Config) (detect.Config, error) { return cfg, nil }

// RemoveCopies has nothing to remove.
func RemoveCopies() error { return nil }

// CreateUser has no user to make.
func CreateUser() error { return nil }
