.bail on
.timeout 10000
BEGIN IMMEDIATE;
CREATE TEMP TABLE g (ok INTEGER CHECK (ok = 1));
INSERT INTO g SELECT value = '3' FROM kv WHERE key = 'schema_version';
ALTER TABLE ticket ADD COLUMN added_by TEXT;
ALTER TABLE message ADD COLUMN urgent INTEGER NOT NULL DEFAULT 0;
UPDATE kv SET value = '4' WHERE key = 'schema_version';
DROP TABLE g;
COMMIT;
