.bail on
.timeout 10000
BEGIN IMMEDIATE;
CREATE TEMP TABLE g (ok INTEGER CHECK (ok = 1));
INSERT INTO g SELECT value = '1' FROM kv WHERE key = 'schema_version';
CREATE TABLE extra (note TEXT);
INSERT INTO extra(note) VALUES ('kept');
UPDATE kv SET value = '2' WHERE key = 'schema_version';
DROP TABLE g;
COMMIT;
