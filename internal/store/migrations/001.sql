.bail on
.timeout 10000
BEGIN IMMEDIATE;
CREATE TEMP TABLE g (ok INTEGER CHECK (ok = 1));
INSERT INTO g SELECT value = '1' FROM kv WHERE key = 'schema_version';
ALTER TABLE ticket     ADD COLUMN done_ref TEXT;
ALTER TABLE assignment ADD COLUMN ref TEXT;
ALTER TABLE assignment ADD COLUMN head TEXT;
ALTER TABLE outbox     ADD COLUMN ticket TEXT;
UPDATE kv SET value = '2' WHERE key = 'schema_version';
DROP TABLE g;
COMMIT;
