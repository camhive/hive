package detect

import (
	"context"
	"errors"
	"time"
)

// KindDegraded is the kind of the Hive event for a paused detector; its data
// is a Degradation.
const KindDegraded = "analytics.degraded"

// Degradation says why detection paused.
type Degradation struct {
	// Reason is what the last of the failures was. user_refused, files_changed,
	// directory_refused, protocol_version and unconfined will not pass by
	// themselves, start_failed hardly will; the others (crash, timeout, memory,
	// bad_answers) may.
	Reason string `json:"reason"`
}

// Why a Hive that is root cannot start the sidecar as its dedicated user
// (package confine). The owner can put right all of them.
var (
	ErrNoUser           = errors.New("detect: there is no user camhive-detect")
	ErrUserRefused      = errors.New("detect: the user camhive-detect is not one for the sidecar alone")
	ErrFilesChanged     = errors.New("detect: a file of the sidecar is not the one of this version")
	ErrDirectoryRefused = errors.New("detect: the sidecar's directory is not root's alone")
)

// Condition records a lasting Hive event; an *events.Condition for
// KindDegraded does. Begin comes with every pause, so also while the
// Condition is open, and End with every sidecar that has run for ten minutes,
// also when it is not.
type Condition interface {
	Begin(ctx context.Context, at time.Time, data any)
	End(ctx context.Context, at time.Time)
}

// nobody is the Condition when none is asked for.
type nobody struct{}

// Begin does nothing.
func (nobody) Begin(context.Context, time.Time, any) {}

// End does nothing.
func (nobody) End(context.Context, time.Time) {}

// Reason names a failure of the sidecar for a Degradation.
func Reason(failure error) string {
	for _, r := range []struct {
		err  error
		name string
	}{
		{ErrUserRefused, "user_refused"},
		{ErrFilesChanged, "files_changed"},
		{ErrDirectoryRefused, "directory_refused"},
		{errProtocol, "protocol_version"},
		{errUnconfined, "unconfined"},
		{errNotStarted, "start_failed"}, // for any other reason
		{errDeadline, "timeout"},
		{errMemory, "memory"},
		{errMalformed, "bad_answers"},
	} {
		if errors.Is(failure, r.err) {
			return r.name
		}
	}
	return "crash"
}
