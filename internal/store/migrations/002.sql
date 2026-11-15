.bail on
.timeout 10000
BEGIN IMMEDIATE;
CREATE TEMP TABLE g (ok INTEGER CHECK (ok = 1));
INSERT INTO g SELECT value = '2' FROM kv WHERE key = 'schema_version';
CREATE TABLE review_set (
  id TEXT PRIMARY KEY,                 -- RS-4
  subject TEXT NOT NULL,               -- "T-3" or "spec:<slug>"
  idea TEXT NOT NULL,                  -- <slug>, or v<epoch>
  round INTEGER NOT NULL,
  ticket TEXT, claim INTEGER,          -- ticket sets: the claim reviewed
  head_sha TEXT NOT NULL,              -- ticket head, or the spec commit
  path TEXT,                           -- spec sets: repository-relative spec path
  per_family INTEGER NOT NULL,         -- k
  state TEXT NOT NULL DEFAULT 'open',  -- open|complete|recorded|cancelled
  spec_version INTEGER,                -- ticket sets: the ticket's done_spec_version
  base_sha TEXT,                       -- ticket sets: the claim's assignment base
  requested_by TEXT NOT NULL, requested_at TEXT NOT NULL);
CREATE INDEX review_set_round ON review_set(subject, claim, round, state);

CREATE TABLE review_request (
  id TEXT PRIMARY KEY,                 -- RV-7
  set_id TEXT NOT NULL REFERENCES review_set(id),
  family TEXT NOT NULL,                -- reviewer family required
  lens TEXT,                           -- optional review lens
  state TEXT NOT NULL DEFAULT 'queued',-- queued|assigned|posted|waived|cancelled
  reviewer TEXT, review_claim INTEGER NOT NULL DEFAULT 0,
  assigned_at TEXT, posted_at TEXT,
  verdict TEXT,                        -- the posted file's text
  waive_reason TEXT);
CREATE INDEX review_request_open ON review_request(state, family);
UPDATE kv SET value = '3' WHERE key = 'schema_version';
DROP TABLE g;
COMMIT;
