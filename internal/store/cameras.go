package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/camhive/hive/internal/domain/camera"
)

// Cameras returns the camera repository.
func (s *Store) Cameras() *Cameras { return &Cameras{s: s} }

// Cameras persists camera.Camera values.
type Cameras struct {
	s *Store
}

const cameraColumns = `id, name, grp, source_kind, source_addr, username, password_enc, streams_json, enabled, created_at, updated_at, record_audio, identity_json, network, retention_days, sensitivity`

// cameraRow is what scan reads: the memory of Digest (ADR-0017, decision 10)
// is not Put's to write, and the epoch it holds for only grows.
const cameraRow = cameraColumns + `, login_epoch, digest_epoch IS login_epoch`

// Put inserts or replaces a camera (idempotent on ID).
func (r *Cameras) Put(ctx context.Context, c camera.Camera) error {
	streams, err := json.Marshal(c.Streams)
	if err != nil {
		return err
	}
	identity, err := json.Marshal(c.Identity)
	if err != nil {
		return err
	}
	var pw []byte
	if c.Credentials.Password != "" {
		if pw, err = r.s.seal(c.Credentials.Password); err != nil {
			return err
		}
	}
	_, err = r.s.db.ExecContext(ctx, `
		INSERT INTO camera (`+cameraColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
		  name=excluded.name, grp=excluded.grp, source_kind=excluded.source_kind, source_addr=excluded.source_addr,
		  username=excluded.username, password_enc=excluded.password_enc, streams_json=excluded.streams_json,
		  enabled=excluded.enabled, updated_at=excluded.updated_at, record_audio=excluded.record_audio,
		  identity_json=excluded.identity_json, network=excluded.network, retention_days=excluded.retention_days, sensitivity=excluded.sensitivity, login_epoch=login_epoch+?`,
		string(c.ID), c.Name, c.Group, string(c.Source.Kind), c.Source.Address, c.Credentials.Username, pw, string(streams),
		boolInt(c.Enabled), c.CreatedAt.UTC().Format(time.RFC3339Nano), c.UpdatedAt.UTC().Format(time.RFC3339Nano), boolInt(c.RecordAudio),
		string(identity), string(c.Network), c.Retention.Days, c.Sensitivity.String(), boolInt(c.LoginEntered))
	if err != nil {
		return fmt.Errorf("store: put camera: %w", err)
	}
	return nil
}

// Get returns one camera or ErrNotFound.
func (r *Cameras) Get(ctx context.Context, id camera.ID) (camera.Camera, error) {
	row := r.s.db.QueryRowContext(ctx, `SELECT `+cameraRow+` FROM camera WHERE id = ?`, string(id))
	c, err := r.scan(row)
	if errors.Is(err, sql.ErrNoRows) {
		return camera.Camera{}, ErrNotFound
	}
	return c, err
}

// List returns all cameras ordered by name.
func (r *Cameras) List(ctx context.Context) ([]camera.Camera, error) {
	rows, err := r.s.db.QueryContext(ctx, `SELECT `+cameraRow+` FROM camera ORDER BY name, id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []camera.Camera
	for rows.Next() {
		c, err := r.scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// RetentionDays maps each camera with its own retention to its days
// (#61); cameras missing from it follow the hive-wide value.
func (r *Cameras) RetentionDays(ctx context.Context) (map[string]int, error) {
	rows, err := r.s.db.QueryContext(ctx, `SELECT id, retention_days FROM camera WHERE retention_days IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int{}
	for rows.Next() {
		var (
			id   string
			days int
		)
		if err := rows.Scan(&id, &days); err != nil {
			return nil, err
		}
		out[id] = days
	}
	return out, rows.Err()
}

// Delete removes a camera; deleting an unknown id is not an error.
func (r *Cameras) Delete(ctx context.Context, id camera.ID) error {
	_, err := r.s.db.ExecContext(ctx, `DELETE FROM camera WHERE id = ?`, string(id))
	return err
}

type scanner interface {
	Scan(dest ...any) error
}

func (r *Cameras) scan(row scanner) (camera.Camera, error) {
	var (
		c                    camera.Camera
		id, kind, streamsRaw string
		pw                   []byte
		enabled, audio       int
		created, updated     string
		identityRaw, network string
		retention            sql.NullInt64
		sensitivity          string
	)
	if err := row.Scan(&id, &c.Name, &c.Group, &kind, &c.Source.Address, &c.Credentials.Username, &pw, &streamsRaw, &enabled, &created, &updated, &audio, &identityRaw, &network, &retention, &sensitivity, &c.LoginEpoch, &c.DigestLogin); err != nil {
		return camera.Camera{}, err
	}
	if retention.Valid {
		days := int(retention.Int64)
		c.Retention.Days = &days
	}
	c.Network = camera.Network(network)
	var err error
	if c.Sensitivity, err = camera.ParseSensitivity(sensitivity); err != nil {
		return camera.Camera{}, fmt.Errorf("store: camera %s: %w", id, err)
	}
	if err := json.Unmarshal([]byte(identityRaw), &c.Identity); err != nil {
		return camera.Camera{}, fmt.Errorf("store: camera %s identity: %w", id, err)
	}
	c.ID, c.Source.Kind, c.Enabled, c.RecordAudio = camera.ID(id), camera.SourceKind(kind), enabled != 0, audio != 0
	if len(pw) > 0 && r.s.aead != nil { // ReadOnly has no key
		plain, err := r.s.unseal(pw)
		if err != nil {
			return camera.Camera{}, err
		}
		c.Credentials.Password = plain
	}
	if err := json.Unmarshal([]byte(streamsRaw), &c.Streams); err != nil {
		return camera.Camera{}, fmt.Errorf("store: camera %s streams: %w", id, err)
	}
	if c.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
		return camera.Camera{}, err
	}
	if c.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated); err != nil {
		return camera.Camera{}, err
	}
	return c, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// SetIdentity stores what the hive learned about a camera (ADR-0017) and
// nothing else.
func (r *Cameras) SetIdentity(ctx context.Context, id camera.ID, identity camera.Identity, network camera.Network) error {
	raw, err := json.Marshal(identity)
	if err != nil {
		return err
	}
	_, err = r.s.db.ExecContext(ctx, `UPDATE camera SET identity_json = ?, network = ? WHERE id = ?`, string(raw), string(network), string(id))
	return err
}

// RememberDigest stores that a camera took the owner's login of that epoch with
// Digest (ADR-0017, decision 10). It says nothing about a later one.
func (r *Cameras) RememberDigest(ctx context.Context, id camera.ID, epoch int) error {
	_, err := r.s.db.ExecContext(ctx, `UPDATE camera SET digest_epoch = ?1 WHERE id = ?2 AND login_epoch = ?1`, epoch, string(id))
	return err
}

// SetAddress stores a camera's new source and stream addresses after it was
// found at another host (ADR-0017), and nothing else.
func (r *Cameras) SetAddress(ctx context.Context, c camera.Camera) error {
	streams, err := json.Marshal(c.Streams)
	if err != nil {
		return err
	}
	_, err = r.s.db.ExecContext(ctx, `UPDATE camera SET source_addr = ?, streams_json = ?, updated_at = ? WHERE id = ?`,
		c.Source.Address, string(streams), c.UpdatedAt.UTC().Format(time.RFC3339Nano), string(c.ID))
	return err
}
