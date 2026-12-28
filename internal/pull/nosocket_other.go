//go:build !windows

package pull

import "syscall"

// noSocketErrors are the Hive's own lack of files, buffers or ports.
var noSocketErrors = []error{syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.EADDRNOTAVAIL}
