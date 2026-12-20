# jax

jax is a CLI and SQLite store for the rules of a small agent factory: ticket
ownership and claim numbers, spec versions, questions for the human, review
progress, and PR merge readiness. Agents run in a terminal runtime; jax
records their requests, checks the rules, and rings doorbells.

You give jax an idea. An architect agent shapes it into a spec with you,
you freeze the spec, the architect cuts tickets, workers build them, a
dispatcher reviews them, and you merge what passes the gate.

New to jax? Read [How jax works](docs/how-jax-works.md) first: the roles,
the life of an idea, what you decide and what runs on its own, and a
glossary.

## Requirements

- macOS with the Rex terminal app running. Rex is the
  runtime: every agent runs in its own Rex tab. The `rex` CLI must be on
  `PATH`, or jax finds the copy inside the Rex app bundle.
- Go 1.26 or newer, to build jax.
- `git`.
- The agent CLIs you configure, installed and logged in:
  - [Claude Code](https://claude.com/claude-code) (`claude`)
  - [Codex](https://github.com/openai/codex) (`codex`)
- For a GitHub repository: the [GitHub CLI](https://cli.github.com) (`gh`)
  and a GitHub account for jax to act as (see [GitHub setup](#4-github-setup)).

## 1. Build and install

```sh
git clone <jax repository URL> jax
cd jax
make build
mkdir -p ~/.jax/bin
cp bin/jax bin/jax-runtime-rex bin/jax-forge-git bin/jax-forge-github ~/.jax/bin/
```

Put `~/.jax/bin` on your `PATH` (for example in `~/.zshrc`):

```sh
export PATH="$HOME/.jax/bin:$PATH"
```

jax keeps everything under `$JAX_HOME`, which defaults to `~/.jax`. Set
`JAX_HOME` to run a second, separate factory with its own config.

To upgrade later: `git pull && make build`, run `jax down` in each repo
that is running, copy the binaries again, then `jax up`.

## 2. Configure the factory

Create `~/.jax/config.toml`. This one runs an architect, a dispatcher, two
workers from two model families, and one resident reviewer per family:

```toml
runtime = "rex"
forge = "github"            # "github" for a GitHub repo, "git" for any other git remote
pass_every = "2m"           # how often the background pass runs

[forge_env]
GH_CONFIG_DIR = "~/.jax/gh" # jax's own GitHub login (github forge only)

[[agent]]
name = "architect"
role = "architect"
cli = ["claude", "--dangerously-skip-permissions"]
family = "claude"
model = "claude-fable-5-1"

[[agent]]
name = "dispatcher"
role = "dispatcher"
cli = ["claude", "--dangerously-skip-permissions"]
family = "claude"
model = "claude-fable-5-1"

[[agent]]
name = "worker-1"
role = "worker"
cli = ["claude", "--dangerously-skip-permissions"]
family = "claude"
model = "claude-opus-5-5"

[[agent]]
name = "worker-2"
role = "worker"
cli = ["codex", "--dangerously-bypass-approvals-and-sandbox", "-c", "model_reasoning_effort=high"]
family = "openai"

[[agent]]
name = "reviewer-claude"
role = "reviewer"
cli = ["claude", "--dangerously-skip-permissions"]
family = "claude"
model = "claude-opus-5-5"

[[agent]]
name = "reviewer-codex"
role = "reviewer"
cli = ["codex", "--dangerously-bypass-approvals-and-sandbox", "-c", "model_reasoning_effort=high"]
family = "openai"
```

### Config keys

| Key | Meaning |
|---|---|
| `runtime` | Terminal runtime. `rex`. |
| `forge` | Where code lands: `github` (PRs on GitHub) or `git` (branches merged into `main` on any git remote). Default `git`. |
| `[forge_env]` | Environment passed to every forge call. |
| `pass_every` | Interval of the background pass. Default `2m`. |
| `reviews` | `resident` or `subprocess`. Optional; see [Review modes](#review-modes). |
| `export_remote` | Optional git remote that receives the store's markdown export. |
| `isolate_user_config` | `true` runs agents under jax's own Claude and Codex profiles instead of your user config; see [Keep your personal setup away from agents](#keep-your-personal-setup-away-from-agents-optional). Default `false`. |
| `branch`, `publish_ready`, `worktree_setup` | Branch naming, forge verdicts and worktree preparation; see [section 8](#8-ship-work-approved-elsewhere-as-plain-prs). |
| `schedule_wait` | With a scheduler: how long a ticket may wait for the scheduler before the pass assigns it itself. Default `10m`. |
| `max_claims` | Claims a ticket may have before more reassignment is refused and you are asked. Default `3`. |
| `added_ticket_cap` | With a scheduler: tickets it may add per spec version without your approval. Default `3`. |

Each `[[agent]]` has:

| Key | Meaning |
|---|---|
| `name` | Unique name. `timer` and `pass` are reserved. |
| `role` | `architect`, `dispatcher`, `worker`, `reviewer`, `scheduler` or `concierge`. |
| `cli` | The command that starts the agent. |
| `family` | Model family, such as `claude` or `openai`. Reviews draw judges from at least two families. |
| `model` | Optional model id passed to the CLI. |
| `env` | Optional extra environment for this agent. |
| `role_file` | Optional path to a role text that replaces the built-in one. |
| `pool` | Workers only. `true` makes the worker part of the pool: `jax up` leaves it stopped while idle, and the scheduler starts it when work needs it. |

Agents run with permission prompts off, because an agent waiting on a
prompt looks hung and nobody is at the keyboard to answer it. The safety
comes from the rules jax enforces on every request.

The agent `PATH` is `~/.jax/bin` followed by the `PATH` of the shell that
ran `jax up`, so run `jax up` from a shell where `claude`, `codex` and
`rex` all resolve.

Config changes take effect at each agent's next spawn; `jax list` shows
changes that are still pending.

### Let agents coordinate (optional)

Add a scheduler to switch the store to **agent mode** at its next
`jax up`. Without one, nothing changes: the pass assigns tickets as before.

```toml
[[agent]]
name = "scheduler"
role = "scheduler"
cli = ["claude", "--dangerously-skip-permissions"]
family = "claude"
model = "claude-opus-5-5"

[[agent]]
name = "concierge"            # optional: talk to the factory in its tab
role = "concierge"
cli = ["claude", "--dangerously-skip-permissions"]
family = "claude"
model = "claude-opus-5-5"

[[agent]]
name = "worker-3"
role = "worker"
pool = true                   # started by the scheduler only when needed
cli = ["claude", "--dangerously-skip-permissions"]
family = "claude"
model = "claude-opus-5-5"
```

In agent mode:

- The scheduler assigns tickets with `jax assign`, may add up to
  `added_ticket_cap` tickets per spec version (more are held for your
  `jax spec accept`), and starts or stops pool workers. If it does not
  assign a waiting ticket within `schedule_wait`, or it is not live, the
  pass assigns as before.
- Agents message each other freely, mark a message `--urgent`, record
  implementation choices with `jax decide`, and ask for an early review
  of pushed work with `jax review early`.
- New tickets and recorded decisions appear in `jax needs-you` as
  notices; `jax ack <item|all>` clears them, and answering a decision
  with your own call overrules it.
- The concierge is an agent you type to in its Rex tab. It reads the
  factory and passes your messages on, and prints the exact command for
  anything only you may do. jax refuses it every command that changes
  state.
- A worker you stop with `jax stop` stays stopped: the scheduler and the
  pass never start it again. `jax start` hands it back.

### Review modes

- **resident**: reviewers are long-running agents (`role = "reviewer"`).
  The architect and dispatcher send review requests with `jax review
  request` and the pass hands each one to an idle reviewer. This is the
  default when the config has reviewers, which must cover at least two
  families.
- **subprocess**: no reviewer agents; the architect and dispatcher run
  one-shot judge processes themselves. This is the default without
  reviewers.

Set `reviews = "subprocess"` to switch back while keeping the reviewer
blocks. The mode is applied at `jax up`; `up` refuses to switch to
`subprocess` while review rounds are still open.

## 3. Prepare the repository

jax works on a clone of the repository you want built:

```sh
git clone <your repository URL> myapp
cd myapp
```

- The clone's `origin` must be a remote that agents can push branches to.
  Workers push one branch per ticket claim (`jax/T-3-c1` by default, or
  your `branch` pattern); the architect
  pushes `jax/idea-<slug>`.
- jax never changes your clone's working tree. It creates its own
  worktrees and agent homes under `~/.jax`.
- jax creates one store per repository, the first time you run a `jax`
  command inside it. Every worktree of the same repository uses the same
  store.
- Each agent starts inside its own clone of the repository
  (`~/.jax/homes/<repo>-<hash>/<agent>/repo`), so the repository's
  `CLAUDE.md`, `AGENTS.md` and skills (`.claude/skills/`, `.agents/skills/`)
  load when it starts. jax creates the clone before the agent's first start,
  borrowing objects from your clone so it is cheap, and brings it up to date
  with the default branch before every start while it is on that branch
  with no local changes. Put your build, test and contribution rules in
  those files; agents follow them.

## 4. GitHub setup

Skip this section for `forge = "git"`.

jax uses its own GitHub login, separate from the one in your shell, so
everything it does on GitHub is attributable to that account and your own
`gh` login stays untouched. Use a dedicated GitHub account for jax (a
second personal account or a machine user), and give it write access to
the repository.

Log that account in once, into jax's own `gh` config directory:

```sh
GH_CONFIG_DIR=~/.jax/gh gh auth login
```

Check what jax can see:

```sh
jax forge check github --repo <owner>/<name>
```

The agents push and open PRs with the git and `gh` credentials of your own
shell, so your account also needs write access to the repository.

With the `github` forge:

- a worker's finished ticket is a PR, and its ref is the PR number;
- jax reads PR state, mergeability and CI checks through `gh`;
- a ticket that passes the gate gets a `jax/ready` commit status and a line
  in the PR description;
- you merge with the GitHub merge button.

With the `git` forge, the ref is the branch name, there are no checks, and
you merge by merging the branch into `main` in a clone and pushing `main`.

## 5. Start the factory

Inside your clone:

```sh
jax runtime check rex      # one-time: confirms jax can drive Rex
jax up
```

`jax up` marks every configured agent as running and starts a timer tab.
The next pass (within `pass_every`) spawns the agents, each in its own Rex
tab, and gives each one its role.

On first launch in a new folder, Claude Code and Codex ask whether to trust
it. jax answers that for each agent's home by adding entries to
`~/.claude.json` and `~/.codex/config.toml`, records what it added in
`~/.jax/trust.json`, and removes them again at `jax down`.

### Keep your personal setup away from agents (optional)

By default agents run with your own Claude Code and Codex configuration,
including your personal `~/.claude/CLAUDE.md`, `~/.codex/AGENTS.md` and
personal skills. If those carry a workflow of your own (starting other
agents, a separate review process), it can conflict with the agents' roles.
To run agents under a separate jax profile instead:

```toml
isolate_user_config = true
```

Then log the profiles in for this `JAX_HOME`:

```sh
jax auth claude    # starts claude in the jax profile; run /login, then exit
jax auth codex     # runs codex login in the jax profile
```

- There is one profile per CLI, `~/.jax/profiles/claude` and
  `~/.jax/profiles/codex`, shared by every agent and every repository, so
  this is one login each, not one per agent.
- Every agent gets both profiles, so review judges an agent starts with the
  other CLI use them too.
- Personal `CLAUDE.md` files in folders above `$JAX_HOME` are excluded for agents.
- A profile login belongs to its exact folder path, so each `JAX_HOME` needs
  its own `jax auth`; a symlinked profile reads as logged out.
- Your personal skills under `~/.agents/skills` are switched off in the
  Codex profile, and jax writes its trust entries and hooks into the
  profiles instead of your own files.
- You can put instructions for all agents in the profile's own `CLAUDE.md`
  or `AGENTS.md`.
- `jax up` refuses to start while a profile the agents need is not logged
  in, and names the `jax auth` command to run.

## 6. Give it an idea

```sh
jax send architect "add rate limits to the API; see LIN-412"
```

What happens next:

1. **Shaping.** The architect clones the repository's `origin` into its
   home, works on the branch `jax/idea-<slug>` and writes a frame and a
   spec under `docs/design/<slug>/`. It asks you questions in batches.
2. **You answer.** Questions appear in `jax needs-you`; you reply with
   `jax answer`. The dispatcher may answer a question itself only when it
   can cite a rule you set earlier, and never one on your reserved list.
3. **Review.** The spec goes through review rounds across model families
   until no blocking findings remain.
4. **Freeze.** The architect hands the spec over. You freeze it:
   `jax spec freeze <file>`. The architect then cuts tickets.
5. **Build.** The pass assigns each open ticket whose dependencies have
   merged to an idle worker, with its own branch and worktree. The worker
   builds, pushes, opens a PR (github forge) and reports done.
6. **Code review.** The dispatcher runs review rounds on each finished
   ticket. jax sends each round's open findings to the worker, who fixes
   them and resubmits, until a round has no blocking findings.
7. **Gate.** `jax ready <ticket>` checks that the ticket's current head is
   reviewed, green and up to date. A ticket that passes appears under
   "Ready to merge" in `jax needs-you`.
8. **You merge** (on the light path the pass merges a ready ticket
   itself when it can fast-forward). The next pass sees the merge, marks the ticket merged,
   unblocks its dependents and removes its worktree.

For a small idea, the architect's first questions include the process:
**light** (one review round, one ticket, and the pass merges it when ready)
or **full** (every review step, and you merge). Only you choose it.

To start a second idea while one is open, prefix it with `idea:`; it is
queued until the current idea's spec is frozen, then shaped while the
first one is being built:

```sh
jax send architect "idea: add an audit log"
```

## 7. Your commands

`jax needs-you` is your main interface while the factory runs. It lists
questions, spec proposals, stalls, agents that look dead, tickets ready to
merge, and config changes waiting to take effect.

| Command | Use |
|---|---|
| `jax needs-you` | Everything waiting on you. |
| `jax answer N-7 "<text>" [--why "<reason>"]` | Answer a question. Your answer is remembered as a rule the dispatcher can cite later. |
| `jax spec freeze <file> [--tickets <file>]` | Freeze the spec the architect handed over, or import an approved spec with its tickets. |
| `jax spec accept N-9` / `jax spec reject N-9 "<why>"` | Rule on a proposed spec change. |
| `jax send <agent> "<text>"` | Message an agent. |
| `jax list [<ticket>]` | Agents, tickets and their states. |
| `jax peek <agent> [--lines 40]` | The agent's last screen lines, with secrets redacted. |
| `jax whoami` | Spec version, reserved decisions and your identity as jax sees it. |
| `jax review show <RS-n>` | A review round and its verdicts. |
| `jax auth claude` / `jax auth codex` | Log in jax's own CLI profile (with `isolate_user_config`). |
| `jax stop <agent>` / `jax start <agent>` | Stop or restart one agent. |
| `jax ack <item\|all>` | Clear notices: tickets agents added, decisions they recorded. |
| `jax spec accept N-12` | Also applies tickets the scheduler added over its cap. |
| `jax down` | Stop every agent and release the trust entries. |

Run `jax` with no arguments for the full command list. Many of those
commands are for agents; jax checks who is calling and records a violation
when a human runs an agent-only command.

## 8. Ship work approved elsewhere as plain PRs

When the spec for a task is written and approved outside jax, jax can build
it so the result looks like a PR you opened by hand: one branch with your
naming, only the task's changes, commits under your git identity, and
nothing on the forge that mentions jax. Workers, review rounds and the
ready gate still run; their state stays local, in `jax needs-you` and
`jax list`.

Add these keys to `~/.jax/config.toml`:

```toml
branch = "yourname/{ticket}"            # ticket branch naming
publish_ready = false                   # no jax/ready status, no PR body edit
worktree_setup = ["sh", "-c", "make deps"]   # optional: prepare each worktree
```

| Key | Meaning |
|---|---|
| `branch` | Branch name for a ticket claim, with `{ticket}` and optional `{claim}`. Without `{claim}`, the first claim gets the clean name and later claims get a `-c<n>` suffix. Default `jax/{ticket}-c{claim}`. A claim keeps the name it started with if you change the pattern later. |
| `publish_ready` | `false` keeps the gate result local: jax posts no `jax/ready` commit status and never edits the PR description. Default `true`. |
| `worktree_setup` | A command run in each new ticket worktree before the worker is told about it, for example to install dependencies. It runs with the agents' `PATH` and a 10-minute limit. If it fails, jax removes the half-built worktree, lists the failure with its last output lines in `jax needs-you`, and retries on a later pass. |

A factory for this work needs no architect: configure only a dispatcher,
workers and reviewers. Then import the approved spec and its tickets in one
step (if either file is invalid, neither is recorded):

```sh
jax spec freeze path/to/approved-spec.md --tickets path/to/tickets.toml
```

The spec file can live outside the repository; jax keeps its own copy. The
spec needs numbered requirement lines (`[S-1]`, `[S-2]`, …), and each
requirement must be owned by exactly one ticket. A tickets file looks like:

```toml
[[ticket]]
id = "T-1"
title = "Add rate limiting to the API"
body = "What to build, the files involved, and how it will be tested."
owns = ["S-1", "S-2"]
deps = []
size = "m"
```

The built-in role texts already keep the forge clean: agents follow the
repository's own contributor docs (`AGENTS.md`, `CLAUDE.md`, a PR template)
for PR titles and bodies, never mention tickets, claims or review rounds in
commits, PRs or code, and commit only what the task needs. Code review
treats any extra file or factory wording as a finding.

## Where things live

```
~/.jax/
  config.toml                  the factory config
  bin/                         jax and its runtime and forge programs
  gh/                          jax's own gh login (github forge)
  trust.json, trust.lock       what jax added to your CLI configs
  stores/<repo>-<hash>/
    jax.db                     the store
    spec/v1.md, v2.md …        every frozen spec version
    roles/                     the role texts agents read first
    export/                    a markdown export of the store, a git repo
  profiles/claude, profiles/codex   jax's own CLI profiles (isolate_user_config)
  homes/<repo>-<hash>/<agent>/ each agent's home
    repo/                      the agent's clone; the agent starts here
  worktrees/<repo>-<hash>/     one worktree per ticket claim
```

## Troubleshooting

- **An agent's tab is stuck at a prompt.** `jax peek <agent>` shows its
  screen. A trust or login prompt means the CLI is not logged in, or the
  trust entry is missing; run `jax down` and `jax up`.
- **Nothing spawns after `jax up`.** Check that `rex`, `claude` and `codex`
  resolve in the shell that ran `jax up`, and run `jax runtime check rex`.
- **GitHub calls fail.** Run `jax forge check github --repo <owner>/<name>`
  and check that jax's GitHub account can access the repository.
- **"unknown config keys"** means a misspelled key in `config.toml`.
- **A claim shows `setup=setting up` in `jax whoami`.** Its `worktree_setup`
  command is still running, or failed; a failure is listed in
  `jax needs-you` with its output.

## Developing jax

```sh
make build    # binaries into bin/
make test     # go vet and unit tests
make drills   # end-to-end drills against a fake runtime
```

Start with [How jax works](docs/how-jax-works.md). Design documents under
`docs/design/` are the frozen rule books for each version, with their
review history; build plans are under `docs/plans/`.
