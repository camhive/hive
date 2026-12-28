-- ADR-0016, amendment of 2026-12-27 (#281): a deletion that waits takes the
-- files it is stored with, by their names, and not whatever has a name in its
-- range later: after a step of the clock that is new footage.
CREATE TABLE pending_file (
    deletion_id INTEGER NOT NULL REFERENCES pending_deletion(id) ON DELETE CASCADE,
    file        TEXT NOT NULL,          -- under the camera's directory, without .age
    PRIMARY KEY (deletion_id, file)
) WITHOUT ROWID;
-- How long the hive has run with the deletion waiting; NULL: a hive before
-- this migration stored it, and no files with it.
ALTER TABLE pending_deletion ADD COLUMN waited_ms INTEGER;
