# Agents start in a repository checkout, with an optional shared profile: build plan

## 1. Goal

Claude Code and Codex read project instructions (`CLAUDE.md`, `AGENTS.md`)
and skills only at startup, from the folder they start in. jax starts every
agent in its home (`~/.jax/homes/<key>/<agent>`), outside the repository,
so agents miss the repository's own rules and skills, while they load the
human's personal `~/.claude/CLAUDE.md`, `~/.codex/AGENTS.md` and personal
skills, which can carry a workflow that conflicts with the jax roles.

1. Every agent starts inside its own checkout of the repository.
2. Opt-in, `isolate_user_config = true`: agents run under one jax profile
   per CLI instead of the human's user config, so personal instructions
   and skills do not load.

Source: Sachin's task list item 8 (2026-11-16) and his choice of h2's
approach the same day ("yes go with the h2 approach").

## 2. Probe results (2026-11-16, real CLIs, scratch folders)

| Question | Result |
|---|---|
| Codex started in a repo | loads the repo `AGENTS.md` and repo skills (`.agents/skills/`) |
| Codex with its own `CODEX_HOME` | personal `~/.codex/AGENTS.md` not loaded; login works if the profile has one |
| Codex personal skills | come from `~/.agents/skills`, outside `CODEX_HOME`, so they still load; `[[skills.config]] path = "<dir>/SKILL.md"` with `enabled = false` in the profile's `config.toml` removes them |
| Claude with an empty `CLAUDE_CONFIG_DIR` | "Not logged in": the login is per config folder (Keychain) |
| h2 | one config folder per profile (default `default`), shared by every agent; `h2 auth claude` runs `claude` there once for `/login` |

## 3. Changes

### 3.1 Start folder: the agent checkout

- Each agent's checkout is `<home>/repo`. It is a clone of the store
  repository's `origin` URL made with `--reference-if-able <repo path>`
  (objects borrowed from the human's clone, so it is cheap), created by
  jax before the agent's first spawn. An existing `<home>/repo` (the
  architect's clone today) is used as it is.
- Before every spawn and respawn: `git fetch origin`; when the checkout is
  on the default branch with a clean tree, fast-forward it to
  `origin/<default>`. Otherwise leave it alone: it holds the agent's work in
  progress (the architect's idea branch).
- The runtime spawn `Cwd` becomes the checkout. Identity still resolves:
  the checkout is under the agent's home.
- Codex reads project hooks from the start folder, so jax writes the hooks
  file to `<home>/repo/.codex/hooks.json` and adds `/.codex/` to that
  clone's `.git/info/exclude`, so it can never be committed. The Claude
  hook settings stay on `--settings`; keep `--add-dir` for the claim
  worktrees.
- Trust entries cover the checkout as well as the home and worktrees.
- A clone or fetch failure is a visible, retried failure (pass failure
  item), and the agent is not spawned in a wrong folder.
- Architect role text: the clone at `repo/` under its home now exists
  before it starts (jax creates it); it still branches ideas there. Worker
  role text: workers still `cd` into each claim's worktree.

### 3.2 `isolate_user_config` (default `false`)

- Profiles are shared by every store and every agent of that CLI:
  `$JAX_HOME/profiles/claude` and `$JAX_HOME/profiles/codex`. When the key
  is true, each Claude agent gets `CLAUDE_CONFIG_DIR` and each Codex agent
  `CODEX_HOME` pointing there. The existing trust code already follows
  these variables, so trust entries land in the profile, not in the
  human's files.
- `jax auth claude` and `jax auth codex` (human only) run the CLI
  interactively with that variable set, for `/login` (Claude) or
  `codex login` (Codex), then report whether the profile is logged in
  (Claude: `oauthAccount` in the profile's `.claude.json`; Codex: an
  `auth.json` in the profile).
- `jax up` with the key true refuses while a configured CLI's profile is
  not logged in, naming the `jax auth <cli>` command to run.
- Before each Codex spawn with the key true, jax writes the
  `[[skills.config]]` entries that disable every skill under
  `~/.agents/skills` into the profile's `config.toml`, as a marked block
  it owns and rewrites (text-level, preserving everything else, like the
  trust edits).
- The profile may hold a `CLAUDE.md` or `AGENTS.md` the human writes for
  all agents; jax never writes them.
- With the key false, nothing about user config changes.

## 4. Tests

- Fake runtime: the spawn `Cwd` is `<home>/repo`, a clone whose `origin`
  is the repository's origin; a second spawn fast-forwards it on the
  default branch and leaves a branch with commits or a dirty tree alone;
  the Codex hooks file is in the checkout and ignored by `git status`; an
  existing clone is reused; a clone failure blocks the spawn visibly.
- Identity: a jax command run from `<home>/repo` resolves as that agent.
- `isolate_user_config`: env carries `CLAUDE_CONFIG_DIR` / `CODEX_HOME`
  only when true; trust entries are written to the profile files (test
  `HOME` and profile dirs in temp); `jax up` refuses an unauthenticated
  profile; the skills block is written, rewritten idempotently, and
  leaves other `config.toml` content intact.
- All existing tests and drills pass.
- Manual, after merge, with real CLIs: spawn one Claude and one Codex
  agent in a scratch factory with isolation on; ask each for its skills
  and instructions; repo ones listed, personal ones absent.

## 5. Out of scope

Respawning a worker inside each claim worktree; more than one profile per
CLI; copying or linking the human's login into the profile.

## 6. Log

| Step | Result |
|---|---|
| Build | `38a7626`, `56322f4` (checkout failures as a deduplicated needs-you item, answered during the build): §3 and §4; tests and drills green; 13 mutations killed. |
| Review | Codex ×2 (correctness; isolation, safety and case exhaustiveness) + Claude (tests, simplicity). Fixed in `f4010f1`: both profile variables for every agent so cross-CLI judges are isolated, `jax up` requires each needed profile; skills block appended last, survives down/up, rejects an inline `skills.config` visibly; tracked repo `.codex/hooks.json` kept (profile hooks when isolated, merged + skip-worktree otherwise); architect home files by absolute path; auth test on a fake CLI; ahead-only checkout case. |
| Delta | Codex over the whole change: one P2 noted, not fixed: an existing clone's uncommitted edits to a tracked `.codex/hooks.json` are replaced at respawn (isolation off). Rare: once jax marks the file skip-worktree, agent edits to it cannot be committed anyway. |
| Pending | Manual check with real CLIs after Sachin runs `jax auth claude`. |
