# Plain PRs for externally approved tasks: build plan

## 1. Goal

jax can ship a task whose spec was approved outside jax, and the result on
the forge looks as if the human did the task by hand: one branch named by
the human's pattern, one PR holding only the task's changes, commits under
the human's git identity, and nothing that names jax. Workers, review
rounds and the ready gate still run, but their state stays in the local
store (`jax needs-you`, `jax list`).

Every new behavior is opt-in. With the new keys unset, behavior is exactly
as today and every existing drill passes unchanged.

Source: Sachin's task list of 2026-11-16, clarified the same day: "anyone
looking at pr should just think it as if the user worked directly on that
task".

## 2. Changes

### 2.1 `branch` (ticket branch pattern)

- Config key `branch`, placeholders `{ticket}` and `{claim}`. Default
  `jax/{ticket}-c{claim}`, today's name.
- A pattern without `{claim}` gets `-c<n>` appended only from claim 2 on,
  so the first claim has the clean name.
- Validated at config load: contains `{ticket}`; the result for a sample
  ticket and claims 1 and 2 passes `git check-ref-format --branch` (or an
  equivalent in-process check); claims 1 and 2 resolve to different names.
- One function resolves a ticket branch. The resolved name is recorded in
  kv `branch:<T>/c<n>` when the claim's worktree is created, and every later
  reader (remote push watch, cleanup, merge handling, whoami) uses the
  recorded name, so a config change never strands a live claim. Absent
  kv (claims made before this change) falls back to the default pattern.
- `jax whoami` prints the branch for each claim.
- Every other place that builds or parses a ticket branch name goes through
  the one function (today `effects.go` worktree add and `monitor.go`
  `ls-remote`; find the rest).

### 2.2 `publish_ready` (forge verdict)

- Config key `publish_ready`, default `true`.
- When `false`, the core does not call the forge `verdict` op at all: no
  `jax/ready` status and no PR description edit. The gate result stays in
  the store and shows in `jax needs-you` as today.
- The github forge already ignores `jax/ready` when reading checks; keep a
  test that the gate neither waits for nor counts it.

### 2.3 `worktree_setup`

- Config key `worktree_setup`, an argv list run with the new worktree as
  working directory, after `git worktree add` and before the worker's
  assignment doorbell is delivered. One setting for every repository; a
  repository that needs another uses its own `JAX_HOME`.
- Agent environment conventions apply (`PATH` as for agents). Bounded by a
  timeout (10 min).
- On failure: the half-built worktree is removed (and its local branch), an
  item appears in `jax needs-you` with the command and its last 20 output
  lines, and the assignment doorbell is not delivered. A later pass retries
  the setup; the item is not duplicated while it stays open, and success
  closes it.

### 2.4 Import an approved spec and tickets

- A drill confirms today's path: the human runs `jax spec freeze <file>`
  with a file outside any architect home, then `jax ticket add
  <tickets.toml>`; no `jax/idea-*` ref exists locally or on the remote.
- `jax spec freeze <file> --tickets <tickets.toml>` records the spec and
  its tickets in one transaction; if either is invalid, neither is
  recorded. The spec file may live outside the repository; the store keeps
  its copy as today.

### 2.5 No architect

- `jax up`, the pass, `jax needs-you` and `jax whoami` work with no
  `role = "architect"` agent (dispatcher, workers, reviewers only).
- `jax send architect …` on such a factory fails with a clear error naming
  the missing agent.

### 2.6 Role texts keep jax off the forge

Built-in role texts change so the safe behavior is the default:

- Worker, dispatcher and reviewer never mention jax, tickets, claims,
  doorbells or review rounds in commits, PR titles or bodies, code
  comments, test names or forge comments.
- The worker pushes to the branch `whoami` names (no hard-coded
  `jax/<T>-c<n>`), and follows the repository's own contributor docs
  (`AGENTS.md`, `CLAUDE.md`, a PR template) for PR titles and bodies.
- The worker commits only the changes the task needs: no jax-only
  artifacts (verification reports, design copies) unless the ticket body
  asks for them. A ticket's `owns` lists spec items, not files, so this is
  a role rule, not a file list.
- Code review (dispatcher and reviewer texts, both review modes) treats a
  file the task does not need, or jax wording on the forge, as a finding.
- Keep the subprocess and resident branches of the role texts consistent.

## 3. Tests

- Unit tests per key: default and new behavior; invalid `branch` patterns
  rejected at load.
- A drill on the fake runtime with `branch`, `publish_ready = false`,
  `worktree_setup`, an imported spec with `--tickets`, and no architect,
  on the github forge (`drills/fakegh`). It checks: the remote has no
  `jax/*` refs; exactly one branch matching the pattern; no `jax/ready`
  status and an unchanged PR body; the setup command ran in the worktree;
  a failing setup fails the claim cleanly and a later pass recovers; the
  ticket reaches ready and then merged through the normal pass.
- All existing drills pass with the new keys unset.

## 4. Out of scope

The outside approval process (jax stores a copy, unverified); auto-merge
(still refused on the github forge); rewriting history or authorship;
per-repository config.

## 5. Log

| Step | Result |
|---|---|
| Build | `d603b4c`: all of §2 and §3; `make test` and `make drills` green; 18 mutations killed. |
| Review | Codex ×2 (correctness; defaults and case exhaustiveness) + Claude (tests, simplicity). Fixed in `eca6d5d`: setup race and `req start` during setup (P1), branch collisions, setup process-group kill, superseded gated outbox, unset keys fully unchanged (no git spawn at load, no lock files, no extra writes), role wording that works in a repo about jax. |
| Delta | Codex over the fixed change: recorded branches reserved for any claim, `spec freeze --tickets` on an already-frozen spec rejected (`e52adaa`). Green. |
| Deferred | Agents starting inside a repository checkout with an isolated user config: separate change, starts with a real-CLI probe (it revisits v0 decision 29). |
