.bail on
.timeout 10000
BEGIN IMMEDIATE;
CREATE TEMP TABLE g (ok INTEGER CHECK (ok = 1));
INSERT INTO g SELECT value = '99' FROM kv WHERE key = 'schema_version';
CREATE TABLE should_rollback (id INTEGER);
UPDATE kv SET value = '4' WHERE key = 'schema_version';
DROP TABLE g;
COMMIT;
