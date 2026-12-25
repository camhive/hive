package store_test

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/store"
)

// contents is every file under dir with its digest.
func contents(t *testing.T, dir string) map[string][32]byte {
	t.Helper()
	out := map[string][32]byte{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		out[path] = sha256.Sum256(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// written is a hive's database, open, with one camera and one event.
func written(t *testing.T, dir string) (*store.Store, string) {
	t.Helper()
	path := filepath.Join(dir, "hive #%41.db") // a path that is not a URI as it stands
	s, err := store.Open(t.Context(), path, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	c := sample(t, "Gate")
	c.Credentials = camera.Credentials{Username: "admin", Password: "topsecret"}
	if err := s.Cameras().Put(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	note(t, s)
	return s, path
}

func note(t *testing.T, s *store.Store) {
	t.Helper()
	if _, err := s.Events().Append(t.Context(), store.Event{Kind: "motion", At: time.Unix(100, 0)}); err != nil {
		t.Fatal(err)
	}
}

// seen reads the database read-only: the events in it. The files must be
// the same, byte for byte, afterwards.
func seen(t *testing.T, path string) (events int, err error) {
	t.Helper()
	before := contents(t, filepath.Dir(path))
	err = store.ReadOnly(t.Context(), path, func(s *store.Store) error {
		cams, err := s.Cameras().List(t.Context())
		if err != nil {
			return err
		}
		if len(cams) != 1 || cams[0].Name != "Gate" || cams[0].Credentials.Password != "" {
			t.Errorf("cameras %+v", cams)
		}
		if err := s.Cameras().Delete(t.Context(), cams[0].ID); err == nil {
			t.Error("a read-only store deletes")
		}
		cams[0].Credentials.Password = "new"
		if err := s.Cameras().Put(t.Context(), cams[0]); !errors.Is(err, store.ErrReadOnly) {
			t.Errorf("a read-only store takes a password: %v", err)
		}
		cams[0].Credentials.Password = ""
		if err := s.Cameras().Put(t.Context(), cams[0]); err == nil {
			t.Error("a read-only store writes")
		}
		found, err := s.Events().Range(t.Context(), "", time.Unix(0, 0), time.Unix(1000, 0))
		events = len(found)
		return err
	})
	if after := contents(t, filepath.Dir(path)); !maps.Equal(before, after) {
		t.Errorf("the directory changed: %d files before, %d after", len(before), len(after))
	}
	return events, err
}

// hiveProcess is another process with the database open for writing: within
// one process SQLite shares the index, and the reader's own way to it would
// not be seen. more has it write one more event.
func hiveProcess(t *testing.T, dir string) (path string, more func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHiveProcess$", "-test.v") //nolint:gosec // this test binary
	cmd.Env = append(os.Environ(), "STORE_TEST_HIVE="+dir)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Wait() })
	lines := bufio.NewScanner(out)
	wrote := func() string {
		for lines.Scan() {
			if path, ok := strings.CutPrefix(lines.Text(), "wrote "); ok {
				return path
			}
		}
		t.Fatal("the hive process ended")
		return ""
	}
	return wrote(), func() { _, _ = fmt.Fprintln(in); wrote() }
}

func TestHiveProcess(t *testing.T) {
	dir := os.Getenv("STORE_TEST_HIVE")
	if dir == "" {
		t.Skip("the process that hiveProcess starts")
	}
	s, path := written(t, dir)
	fmt.Println("\nwrote " + path)
	for in := bufio.NewScanner(os.Stdin); in.Scan(); fmt.Println("wrote " + path) {
		note(t, s)
	}
}

func TestReadOnlyBesideARunningHive(t *testing.T) {
	path, more := hiveProcess(t, t.TempDir())
	for want := 1; want < 4; want++ { // it sees what the hive wrote since
		if got, err := seen(t, path); err != nil || got != want {
			t.Fatalf("%d events, %v, want %d", got, err, want)
		}
		more()
	}
}

func TestReadOnlyOfAStoppedHive(t *testing.T) {
	s, path := written(t, t.TempDir())
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := seen(t, path); err != nil || got != 1 {
		t.Fatalf("%d events, %v", got, err)
	}
}

// A hive that was killed leaves its log and its index behind: what they
// hold is read all the same. Without the index it cannot be, unless by
// writing one.
func TestReadOnlyOfAHiveThatWasKilled(t *testing.T) {
	_, running := written(t, t.TempDir())
	path := filepath.Join(t.TempDir(), "hive.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		raw, err := os.ReadFile(running + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+suffix, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := seen(t, path); err != nil || got != 1 {
		t.Fatalf("%d events, %v", got, err)
	}
	if err := os.Remove(path + "-shm"); err != nil {
		t.Fatal(err)
	}
	if _, err := seen(t, path); err == nil || !strings.Contains(err.Error(), "start the hive") {
		t.Fatalf("without the index: %v", err)
	}
}

func TestReadOnlyRefusesWhatIsNoHiveDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hive.db")
	never := func(*store.Store) error { t.Error("read"); return nil }
	if err := store.ReadOnly(t.Context(), path, never); !os.IsNotExist(err) {
		t.Errorf("no file: %v", err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.ReadOnly(t.Context(), path, never); err == nil {
		t.Error("an empty file was read")
	}
}

// The hive starts while a stopped one's database is read without its locks.
func TestReadOnlyTellsWhenTheHiveStartedMeanwhile(t *testing.T) {
	s, path := written(t, t.TempDir())
	_ = s.Close()
	err := store.ReadOnly(t.Context(), path, func(*store.Store) error {
		s, err := store.Open(context.Background(), path, make([]byte, 32))
		if err != nil {
			return err
		}
		note(t, s)
		return s.Close()
	})
	if err == nil || !strings.Contains(err.Error(), "again") {
		t.Errorf("%v", err)
	}
}

// The tool and the hive must be of one schema, or what is read is a guess.
func TestReadOnlyRefusesAnotherSchema(t *testing.T) {
	for change, want := range map[string]string{
		`INSERT INTO schema_migration (version, name) VALUES (9999, 'later')`:                      "schema 9999",
		`DELETE FROM schema_migration WHERE version = (SELECT max(version) FROM schema_migration)`: "this program reads",
	} {
		s, path := written(t, t.TempDir())
		_ = s.Close()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), change); err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
		if _, err := seen(t, path); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", change, err)
		}
	}
}
