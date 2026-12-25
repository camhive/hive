//go:build !linux

package video

import "context"

// endLeftovers ends nothing: only Linux's /proc proves here that a process is
// a leftover engine. The start then says which port is taken.
func (m *MediaMTX) endLeftovers(context.Context, string) error { return nil }
