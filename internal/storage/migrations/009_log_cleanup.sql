-- Identify a log directory even after recursive removal reached its marker.
ALTER TABLE builds ADD COLUMN cleanup_identity TEXT NOT NULL DEFAULT '';
CREATE INDEX pending_cleanup ON builds(id) WHERE deleting=1;
