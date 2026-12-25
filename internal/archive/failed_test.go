package archive_test

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/camhive/hive/internal/archive"
)

// #155: a reconcile that cannot write the index is told to the disk's
// health watch, not only logged.
func TestAFailedReconcileIsReported(t *testing.T) {
	st := openStore(t)
	failed := make(chan error, 1)
	idx := archive.NewIndex(st, archive.WithFailed(func(err error) { failed <- err }))
	_ = st.Close() // every write now fails
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go idx.Run(ctx, t.TempDir(), time.Hour)
	select {
	case err := <-failed:
		if err == nil {
			t.Fatal("reported a nil error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the failed reconcile was not reported")
	}
}

// #250: a hive that stops in the middle of a reconcile counted its own stop
// as a failed write.
func TestAStoppedReconcileIsNoFailure(t *testing.T) {
	st := openStore(t)
	var log bytes.Buffer
	failures := 0
	idx := archive.NewIndex(st, archive.WithFailed(func(error) { failures++ }), archive.WithLogger(slog.New(slog.NewTextHandler(&log, nil))))
	stopped, stop := context.WithCancel(context.Background())
	stop()
	_ = st.Close()

	idx.Run(stopped, t.TempDir(), time.Hour) // one pass, then the end

	if failures != 0 || log.Len() != 0 {
		t.Fatalf("a stop reported %d failures and logged %q", failures, log.String())
	}
}
