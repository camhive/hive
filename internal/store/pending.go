package store

import (
	"context"
	"database/sql"
	"time"
)

// PendingDeletion is an owner's deletion (ADR-0016) that is not over: the
// footage of Camera from From (zero: the beginning) to To. It is recorded
// with the files it takes before the first of them is removed (#281).
type PendingDeletion struct {
	ID        int64
	Camera    string
	From, To  time.Time
	CreatedAt time.Time
	// Waited is how long the hive has run since, as KeepPending last said.
	Waited time.Duration
	// Nameless: a hive up to v0.1.13 stored it, without the files it takes.
	Nameless bool
	// Files are those it takes, for AddPending; Pending leaves them out, as
	// there can be a whole archive of them (PendingFiles).
	Files []string
}

// AddPending records deletions with their Files, all or none, and returns
// their ids.
func (r *Segments) AddPending(ctx context.Context, ps []PendingDeletion) ([]int64, error) {
	ids := make([]int64, len(ps))
	err := r.inTx(ctx, func(tx *sql.Tx) error {
		for k, p := range ps {
			from := ""
			if !p.From.IsZero() {
				from = ts(p.From)
			}
			res, err := tx.ExecContext(ctx, `INSERT INTO pending_deletion (camera, from_utc, to_utc, created_at, waited_ms) VALUES (?,?,?,?,?)`,
				p.Camera, from, ts(p.To), ts(p.CreatedAt), p.Waited.Milliseconds())
			if err != nil {
				return err
			}
			if ids[k], err = res.LastInsertId(); err != nil {
				return err
			}
			if err := addFiles(ctx, tx, ids[k], p.Files); err != nil {
				return err
			}
		}
		return nil
	})
	return ids, err
}

// Pending lists the waiting deletions, oldest first.
func (r *Segments) Pending(ctx context.Context) ([]PendingDeletion, error) {
	rows, err := r.s.db.QueryContext(ctx, `SELECT id, camera, from_utc, to_utc, created_at, waited_ms FROM pending_deletion ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []PendingDeletion
	for rows.Next() {
		var p PendingDeletion
		var from, to, created string
		var waited sql.NullInt64
		if err := rows.Scan(&p.ID, &p.Camera, &from, &to, &created, &waited); err != nil {
			return nil, err
		}
		if from != "" {
			p.From, _ = parseTS(from)
		}
		p.To, _ = parseTS(to)
		p.CreatedAt, _ = parseTS(created)
		p.Waited, p.Nameless = time.Duration(waited.Int64)*time.Millisecond, !waited.Valid
		out = append(out, p)
	}
	return out, rows.Err()
}

// PendingFiles lists the files a deletion still takes.
func (r *Segments) PendingFiles(ctx context.Context, id int64) ([]string, error) {
	rows, err := r.s.db.QueryContext(ctx, `SELECT file FROM pending_file WHERE deletion_id = ? ORDER BY file`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// KeepPending records what a deletion that goes on waiting still takes, and
// how long the hive has run with it.
func (r *Segments) KeepPending(ctx context.Context, id int64, waited time.Duration, files []string) error {
	return r.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE pending_deletion SET waited_ms = ? WHERE id = ?`, waited.Milliseconds(), id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM pending_file WHERE deletion_id = ?`, id); err != nil {
			return err
		}
		return addFiles(ctx, tx, id, files)
	})
}

// DonePending removes a deletion that is over, and its files' names.
func (r *Segments) DonePending(ctx context.Context, id int64) error {
	_, err := r.s.db.ExecContext(ctx, `DELETE FROM pending_deletion WHERE id = ?`, id)
	return err
}

func (r *Segments) inTx(ctx context.Context, do func(*sql.Tx) error) error {
	tx, err := r.s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func addFiles(ctx context.Context, tx *sql.Tx, id int64, files []string) error {
	add, err := tx.PrepareContext(ctx, `INSERT INTO pending_file (deletion_id, file) VALUES (?,?) ON CONFLICT DO NOTHING`)
	if err != nil {
		return err
	}
	defer func() { _ = add.Close() }()
	for _, f := range files {
		if _, err := add.ExecContext(ctx, id, f); err != nil {
			return err
		}
	}
	return nil
}
