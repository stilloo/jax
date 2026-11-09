# jax v0: build plan

From `docs/design/v0.md` r11, frozen 2026-11-07. v0.1 is built (plan
`v0.1-build.md`, core 3,195 lines). v0 adds the real runtime, the forge
backends, hooks, the dispatcher role, the v0 pass steps and commands, and
the exit gate: one unattended day on a bare repo with real Claude and Codex
workers.

Process is v0.1's: one slice = one local branch `sachin/v0-<slice>` in
`.worktrees/s1`, built by Codex from a handoff, panel-reviewed (Codex +
Claude judges, union and verify, mutation-checked tests), one batch fix,
fast-forwarded into local `main`, logged in §9. Nothing is pushed.

Budget: v0 target ≈ 1,500 new core lines (core ≈ 4,700 after v0) plus three
backends ≤ 300 lines each (design §1). `make lines` per slice in §9; a D7
simplification pass runs after V6; an overrun past the target is Sachin's
call (decision 10 pattern).

## 1. Slices, in order

| # | Slice | Design § | Target lines | Done when |
|---|---|---|---|---|
| V1a | Migration loader and tests made migration-aware: contiguous `NNN.sql`, `ExpectedVersion = 1 + count`, a new store runs the embedded files at creation, an older store is refused (never migrated by the binary); schema test asserts base columns as a subset; `deliver` skips an agent with no live handle or last status `exited` without counting an attempt (§11 step 2) | 4.1, 11 step 2 | 60 | store tests pass with zero and with one test-only migration file; delivery test |
| V1b | **Migration PR, alone**: `001.sql` adds `ticket.done_ref`, `assignment.ref`, `assignment.head`, `outbox.ticket` | 4.1 | (SQL) | the diff touches only `internal/store/migrations/001.sql`; a fresh store is created at version 2; `sqlite3 jax.db < 001.sql` by hand takes a v0.1 store to 2 and the binary then opens it; V2 merges only after that is applied to every live store (today: none) |
| V2 | Forge: `internal/forge`, `jax-forge-github`, `jax-forge-git`, `req done --ref`, `ready <ticket>`, merge detection via forge, `ref_closed`, checks-red doorbell, `forge check`, drills on both forges | 6, 8, 10, 11 step 1, 13.5 | 450 + 2 backends | V2 tests and drills pass on `github` (over `fakegh`) and `git` |
| V3 | Working-in-T (decision 26), `__hook`, hook configs, Codex idle, doorbell replay on respawn; stall and reassign use it | 6, 9, 11 steps 2–3, 7–8, 13.4, 16 d26 | 350 | V3 tests pass; TestReviewStallEffects flipped to doorbells |
| V4 | `internal/trust`, argv/env building, `jax-runtime-rex`, `runtime check`, `__echo-agent` | 13.1, 13.3, 14.1 config, 16 d28–29 | 250 + backend 300 | `jax runtime check rex` passes on this machine |
| V5a | Pass v0 steps 3 (full), 4, 5, 6, 7 (stops), 9, 11, sleep, export push; `up`/`down`/`stop`/`start`, timer | 11, 12, 14.1 | 400 | pass tests on the test clock |
| V5b | Commands: `peek`, `send`/`inbox`, `taste promote`/`strike`, `answer --rule`, `req blocked`, `spec propose --clarify`/`--reopens`, dispatcher clarifications, `ticket add --replaces`, `org_change` detection | 6, 7, 8, 14.1 | 450 | command tests pass |
| V6 | Role files, first doorbell, `whoami` messages, dispatcher role (judge flow); drill 3 with liveness on the test clock; `forge check git`; the unattended-day procedure | 13.4, 14.1, 1 | 150 + roles | exit gate green except the GitHub check |
| — | D7 simplification pass, then the unattended day (human-run), then `forge check github` once jax's GitHub account exists | 1 | | v0 done |

Total target ≈ 2,100 new lines before D7, 1,500 after.

Spikes: U6 passed 2026-11-07 (Codex hooks get `JAX_AGENT`; `UserPromptSubmit`
exists; the queue-mode flag does not); U5 passed 2026-11-07 (`skipDangerousModePermissionPrompt` in the
`--settings` file). Both by the
orchestrator, results pinned into the handoff.

## 2. Pinned interfaces (V1–V2, so later slices build against them)

### 2.1 Migration `001.sql` (version 1 → 2)

```sql
ALTER TABLE ticket     ADD COLUMN done_ref TEXT;      -- cleared with the other done fields
ALTER TABLE assignment ADD COLUMN ref TEXT;           -- opaque landing ref, kept after done fields clear
ALTER TABLE assignment ADD COLUMN head TEXT;          -- last submitted head for the claim
ALTER TABLE outbox     ADD COLUMN ticket TEXT;        -- set only by doorbells that send the agent to a ticket
```

`done_pr`/`assignment.pr` stay and are dual-written while the ref is an
integer; readers use `COALESCE(ref, CAST(pr AS TEXT))`. Dropped in a later
migration once nothing reads them. `ExpectedVersion()` becomes
`1 + len(migrations)`; files are `NNN.sql`, contiguous from `001`. An existing
store is never migrated by the binary: the human applies `sqlite3 jax.db <
001.sql` (§4.1); a new store runs every embedded file at creation with the
`.` lines skipped; a binary refuses an older store, naming both versions.

### 2.2 Forge contract (`contract/forge.go`)

```go
type ForgeLandedReq  struct{ Repo, Ref, Head, Base string }
type ForgeLandedResp struct{ State, Head string }           // open|landed|closed|unknown
type ForgeChecksReq  struct{ Repo, Ref, Head string }
type ForgeChecksResp struct{ State, Detail string }         // green|red|pending|unknown
type ForgeVerdictReq struct{ Repo, Ref, Head, Ticket string; SpecVersion int; Result, Text string }
```

`jax-forge-<name> <op>` with `[forge_env]` from config added to the
environment; `capabilities` → `{"contract":1,"ops":[...]}`. Errors as in
§13.1. The exec + JSON caller is `internal/runtime.Call` generalised to a
binary prefix, with a per-op timeout: 30 s for every op except `wait`
(`timeout_s` + 5 s); `internal/forge` is a thin wrapper.

- `github`: `ref` = PR number; `landed`: `gh pr view <ref> --json
  state,headRefOid` → MERGED `landed`, CLOSED `closed`, else `open`, error
  `unknown`; `checks`: `gh pr view --json statusCheckRollup,mergeable`,
  every entry except context `jax/ready` SUCCESS/NEUTRAL/SKIPPED and
  MERGEABLE → `green`; FAILURE/ERROR/CONFLICTING → `red`; in progress →
  `pending`; UNKNOWN → `unknown`; `verdict`: `gh api -X POST
  repos/{owner}/{repo}/statuses/<head> -f state=success|failure -f
  context=jax/ready -f description=<text>`, then `gh pr edit --body` adding
  `Produced by jax, ticket <T>, spec v<n>` if absent (CRLF-safe). All `gh`
  calls run in `repo` with `GH_CONFIG_DIR` from `[forge_env]` when set.
- `git`: `ref` = branch; `git -C <repo> fetch --prune origin`; tip =
  `origin/<ref>` if it exists; `landed` when tip or `head` is an ancestor
  of `origin/<default>` and differs from `base` (response head = the one
  that landed); `closed` when `head != ""` and the branch is gone without
  landing; else `open` (`detail` "not pushed" when the branch is absent).
  `checks` = `green`/"no checks"; `verdict` = no-op. `<default>` =
  `origin/HEAD`.

### 2.3 Core changes for the forge (V2)

- `req done T --claim n --sha S --ref R`: sets `done_ref = R`,
  `assignment.ref = R`, `assignment.head = S`; `done_pr`/`assignment.pr` =
  R when integer. `--pr` is removed (v0.1 compatibility is not needed: no
  live store).
- Done fields: `done_pr, done_ref, done_head_sha, done_spec_version,
  done_family`, always cleared together.
- `jax ready <ticket>`: checks 1–6 per §10 r11; gate row `detail =
  {"ref":R,"head":S}`; `ready` and merge detection match on ref and head.
- `needs-you --json`: `ready` rows `{ticket, ref, head, at}` and
  `ready_prs` (same rows, `pr` as integer or omitted) until consumers move;
  a ticket with an open `ref_closed` item is excluded.
- Merge detection (pass step 1): for every assignment with `ref` and
  `pr_merged_seen = 0` whose ticket is not merged/cancelled: `landed(repo,
  ref, head, base)`. `landed`: current claim → `merged`, `pr_merged_seen =
  1`, `merged_ungated` violation if done fields cleared, landed head ≠
  `assignment.head`, or no passing gate row for that head; replaced claim →
  if the landed head equals a later claim's `base_sha`, nothing (carried
  forward) else violation + `old_claim_merged` once. `closed`: current
  claim → item `ref_closed` if none open for the claim; nothing else;
  polling continues. `unknown`/`open`: nothing. Then for `done` tickets
  with `open` refs, `checks`: `red` → outbox owner `<T>: checks red, fix in
  <worktree>` with `needs_worktree` and `outbox.ticket = T`, once per head
  (log row `checks_red`).
- `item.kind` gains `ref_closed`; `answer` closes it like `old_claim_merged`.
- `jax forge check <name>`: creates a scratch branch in a clone of `repo`,
  pushes, for `github` opens a PR (`gh pr create`), asserts `landed` open
  with that head, `checks` ∈ the four states, `verdict` idempotent, then
  merges (`gh pr merge --squash` / push to default) and asserts `landed`,
  then a second branch deleted unmerged asserts `closed`; cleans up. Exit 0
  or a one-line reason. Does not open the store (a repo path argument).

### 2.4 Working-in-T (V3, decision 26)

- Delivery writes `log(kind='delivered', agent, detail='{"outbox":<id>,"ticket":"<T or null>"}')`.
- `__hook` writes `log(kind='hook', agent, result=<event>, detail=<json>)`.
- Consumed: the first `hook` row for the agent with `result='prompt'` and
  `id > delivered.id` (U6: Codex fires `UserPromptSubmit` for held input too;
  no fallback).
- `WorkingIn(agent) []ticket`: tickets `in_progress` under it; plus the
  ticket of the **latest** consumed ticket doorbell since `spawned_at` (by
  `delivered.id`) when the agent still owns it; if nothing was consumed since
  `spawned_at`, every ticket it owns; if the latest consumed names a ticket
  it no longer owns, nothing more. Used by `assign` (`:lost`), `review` stall (`:stall`) and
  pass step 7 (`stop` only if active and T ∈ WorkingIn).
- `outbox.ticket` set by: assign, answer, reread nudge, merge main, checks
  red, `send --ticket`. NULL for: reassigned-stop, stall, first doorbell.
- Respawn (step 3): ticket doorbells with `delivered` after the previous
  `spawned_at` and no consumption are re-queued (new rows, same text and
  ticket) after the role doorbell.

### 2.5 Hooks (V3)

Events: `start`, `prompt`, `pre_tool`, `post_tool`, `stop`. Hook command:
`$JAX_HOME/bin/jax __hook <event>` (absolute path; `$JAX_HOME/bin/jax` is
the installed binary, §14.2). Claude: `stores/<key>/hooks/claude.json`
written at spawn with `SessionStart`, `UserPromptSubmit`, `PreToolUse`,
`PostToolUse`, `Stop`. Codex: `homes/<key>/<agent>/.codex/hooks.json` with
the same five events (U6). `__hook`: hidden command; reads the JSON payload;
actor = `JAX_AGENT` if set, else the payload `cwd` when it is an agent home,
else exit 0 silently; writes the `hook` row, `last_hook`, `last_hook_at`,
`last_hook_cwd`; never opens a transaction longer than that. Exit 0 always
(a hook must never block the CLI).

### 2.6 Trust and argv (V4)

- `internal/trust`: `Ensure(cli, paths, store)` and `Release(store)`.
  Lock `$JAX_HOME/trust.lock`; record `$JAX_HOME/trust.json` =
  `{"<file>":{"<key>":{"prior":<json|null>,"stores":["<key>",…]}}}` before
  editing; Codex: `[projects."<path>"] trust_level = "trusted"` in
  `$CODEX_HOME/config.toml` (default `~/.codex`); Claude:
  `projects["<path>"].hasTrustDialogAccepted = true` in
  `$CLAUDE_CONFIG_DIR/.claude.json` (default `~/.claude.json`); the bypass
  dialog is skipped by `"skipDangerousModePermissionPrompt": true` inside
  jax's `--settings` hooks file (U5), never by editing the user's settings;
  parse → change → temp file → rename. `Release` drops the store from each
  entry; when empty, restore `prior` (or delete) and remove the entry.
- argv: `cli` from config, then jax's: Claude `--model <m>` (if set),
  `--settings <hooks>`, `--add-dir $JAX_HOME/worktrees/<key>`; Codex `-m <m>`
  (if set), `--dangerously-bypass-hook-trust`, `-c
  check_for_update_on_startup=false`. env:
  config `env` + `JAX_AGENT=<name>`.

### 2.7 `jax-runtime-rex` (V4, ≤ 300 lines)

Handle `<session>/<block>`. Session `jax-<key>` (`rex new` if missing).
`spawn`: `rex block list --json` for a live block labelled `name` → reuse;
else `rex run -s <session> --label <name> -c <cwd> --focus=false --json --
env K=V… <argv>`; for interactive spawns poll `rex capture` until the input
prompt regex for the CLI matches (Claude `❯`, Codex `›`), 30 s, else error
with the screen. `doorbell`: `rex send -b <block> <text>` then `rex
send-key -b <block> enter`. `status`: `rex block inspect --json` → exited
if the process is gone; Claude Code `program_status` if Rex reports it;
else `unsupported`. `stop`: `send-key ctrl+c` twice, `rex block close`,
then kill the process group if alive. `capture`: last N lines. `wait`:
poll `inspect` until exit or timeout. Verify the exact Rex CLI shapes in
the V4 handoff before pinning regexes.

## 3. Slice detail and required tests

### V1a / V1b
Tests (V1a, with a test-only migration file through an `fs.FS` seam, the
embedded set staying empty): loader accepts `001.sql`, rejects a gap
(`001`, `003`); version = 1 + count; a new store runs the file at creation
(`.` lines skipped, guard intact) and ends at the new version with the
column present; a version-2 binary refuses a version-1 store naming both;
applying the file twice by hand fails on the guard and changes nothing;
schema test asserts the base columns as a subset and `schema_version =
ExpectedVersion()`. `deliver`: attempts unchanged while the agent's handle
is NULL or its last status is `exited`; delivered once a handle exists.
V1b: no Go change; the existing suite passes with `001.sql` embedded; the
diff touches only that file.

### V2
Tests: forge client errors and timeouts → `unknown`; `github` mapping table
through `fakegh` (MERGED/CLOSED/OPEN × rollup states × mergeable, own
context excluded); `git` forge against a bare repo: not pushed, open,
landed, carried-forward (ancestor of a later base), force-pushed head
landing (mismatch), deleted unmerged (`closed`); merge detection rows per
§6 incl. `ref_closed` once and polling continuing; checks-red doorbell once
per head and again after a new head; `ready <ticket>` each check failing
alone, `unknown` retry 3×, gate row with ref; `needs-you` `ready` excludes
an open `ref_closed`; `forge check git` passes against the drill bare repo;
drills pass with `forge = "github"` (fakegh) and `forge = "git"`.

### V3
Tests: `__hook` writes rows and fields; actor from `JAX_AGENT`, from a home
cwd, ignored from a claim worktree without `JAX_AGENT`; consumption rule for
`prompt` CLIs and for Codex (idle delivery, busy delivery, long tool call
keeps `pre_tool`); `WorkingIn`: fresh spawn → all owned, consumed T → T,
consumed U → U, queued-unconsumed T → previous; reassign and stall set
`stop_for` exactly then; replay of unconsumed doorbells on respawn; Codex
idle nudge via hooks; `TestReviewStallEffects` rewritten to doorbells; two consumed
doorbells → the latest; the latest names a ticket no longer owned → only
`in_progress` tickets; a drill where the fake runtime's steps call `__hook`.

### V4
Spikes U5 and U6 done. Tests: `wait` with
`timeout_s = 40` on an echo agent exiting at 35 s returns `exited` (the
per-op timeout); trust upsert idempotent, two stores,
pre-existing entry restored, crash between record and edit, lock held;
argv building per CLI; `runtime check rex` on this machine (echo agent:
prompt within 30 s, doorbell echoed, idempotent spawn, status, stop kills
child, headless `--exit 3`, doorbell while busy seen after the turn); a
Claude and a Codex spawn each reach the prompt with no dialog (manual,
recorded in notes).

### V5a
Tests on the test clock: three restarts in an hour → `dead` (from `restart`
log rows); re-stop of a `desired = stopped` agent; pushes update
`last_push_*`; hung (15 min, `pre_tool` 2 h) restart then `dead`; progress
nudge then `over_time`; step 7 active test and stop by reason using
`WorkingIn`; over-time per size once per claim; step 11 one doorbell for
unseen items; sleep gap → `wake` row and clock restart; export push at most
every 10 min with `export_remote`; `up`/`down` set `desired`, spawn the
timer (headless runtime spawn of a `jax pass` loop) and release trust;
`stop`/`start` permissions (human counted; `start` counted; first `up` not);
available workers exclude `exited` (`assign` and step 10, both tested).

### V5b
Tests: `peek` redacts tokens/keys (pinned regex list); `send`/`inbox`
with `--expect` expiry doorbells (step 8) and `--ticket`; `taste
promote`/`strike`, `answer --rule`; `req blocked` → `blocked` + item;
`--clarify` → `clarified` item, dispatcher `spec accept` of it, human-only
`answer`, human `spec reject` of it applies the reverse patch as a new
version with the original `affects` (a conflicting reverse exits 3 with no
change); `--reopens`; `ticket add --replaces` (owns equality, deps
rewrite, cancel, items closed); `org_change` on config hash change,
`change_pending` while `in_progress`, role change deferred until no
claims; `needs-you` `org_changes` since the last digest (`kv.last_digest`).

### V6
Role files embedded and written once; first doorbell text; `whoami` unread
messages; dispatcher role mandates union-then-verify and `jax review` with
`families`; drill 3 re-run with liveness steps (hooks from the fake's
scenario, test clock); `make drills` green on both forges; `drills/README.md`
gains the unattended-day procedure (bare repo, `jax up`, merge in a clone,
push, `jax down`) and the binary criterion (zero violations, every ticket
merged). The day itself and `forge check github` are human-run, after D7.

## 4. Order of work inside a slice

Tests first for each rule, then the code. `go vet ./... && go test ./...
&& make test` before reporting. Schema changes only in V1b; any other
schema need is a QUESTION.

## 5. Out of v0 (do not build)

`jax-channel-telegram`, schedules, `hosts`, multi-machine, drill 1 (cold
resume, v0.2), `release`, `panel`, `registry`, `log`, `channel run`,
`merge`, `claim`, `retro`; dropping `done_pr`/`assignment.pr` (a later
migration).

## 6. QUESTION protocol

As v0.1: `QUESTION FOR REVIEWER: <one line>` with options; stop that
thread. Conservative choices that change no rule go in
`implementation-notes.md` under "Deviations".

## 7. Review per slice

Code panel (Codex + Claude judges, union and verify, at least one mutation
per guard run in a scratch copy), one batch fix to the same worker, re-run
by the orchestrator, fast-forward to `main`, §9 row.

## 8. Risks

- Rex CLI shapes (`rex run --json`, `block inspect`, `program_status`) were
  spiked on 2026-11-05; re-verify before pinning V4 regexes.
- U5/U6 may change the hook event list or the bypass key; V3 pins the
  mapping so only the config files change.
- Real CLIs in the unattended day spend subscription quota (Sachin, Q4).
- The day may surface timing bugs the fake cannot (§20); they become tickets.

## 9. Slice log

| Slice | Status | Commit | Lines | Notes |
|---|---|---|---|---|
| V1a | done 2026-11-07 | local ff `2760de7` | 3492 (core 3221 + fake 271) | contiguity check, fs.FS seam, refusal names the file to apply by hand, exited-agent delivery guard; panel 1+1 judges, no findings (dress rehearsal of V1b passed) |
| V1b | done 2026-11-07 | local ff `ab052ba` | 3492 (unchanged) | one file, `001.sql` (1→2), pinned SQL verbatim; hand apply via `sqlite3` verified, second apply refused by the guard; no live store exists, so V2 may merge |
| V2 | done 2026-11-07 | local ff `fcd6662` | 4237 total (core ≈3,650; github forge ≈190, git forge ≈120) | forge contract + two backends, `req done --ref` (dual write), `ready <ticket>` via forge, merge detection/`ref_closed`/checks-red via forge, `forge check` (scratch repos only), drills on both forges; `internal/gh` deleted; panel 1+1 judges, 14 findings, 13 fixes (forge check pushed to a real default branch; `ready` lacked base; silent forge failures; GitHub conclusions; origin parsing; 8 weak tests) |
| V3 | done 2026-11-07 | local ff `85ace6b` | 4533 total (core 3921, +281 vs 350) | `__hook` (JAX_AGENT then home cwd; 1 s deadline), hook configs for both CLIs, `delivering`/`delivered` log rows with the marker before the runtime call, WorkingIn per decision 26, stall and reassign use it, replay of unconsumed doorbells for owned live tickets on respawn, Codex idle via hooks; U6 passed first; panel 1+1 judges, 5 findings, 4 fixes (marker ordering reproduced by both) |
| V4 | done 2026-11-07 | local ff `1348c97` | 5888 total (core ≈4,500; Rex plugin ≈400) | over target (core +≈600 vs 250; plugin ≈400 vs 300): `internal/trust` (text-level TOML edit, JSON precision, symlink-safe, journal before edit, machine-wide lock), argv/env with JAX_KEY, Rex plugin (session per store, prompt poll, status map incl. waiting-on-user, stop kills the group and the empty session), `runtime check` + echo agent; U5 passed first; **live `jax runtime check rex` 8/8 on this machine, twice**; panel 1+1 judges, 18 findings, 12 fixes |
| V5a | done 2026-11-07 | local ff `db537c3` | 6783 total (core 5740, +≈900 vs 400) | all v0 pass steps (restart cap counted only after unplanned ends, re-stop, pushes, hung from the current session, progress by push period, stops by reason, message expiry, over-time per reason, dispatcher wake, sleep with a continuing wake floor, export push), `up`/`down`/`stop`/`start`, timer as a headless runtime agent, spawn rechecks desired, durable trust release; panel 1+1 judges, 16 findings, 11 fixes |
| V5b | done 2026-11-08 | local ff `a0e023b` | 7560 total (core 6517, +≈780 vs 450) | `peek` with redaction, `send`/`inbox`, taste rules (`promote` human or dispatcher, `strike` human, `answer --rule`), `req blocked`, `--reopens`, clarifications (dispatcher accept, human veto by reverse patch), `ticket add --replaces`, config-change detection (`org_change`, `change_pending`, deferred role via `kv agent_config`, `org_changes` since the human's last digest); panel 1+1 judges, 13 findings (one real bug: a role change bypassed the claim deferral before the first spawn; redaction gaps; the dispatcher's `needs-you` consumed the human's `org_changes` cursor), 10 fixes + 1 follow-up (fine-grained GitHub tokens); the batch's own `taste promote` pin was corrected to the design (dispatcher may promote, D12 rule 2) |
| V6 | done 2026-11-08 | local ff `07fc7cb` | 7690 total (core 6641, +≈120 vs 150; `roles/` 7 Go lines + two role files) | role files embedded and written once to the store (user edits persist), per-spawn first doorbell with the applied role before replayed doorbells, `whoami` prints unread messages without consuming, `TestDrill3Liveness` (hooks keep a session, 16 min silence restarts it and replays, one progress doorbell), `TestForgeCheckGit`, the unattended-day procedure in `drills/README.md`; panel 1+1 judges, 8 findings, all fixed: per-agent doorbell FIFO with a barrier (a human `assign` could beat the role doorbell; a failed role delivery let replays through), stale role doorbells retired at adoption, a failed adoption now stops its session, and the design gap that nothing rang the dispatcher after `req done` (now an outbox `<T> done at <sha> (<ref>); review it`); the behind-`main` merge case is documented (merge commit, not fast-forward); design amended in `27ce301` |
| D7 (v0) | done 2026-11-08 | local ff `3d6f71a` | 7572 total (core 6524, −117; Rex plugin 430) | simplification pass from the union of two judges' cuts (a Claude judge proved 77 lines in a scratch copy; Codex's trust walker, `RETURNING` writes and the single pass step list added the rest): one ordered step list in `Pass`, shared `workingOn`/`stopFor`, one fixed-depth JSON trust walker (journal bytes proven identical over 79 scripted steps), `RETURNING` for outbox/log ids, CAS, budgets and adoption, deleted test-only and duplicate plumbing; every test assertion kept; delta judge: no regression, two test gaps closed (budget boundary with elapsed time, exact `trust.json` bytes). Both judges: the remaining size is design rules, not duplication; `ready_prs` and the `done_pr` fallbacks stay until the design drops them. Live `jax runtime check rex` 8/8 on this build. **Budget call for Sachin:** core 6,524 vs v0.1's 3,195 + a 1,500 target = 4,695; Rex plugin 430 vs 300 |
| Dry run 1 | run 2026-11-08 | store `work-348d942f` | — | real Claude dispatcher + Claude worker + Codex worker, a Codex operator playing the human: Claude worker did 3 tickets in 4 min, dispatcher reviewed all three with two families, `ready` passed, laptop sleep logged as a wake, 0 violations before `down`; found: Codex never submitted its doorbells (Enter swallowed by the paste), a hookless agent with only an `assigned` ticket escaped every liveness rule, `rex` not resolvable from agent sessions when `env.PATH` replaced the login PATH, Codex at effort `low`, three `org_change` rows at first `up`; merge step not exercised (operator's time cap) |
| V7 (hotfix) | done 2026-11-08 | local ff `dbdb109` | 7682 total (core 6544, −13; Rex plugin 520) | plugin: doorbell waits 1.5 s, confirms submission by a tri-state composer check (`❯`/`›`/`echo>` at column 0; dialogs, bordered and numbered lines unknown; paste placeholders pending), second Enter, never retypes pending text, `rex` resolved by PATH → `$REX_BIN` → the Rex Server install path; core: agents get `$JAX_HOME/bin` prepended to the spawning pass's PATH unless configured, a hookless agent gets one `dead` item 15 min after spawn (no restart; the unreachable "silent after restart" branch deleted), first config observation writes no `org_change`; README prerequisites and the Codex effort flag, dispatcher.md literal judge invocations; panel 1+1 judges, 7 findings, all fixed; live `runtime check rex` 8/8 |
| Dry run 2 | run 2026-11-08 | store `work-113df1b9` | — | first complete loop with real agents: the Codex worker received and submitted its doorbells, each worker did two tickets, the dispatcher reviewed all four with two families, the operator merged all four and the pass detected each merge (incl. a B4 merge-main resubmit whose earlier review stayed valid, decision 16); 0 violations before `down`, 0 unmerged, **15 failed side effects**: Claude Code's empty composer is `❯` + U+00A0, the new tri-state check trimmed ASCII spaces only, so every Claude doorbell read "unconfirmed" (duplicates typed, later rows held by the FIFO barrier until the 5-attempt cap); fix in V7b |
| V7b (hotfix) | done 2026-11-08 | local ff | plugin +2 | the composer body is trimmed with `TrimSpace` (U+00A0), with table rows from the real Claude screen bytes; full suite and live `runtime check rex` 8/8; a load-induced flake in `internal/backend` passed in isolation |
| Dry run 3 | run 2026-11-08 | store `work-63a129da` | — | after V7b: deliveries to both CLIs clean (Codex received every doorbell; no false negatives for Claude); 3 of 4 tickets merged; two new findings: (1) a false `merged_ungated` on T-4: the human merged after the gate passed, then B4's "merge main and resubmit" reached T-4 before its merge was detected, the worker resubmitted `main`'s merge commit as its head and detection compared against it; (2) worker-1's Claude session froze its input with T-3 `assigned`, the doorbell gave up after 5 attempts and no liveness rule restarts an agent whose ticket is not `in_progress`; `down` stopped all four sessions cleanly. Design amended (`cec1c9d`, `f467f7d`, `fbea63c`); fixes in V7c |
| V7c (hotfix) | done 2026-11-08 | local ff `0820127` | 7747 total (core 6591, +47) | merge detection: a landed ref is gated when any passing gate head landed (forge `landed` asked per head, newest first), `merged_ungated` also writes an item; B4 skips `done` tickets whose head already landed; both forge backends honour the request's head (git: ancestor of main; github: the PR's merged head or an ancestor of the merge commit, so squash and rebase merges stay gated, modelled in `fakegh`); a doorbell that reaches 5 failed attempts restarts its agent (reason `delivery`, counted, attempts reset); role text for merge-main and for decision 16; both panel judges stalled past two hours and were stopped, the orchestrator reviewed the diff and caught the squash-merge regression; full suite, live `forge check git` 5/5 |
| Dry run 4 | run 2026-11-09 | store `work-3cbc9947` | — | after V7c: **all four tickets merged, the only violation is the final `down`**, merge detection held under the B4 timing that broke run 3; worker-1's Claude session froze again on its second assignment (process idle in `kevent64`, input never arrives: a Rex/Claude Code issue, not jax), the T-3 doorbell failed 5 times, the new give-up restart fired (reason `delivery`), the fresh session received the queued doorbell and finished T-3; 6 failed side effects: 5 from that freeze (recovered) and 1 false negative when a doorbell was queued by a busy Claude ("Press up to edit queued messages"), fixed in V7d |
| V7d (hotfix) | done 2026-11-09 | local ff `45409f2` | 7767 total (Rex plugin 539) | plugin: Claude's queued placeholder and the queued echo (`❯ <text>` + "ctrl+enter to send now") count as submitted; pending text while the CLI is visibly busy counts as queued (no second Enter); the frozen-idle case keeps the error path; fixtures from the real screens; full suite, live `runtime check rex` 8/8. **The factory is ready for the human-run day** (`drills/README.md`); known residual: a Claude Code session can stop reading input (seen twice on a second assignment), recovered by the give-up restart in ≈10 min |
