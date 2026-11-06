CREATE TABLE spec (
  version INTEGER PRIMARY KEY,
  text TEXT NOT NULL, basis_commit TEXT NOT NULL,   -- repo HEAD at freeze (§3 toolset)
  affects TEXT NOT NULL,               -- JSON array of ticket ids this version changes; ["*"] = all
  reserved TEXT NOT NULL,              -- JSON array parsed from the spec's [R-n] lines
  created_at TEXT NOT NULL, actor TEXT NOT NULL);

CREATE TABLE ticket (
  id TEXT PRIMARY KEY,                 -- T-12
  title TEXT NOT NULL, body TEXT NOT NULL,
  epoch INTEGER NOT NULL,              -- refreeze version the ticket was cut under
  owns TEXT NOT NULL,                  -- JSON array of spec item ids in that epoch, ["S-3","S-4"]
  deps TEXT NOT NULL DEFAULT '[]',     -- JSON array of ticket ids
  size TEXT NOT NULL DEFAULT 'm',      -- s|m|l; over-time report (v0)
  external_id TEXT,                    -- optional, e.g. a Linear id (B15)
  status TEXT NOT NULL,                -- open|assigned|in_progress|needs_user|blocked|done|merged|cancelled
  owner TEXT, claim INTEGER NOT NULL DEFAULT 0,
  spec_read INTEGER NOT NULL,          -- last spec version the owner confirmed
  done_pr INTEGER, done_head_sha TEXT, done_spec_version INTEGER,
  done_family TEXT,                    -- current claim's completion; cleared on every claim change
  active_s INTEGER NOT NULL DEFAULT 0, -- seconds in_progress, not stale (over-time, v0)
  rev INTEGER NOT NULL DEFAULT 0,      -- row version for compare-and-swap
  started_at TEXT, updated_at TEXT NOT NULL);

CREATE TABLE assignment (              -- one row per claim; maps worktrees to owners
  ticket TEXT NOT NULL, claim INTEGER NOT NULL, owner TEXT NOT NULL,
  base_sha TEXT NOT NULL,              -- the worktree starts here, always
  pr INTEGER,                          -- this claim's PR, kept after done fields are cleared
  pr_merged_seen INTEGER NOT NULL DEFAULT 0,  -- merge of this claim's PR already handled
  last_push_sha TEXT, last_push_at TEXT,   -- seen by the pass on the claim's remote branch
  at TEXT NOT NULL, PRIMARY KEY (ticket, claim));

CREATE TABLE item (                    -- the Needs-you list (B6); answered rows are the decision log (D14 rule 5)
  id TEXT PRIMARY KEY,                 -- N-7
  kind TEXT NOT NULL,                  -- question|proposal|clarified|blocked|stalled|over_time|dead|old_claim_merged
  ticket TEXT, body TEXT NOT NULL,
  spec_version INTEGER NOT NULL,       -- version current when raised
  urgent INTEGER NOT NULL DEFAULT 0,
  state TEXT NOT NULL DEFAULT 'open',  -- open|answered|accepted|rejected|closed
  answer TEXT, answered_by TEXT, answered_at TEXT, answer_source TEXT,
  seen_at TEXT,                        -- dispatcher doorbell queued (v0)
  pushed_at TEXT,                      -- sent to the channel (v0.2)
  created_at TEXT NOT NULL, created_by TEXT NOT NULL);

CREATE TABLE review_round (            -- D8, B7
  ticket TEXT NOT NULL, claim INTEGER NOT NULL, round INTEGER NOT NULL,
  spec_version INTEGER NOT NULL, head_sha TEXT NOT NULL,
  families TEXT NOT NULL,              -- JSON array of reviewer families
  unresolved INTEGER NOT NULL,         -- u(round)
  verdict TEXT NOT NULL,               -- accepted|continue|stalled
  at TEXT NOT NULL, actor TEXT NOT NULL,
  PRIMARY KEY (ticket, claim, round));

CREATE TABLE finding (
  ticket TEXT NOT NULL, claim INTEGER NOT NULL, round INTEGER NOT NULL,
  finding TEXT NOT NULL,               -- F-3, stable across rounds of a ticket
  severity TEXT NOT NULL,              -- high|medium|low; high and medium block
  state TEXT NOT NULL,                 -- open|fixed|waived
  evidence TEXT, reason TEXT,
  touches_spec INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (ticket, claim, round, finding));

CREATE TABLE taste (                   -- D12
  id INTEGER PRIMARY KEY, at TEXT NOT NULL, item TEXT,
  fork TEXT NOT NULL, pick TEXT NOT NULL, why TEXT NOT NULL,
  rule TEXT);                          -- 'T3' once promoted (v0)

CREATE TABLE message (                 -- peer messages (v0, D11)
  id TEXT PRIMARY KEY, at TEXT NOT NULL,
  sender TEXT NOT NULL, recipient TEXT NOT NULL, ticket TEXT,
  body TEXT NOT NULL, reply_to TEXT,
  expect_by TEXT, read_at TEXT, reminded_at TEXT);

CREATE TABLE outbox (                  -- every doorbell, queued in the same transaction
  id INTEGER PRIMARY KEY, agent TEXT NOT NULL, text TEXT NOT NULL,
  needs_worktree TEXT,                 -- "T-3/c2": deliver only once that worktree exists
  created_at TEXT NOT NULL, delivered_at TEXT,
  attempts INTEGER NOT NULL DEFAULT 0);

CREATE TABLE log (                     -- requests, transitions, hook events, gate verdicts, violations
  id INTEGER PRIMARY KEY, at TEXT NOT NULL,
  rid TEXT UNIQUE,                     -- set when the caller passed --rid
  actor TEXT NOT NULL, command TEXT NOT NULL,
  ticket TEXT, claim INTEGER,
  kind TEXT NOT NULL,                  -- request|transition|hook|gate|violation|side_effect|org_change|wake
  result TEXT NOT NULL,                -- applied | rejected:<reason> | pass | fail | ok | failed:<why>
  detail TEXT NOT NULL);

CREATE TABLE agent (                   -- runtime facts; definitions live in config
  name TEXT PRIMARY KEY,
  family TEXT,                         -- effective family at the last spawn; source of done_family
  config_sha TEXT,                     -- hash of the agent's config block at last spawn
  desired TEXT NOT NULL DEFAULT 'running',  -- running|stopped (human stop)
  stop_for TEXT,                       -- "T-3/c2:lost" or "T-3/c2:stall": work this agent must stop
  handle TEXT, spawn_gen INTEGER NOT NULL DEFAULT 0,
  spawned_at TEXT, restarts INTEGER NOT NULL DEFAULT 0,
  last_state TEXT, last_state_at TEXT,
  last_hook TEXT, last_hook_at TEXT, last_hook_cwd TEXT,
  nudged_at TEXT, change_pending INTEGER NOT NULL DEFAULT 0);

CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
  -- schema_version, repo_path, last_pass_at, last_push_at

INSERT INTO kv VALUES ('schema_version','1');
