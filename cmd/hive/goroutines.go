package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
)

// What a hive was doing when it was ended because it stood still (#283,
// ADR-0018, amendment 2026-12-27, point 5): the runtime writes every goroutine
// into goroutinesNow when hive-updater sends SIGQUIT, and when the hive crashes.
// The next start keeps it as goroutinesLast. The names have no ".log", so the
// diagnostic bundle does not take them along.
const (
	goroutinesNow  = "goroutines.txt"
	goroutinesLast = "goroutines.last.txt"
)

// keepGoroutines puts aside what the hive before this one left in the log
// directory and has the runtime write this one's there. The service log gets it
// in any case, so nothing here stops a start.
func keepGoroutines(logs string, log *slog.Logger) {
	now, last := filepath.Join(logs, goroutinesNow), filepath.Join(logs, goroutinesLast)
	if st, err := os.Stat(now); err == nil && st.Size() > 0 {
		if err := os.Rename(now, last); err != nil {
			log.Warn("what the last hive was doing", "err", err)
		} else {
			log.Warn("the last hive crashed, or was ended because it stood still; what it was doing is in this file", "file", last, "at", st.ModTime().UTC())
		}
	}
	f, err := os.OpenFile(now, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) //nolint:gosec // our log directory
	if err != nil {
		log.Warn("a crash of this hive will be in the service log only", "err", err)
		return
	}
	defer func() { _ = f.Close() }() // the runtime has its own
	if err := debug.SetCrashOutput(f, debug.CrashOptions{}); err != nil {
		log.Warn("a crash of this hive will be in the service log only", "err", err)
	}
}
