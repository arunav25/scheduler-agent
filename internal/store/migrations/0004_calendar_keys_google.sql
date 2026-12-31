-- One ledger for every calendar. A Google event id is not a uuid, and the
-- ledger records which calendar a key was written to.
ALTER TABLE calendar_keys ALTER COLUMN event_id TYPE text USING event_id::text;
ALTER TABLE calendar_keys ADD COLUMN calendar text NOT NULL DEFAULT 'local';
