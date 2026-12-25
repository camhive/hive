-- ADR-0017, decision 10 (#248): which login of the owner the camera has taken
-- with Digest. login_epoch counts the owner's entries of an address or a
-- login; the memory holds while digest_epoch is the same.
ALTER TABLE camera ADD COLUMN login_epoch INTEGER NOT NULL DEFAULT 0;
ALTER TABLE camera ADD COLUMN digest_epoch INTEGER;
