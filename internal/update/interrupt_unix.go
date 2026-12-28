//go:build !windows

package update

import (
	"os"
	"syscall"
)

func interrupt(p *os.Process) error { return p.Signal(syscall.SIGTERM) }

// askGoroutines has the Go runtime of p write what each goroutine does, and end
// p, whatever they do.
func askGoroutines(p *os.Process) error { return p.Signal(syscall.SIGQUIT) }
