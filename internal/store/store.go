// Package store is the hive's local SQLite persistence (ADR-0003, ADR-0009):
// one file, WAL mode, embedded SQL migrations, a single writer. Camera
// credentials are encrypted at rest with a key the caller derives from the
// hive identity key, so a copied database reveals no passwords.
package store

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite" // database/sql driver
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// Errors.
var (
	ErrNotFound    = errors.New("store: not found")
	ErrCredentials = errors.New("store: cannot decrypt credentials (wrong key?)")
)

// Store is an open hive database.
type Store struct {
	db   *sql.DB
	aead cipher.AEAD
}

// Open opens or creates the database at path, applies pending migrations and
// prepares credential encryption with key (32 bytes).
func Open(ctx context.Context, path string, key []byte) (*Store, error) {
	if len(key) != 32 {
		return nil, errors.New("store: encryption key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	db.SetMaxOpenConns(1) // one writer; SQLite serialises anyway, this makes it explicit
	s := &Store{db: db, aead: aead}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// SchemaVersion returns the number of applied migrations.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var v int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migration`).Scan(&v)
	return v, err
}

// migrate applies migrations/NNNN_*.sql in order, each in a transaction,
// recording them in schema_migration. Re-running is a no-op.
func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migration (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')))`); err != nil {
		return fmt.Errorf("store: migration table: %w", err)
	}
	applied, err := s.SchemaVersion(ctx)
	if err != nil {
		return err
	}
	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for i, name := range names {
		version := i + 1
		if version <= applied {
			continue
		}
		if !strings.HasPrefix(name, fmt.Sprintf("migrations/%04d_", version)) {
			return fmt.Errorf("store: migration %s is out of sequence (expected %04d)", name, version)
		}
		body, err := migrationFS.ReadFile(name)
		if err != nil {
			return err
		}
		if err := s.applyMigration(ctx, version, name, string(body)); err != nil {
			return fmt.Errorf("store: apply %s: %w", name, err)
		}
	}
	return nil
}

func (s *Store) applyMigration(ctx context.Context, version int, name, body string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, body); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migration (version, name) VALUES (?, ?)`, version, name); err != nil {
		return err
	}
	return tx.Commit()
}

// ErrReadOnly says that the store of ReadOnly cannot take a secret.
var ErrReadOnly = errors.New("store: opened for reading only")

// seal encrypts a secret: nonce || ciphertext.
func (s *Store) seal(plain string) ([]byte, error) {
	if s.aead == nil {
		return nil, ErrReadOnly
	}
	nonce := make([]byte, s.aead.NonceSize())
	_, _ = rand.Read(nonce)
	return s.aead.Seal(nonce, nonce, []byte(plain), nil), nil
}

// unseal reverses seal.
func (s *Store) unseal(blob []byte) (string, error) {
	n := s.aead.NonceSize()
	if len(blob) < n {
		return "", ErrCredentials
	}
	plain, err := s.aead.Open(nil, blob[:n], blob[n:], nil)
	if err != nil {
		return "", ErrCredentials
	}
	return string(plain), nil
}

// ErrCheckpointBusy says a reader kept the write-ahead log from being written
// into the database file.
var ErrCheckpointBusy = errors.New("store: checkpoint held back by a reader")

// Checkpoint writes the write-ahead log into the database file and empties
// it, so the file alone holds everything (#155: copied to a new disk). A
// checkpoint a reader holds back is tried again for about three seconds,
// each try waiting briefly instead of the store's five-second busy wait.
func (s *Store) Checkpoint(ctx context.Context) (err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `PRAGMA busy_timeout=50`); err != nil {
		return err
	}
	defer func() {
		if _, rerr := conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA busy_timeout=5000`); err == nil {
			err = rerr
		}
	}()
	for try := 0; ; try++ {
		var busy, logPages, done int
		if err := conn.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logPages, &done); err != nil {
			return err
		}
		if busy == 0 {
			return nil
		}
		if try == 30 {
			return ErrCheckpointBusy
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Probe rewrites one row (#172): the recording watchdog's check that the
// database still takes a write. Its error is SQLite's, for the watchdog
// to classify.
func (s *Store) Probe(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO probe (id, at) VALUES (1, ?) ON CONFLICT(id) DO UPDATE SET at = excluded.at`, ts(time.Now()))
	return err
}
