package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// ReadOnly has read use the database at path without writing a byte, be the
// Hive running or not: for a tool on the Hive's machine
// (tools/detectscore). Beside the database it leaves the log and the shared
// index alone (an ordinary reader writes its marks there). The store of
// read has no key: cameras come without their passwords. It fails when the
// database is of an older or newer schema than this program's.
func ReadOnly(ctx context.Context, path string, read func(*Store) error) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	before, err := stateOf(path)
	if err != nil {
		return err
	}
	mode := "mode=ro&readonly_shm=1"
	switch {
	case before.wal && !before.shm:
		return fmt.Errorf("store: %s was not closed and its index is gone; start the hive once and try again", path)
	case !before.wal:
		mode = "mode=ro&immutable=1" // nobody has it open; without this SQLite would create both files
	}
	if err := readWith(ctx, path, mode, read); err != nil {
		return err
	}
	if after, err := stateOf(path); !before.wal && (err != nil || after != before) {
		return errors.Join(fmt.Errorf("store: the hive started while %s was read; try again", path), err)
	}
	return nil
}

func readWith(ctx context.Context, path, mode string, read func(*Store) error) error {
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: mode + "&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return fmt.Errorf("store: open %s: %w", path, err)
	}
	defer func() { _ = db.Close() }()
	s := &Store{db: db}
	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil {
		return err
	}
	if v, err := s.SchemaVersion(ctx); err != nil {
		return fmt.Errorf("store: read %s: %w", path, err)
	} else if v != len(names) {
		return fmt.Errorf("store: %s has schema %d, this program reads %d: use the one of the hive's version", path, v, len(names))
	}
	return read(s)
}

// fileState tells whether a database was used since.
type fileState struct {
	wal, shm bool
	size     int64
	changed  time.Time
}

func stateOf(path string) (fileState, error) {
	st, err := os.Stat(path)
	if err != nil {
		return fileState{}, err
	}
	out := fileState{size: st.Size(), changed: st.ModTime()}
	for suffix, there := range map[string]*bool{"-wal": &out.wal, "-shm": &out.shm} {
		_, err := os.Stat(path + suffix)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fileState{}, err
		}
		*there = err == nil
	}
	return out, nil
}
