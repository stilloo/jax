.bail on
.timeout 10000
BEGIN IMMEDIATE;
CREATE TEMP TABLE g (ok INTEGER CHECK (ok = 1));
INSERT INTO g SELECT value = '2' FROM kv WHERE key = 'schema_version';
ALTER TABLE extra ADD COLUMN enabled INTEGER NOT NULL DEFAULT 1;
UPDATE kv SET value = '3' WHERE key = 'schema_version';
DROP TABLE g;
COMMIT;
