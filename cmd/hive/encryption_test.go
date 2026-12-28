package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/archivekey"
	"github.com/camhive/hive/internal/export"
	"github.com/camhive/hive/internal/hiveconfig"
	"github.com/camhive/hive/internal/store"
)

// An encrypted archive records 2-minute segments at most, so little footage
// waits in clear (ADR-0019 §2); without encryption the configured length holds.
func TestEncryptedStreamsRecordShortSegments(t *testing.T) {
	cases := []struct {
		configured int
		state      archivekey.State
		want       int
	}{
		{10, archivekey.Off, 10},
		{10, archivekey.Locked, 2},
		{10, archivekey.Unlocked, 2},
		{1, archivekey.Locked, 1},
	}
	for _, c := range cases {
		if got := segmentMinutes(c.configured, c.state); got != c.want {
			t.Errorf("%d minutes, %s: %d, want %d", c.configured, c.state, got, c.want)
		}
	}
}

func init() { archivekey.WorkFactor = 10 } // fast scrypt in tests

const testPassphrase = "correct horse battery"

type fakeSegmentLength struct{ got []time.Duration }

func (f *fakeSegmentLength) SetSegmentDuration(_ context.Context, d time.Duration) error {
	f.got = append(f.got, d)
	return nil
}

// Switching encryption on shortens the running engine's segments at once;
// a refused switch changes nothing; without an engine it still switches.
func TestEnablingEncryptionShortensTheEnginesSegments(t *testing.T) {
	eng := &fakeSegmentLength{}
	k := keyWithEngine{Vault: archivekey.New(t.TempDir()), eng: eng, log: slog.New(slog.DiscardHandler)}
	if err := k.Enable("short"); err == nil || len(eng.got) != 0 {
		t.Fatalf("weak passphrase: %v, engine told %v", err, eng.got)
	}
	if err := k.Enable(testPassphrase); err != nil || len(eng.got) != 1 || eng.got[0] != archivekey.SegmentDuration {
		t.Fatalf("enable: %v, engine told %v", err, eng.got)
	}
	noEngine := keyWithEngine{Vault: archivekey.New(t.TempDir()), log: slog.New(slog.DiscardHandler)}
	if err := noEngine.Enable(testPassphrase); err != nil {
		t.Fatal(err)
	}
}

func TestTheArchiveKeyOpensLockedAfterARestart(t *testing.T) {
	paths := hiveconfig.Paths{Data: t.TempDir()}
	log := slog.New(slog.DiscardHandler)
	if v := openArchiveKey(paths, log); v.State() != archivekey.Off {
		t.Fatalf("fresh hive: %s", v.State())
	} else if err := v.Enable(testPassphrase); err != nil {
		t.Fatal(err)
	}
	if v := openArchiveKey(paths, log); v.State() != archivekey.Locked {
		t.Fatalf("after a restart: %s", v.State())
	}
}

// The sealing passes seal closed segments while encryption is on (the second
// that finds one unchanged), and nothing while it is off.
func TestASealingPassRunsOnlyWhileEncryptionIsOn(t *testing.T) {
	ctx := context.Background()
	root, log := t.TempDir(), slog.New(slog.DiscardHandler)
	dir := filepath.Join(root, "cam_1", "main")
	_ = os.MkdirAll(dir, 0o750)
	for _, name := range []string{"2026-11-16_08-00-00-000000_Z.mp4", "2026-11-16_08-02-00-000000_Z.mp4"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("footage"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	newest := filepath.Join(dir, "2026-11-16_08-02-00-000000_Z.mp4")
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	vault := archivekey.New(t.TempDir())
	now := time.Now()
	idx := archive.NewIndex(st, archive.WithOpener(vault.OpenSegment), archive.WithClock(func() time.Time { return now }))
	exports := export.NewManager(t.TempDir(), nil, st.Exports(), export.WithVault(vault))

	passes := func() {
		for range 2 {
			sealOnce(ctx, vault, idx, root, exports, func(error) {}, log)
			record(t, newest)
			now = now.Add(sealEvery)
		}
	}
	passes()
	if sealed := countSealedIn(t, dir); sealed != 0 {
		t.Fatalf("sealed %d with encryption off", sealed)
	}
	if err := vault.Enable(testPassphrase); err != nil {
		t.Fatal(err)
	}
	passes()
	if sealed := countSealedIn(t, dir); sealed != 1 {
		t.Fatalf("sealed %d, want the closed one (the newest is being written)", sealed)
	}
}

// #250: a hive that stops in the middle of a pass reported its own stop as two
// errors, and as failed writes to the disk's health. A disk that fails while
// nothing stops is still reported.
func TestAHiveThatStopsReportsNoSealingFailure(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "cam_1", "main")
	_ = os.MkdirAll(dir, 0o750)
	for _, name := range []string{"2026-11-16_08-00-00-000000_Z.mp4", "2026-11-16_08-02-00-000000_Z.mp4"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("footage"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	newest := filepath.Join(dir, "2026-11-16_08-02-00-000000_Z.mp4")
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	vault := archivekey.New(t.TempDir())
	if err := vault.Enable(testPassphrase); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	idx := archive.NewIndex(st, archive.WithOpener(vault.OpenSegment), archive.WithClock(func() time.Time { return now }))
	exports := export.NewManager(t.TempDir(), nil, st.Exports(), export.WithVault(vault))
	_ = st.Close() // as a stop leaves it, and every pass now fails
	pass := func(ctx context.Context) (failures int, logged string) {
		var log bytes.Buffer
		sealOnce(ctx, vault, idx, root, exports, func(error) { failures++ }, slog.New(slog.NewTextHandler(&log, nil)))
		return failures, log.String()
	}

	pass(context.Background()) // the first look at the segments
	record(t, newest)
	now = now.Add(sealEvery)
	if failures, logged := pass(context.Background()); failures != 2 || logged == "" { // segments and exports
		t.Fatalf("a pass that fails while the hive runs: %d failures, log %q", failures, logged)
	}
	stopped, stop := context.WithCancel(context.Background())
	stop()
	if failures, logged := pass(stopped); failures != 0 || logged != "" {
		t.Fatalf("a stop reported %d failures and logged %q", failures, logged)
	}
}

// record writes on in a segment, as the engine does in the newest one.
func record(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("footage"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func countSealedIn(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if archive.IsSealed(e.Name()) {
			n++
		}
	}
	return n
}

// #147: the owner's automatic-lock settings survive a restart.
func TestTheAutomaticLockStartsWithTheStoredSettings(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hive.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	log := slog.New(slog.DiscardHandler)
	vault := archivekey.New(t.TempDir())
	if s := openAutolock(ctx, st, vault, log).Settings(); s != (archivekey.AutolockSettings{}) {
		t.Fatalf("fresh hive: %+v", s)
	}
	want := store.AutolockSettings{After: 24 * time.Hour, Away: 10 * time.Minute}
	if err := st.Autolock().Set(ctx, want); err != nil {
		t.Fatal(err)
	}
	if s := openAutolock(ctx, st, vault, log).Settings(); s != archivekey.AutolockSettings(want) {
		t.Fatalf("after a restart: %+v, want %+v", s, want)
	} // A value no choice names (written by hand, or by a newer version rolled
	// back) is ignored: the app could not show it.
	if err := st.Autolock().Set(ctx, store.AutolockSettings{After: 2 * time.Hour, Away: 10 * time.Minute}); err != nil {
		t.Fatal(err)
	}
	if s := openAutolock(ctx, st, vault, log).Settings(); s != (archivekey.AutolockSettings{}) {
		t.Fatalf("unknown stored value: %+v, want both off", s)
	}
}
