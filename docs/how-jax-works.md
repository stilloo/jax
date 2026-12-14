# How jax works

This page explains what jax is, who does what, and what happens between
"here is an idea" and "it is merged". For installing and configuring jax,
see the [README](../README.md). For the exact rules, see the design
documents under [`design/`](design/).

## What jax is

jax runs a small software team made of AI coding agents. You bring an idea
and make the decisions; the agents write the spec, build the code and review
each other's work; you merge.

jax itself is not an agent. It is a command-line program plus one SQLite
file per repository (the **store**). The store holds who owns which
ticket, which spec version is current, which questions are waiting for you,
how each review went, and whether a change is ready to merge. Agents do
their work by running `jax` commands, just as you do, and jax checks every
command against the rules before it records anything.

Three ideas hold it together:

- **One store, one write path.** Every change of state goes through a `jax`
  command that checks who is asking and whether the request still makes
  sense. Agents never edit the store directly.
- **Agents are told, not trusted.** Agents can be restarted at any moment
  and remember nothing. So jax never relies on an agent's memory: an agent
  learns its current job by running `jax whoami`, and every request it makes
  carries a claim number that jax checks. A request from an agent that has
  lost the ticket is refused.
- **You keep the decisions.** Choosing the process, freezing a spec,
  answering reserved questions and (on the full path) merging are yours.
  Everything else runs on a timer with nobody at the keyboard.

## Who is involved

```
                         you
                          │  jax send / jax answer / jax spec freeze / merge
                          ▼
   ┌──────────────── jax (CLI + store) ────────────────┐
   │  checks every request, records it, rings          │
   │  doorbells, runs the pass every couple of minutes │
   └──┬────────────┬──────────────┬──────────────┬─────┘
      │            │              │              │
  architect    dispatcher      workers       reviewers
  shapes the   answers what    build one     judge specs
  idea into a  it can, runs    ticket each,  and code, one
  spec and     code reviews,   in their own  model family
  tickets      checks the gate worktree      each
```

Each agent is a Claude Code or Codex session running in its own Rex
terminal tab.

| Role | What it does |
|---|---|
| **Architect** | Turns your idea into a spec. It asks you questions in batches, has the spec reviewed, hands it to you to freeze, and cuts it into tickets. |
| **Dispatcher** | Reviews finished tickets and combines the reviewers' verdicts. It answers questions it can back with a rule you set earlier, and checks that a ticket is ready to merge. It never answers a decision you reserved. |
| **Worker** | Builds one ticket at a time on its own branch and worktree, pushes, opens a PR (on GitHub) and reports done. Fixes review findings and resubmits. |
| **Reviewer** | Judges a spec or a change it is assigned, from one model family's point of view. Read-only: it never edits or pushes. |
| **You** | Give ideas, answer questions, choose light or full, freeze specs, merge. |

Reviews always draw judges from at least two model families (for example
Claude and OpenAI), so a mistake one family tends to make is likely to be
caught by the other.

## The life of an idea

```
idea ──▶ shaping ──▶ questions ──▶ spec review ──▶ freeze ──▶ tickets
                     (you answer)                  (you)
                                                                │
merged ◀── you merge* ◀── ready gate ◀── code review ◀── build ◀┘
                                         (findings go back to the worker)
          * on the light path the pass merges for you
```

1. **You send an idea.** `jax send architect "add due dates to tasks"`.
2. **Shaping.** The architect clones the repository, works on a branch
   `jax/idea-<slug>`, and drafts a frame and a spec under
   `docs/design/<slug>/`.
3. **Questions.** The architect asks you questions in batches; they show up
   in `jax needs-you` and you reply with `jax answer`. For a small idea, the
   first batch asks you to choose the **light** or **full** process (see
   below). Plain answers like `1` (all recommended) or `1a 2b` work.
4. **Spec review.** Reviewers from each family judge the spec. The
   architect folds their findings in until nothing blocking remains.
5. **Freeze.** The architect hands the spec over and you freeze it with
   `jax spec freeze <file>`. The frozen spec becomes version `v1` (later
   changes make `v2`, `v3` and so on). The tickets are recorded at the
   same moment.
6. **Build.** On each pass, jax gives every idle worker the oldest open
   ticket whose dependencies have merged. The worker gets its own branch and
   worktree, builds, pushes and runs `jax req done`.
7. **Code review.** The dispatcher sends the change to reviewers. If a round
   finds problems, jax tells the worker straight away and lists the findings
   in the worker's `jax whoami`; the worker fixes them and resubmits. This
   repeats until a round finds nothing blocking.
8. **Ready gate.** `jax ready <ticket>` checks that the reviewed head is the
   current head, the spec has not changed under it, a different model family
   reviewed it, and CI is green. A ticket that passes is listed under
   "Ready to merge" in `jax needs-you`.
9. **Merge.** You merge the PR (or, on the light path, the pass merges it
   when it can fast-forward). The next pass notices, marks the ticket
   merged, unblocks the tickets that depended on it and removes its
   worktree.

### Light and full

| | Light | Full |
|---|---|---|
| For | Small, clear ideas | Anything larger or riskier |
| Spec review | One round, one judge per family | A question panel, several rounds, extra review passes |
| Tickets | One ticket that carries its own verification | Several tickets plus a final verification ticket |
| Merge | The pass merges a ready ticket itself | You merge |

You always choose; neither the architect nor the dispatcher may pick the
process for you.

### More than one idea

Send a second idea while one is open by starting it with `idea:`:

```sh
jax send architect "idea: add tags and search"
```

The architect keeps it in a queue until the current idea's spec is frozen,
then starts shaping it while the workers build the first one.

### How long it takes

From a real run with a six-agent factory, two small ideas on the light
path:

| Step | Idea 1 | Idea 2 |
|---|---|---|
| Questions answered | 3 min | 4 min |
| Spec frozen | 10 min | 13 min |
| Merged | 14 min | 16 min |

Most of the time goes into shaping and reviewing the spec. Building and
reviewing a small ticket took a few minutes.

## What you do

`jax needs-you` is your main screen. It lists everything waiting on you:

- **Questions** from the architect or a worker, with the options they
  offered. Answer with `jax answer N-7 "<text>"`. Your answer is remembered,
  and the dispatcher can later answer the same kind of question by citing it.
- **Spec proposals**: an agent wants to change the frozen spec. Accept with
  `jax spec accept N-9` or reject with `jax spec reject N-9 "<why>"`.
- **Handover**: a spec ready to freeze.
- **Stalls**: a review that is not converging.
- **Agents that look dead**, and other things that need a decision.
- **Ready to merge**: tickets that passed the gate.

Other everyday commands: `jax list` (agents and tickets), `jax peek <agent>`
(an agent's screen), `jax send <agent> "<text>"`, `jax up` and `jax down`.
The [README](../README.md#7-your-commands) has the full table.

## What jax does on its own

**Doorbells.** When something changes for an agent (a ticket assigned, a
question answered, review findings to fix), jax types a one-line message
into its terminal, such as `T-3 assigned, claim 1; run jax whoami`. A
doorbell is only a pointer; the details always come from `jax whoami`, so
an agent that restarts loses nothing.

**The pass.** Every couple of minutes (`pass_every`), a timer runs
`jax pass`. In order, it:

- merges ready light-path tickets and notices merged PRs;
- repairs missing worktrees and delivers queued doorbells;
- starts agents that should be running and restarts ones that died or went
  silent;
- hands review requests to idle reviewers;
- notes new pushes, asks silent workers for status and reminds idle ones;
- stops an agent that is still working on a ticket it lost;
- counts working time against each ticket's size;
- assigns open tickets to idle workers;
- wakes the dispatcher with anything new;
- writes a readable markdown export of the store.

Each step is its own transaction, so a crash leaves the store valid and the
next pass finishes the job.

**Claims.** When a ticket moves from one worker to another, the new owner
gets claim 2 with a new branch and worktree, starting from claim 1's last
push. Anything the old owner sends under claim 1 is refused, so a confused
agent cannot land work over the new one.

**Stalls.** A code review stalls when it is not converging, for example
when three rounds in a row do not reduce the blocking findings. The ticket
is blocked, the worker is told to stop, and a stall item goes to the
dispatcher and to you.

## Three ways to run it

- **Full factory.** Architect, dispatcher, workers and reviewers. You
  start from an idea.
- **Light path.** The same factory, with you choosing "light" for a small
  idea. Fastest from idea to merge.
- **Plain PRs.** The spec was written and approved elsewhere. Run without
  an architect, import the spec and tickets with
  `jax spec freeze <spec> --tickets <tickets.toml>`, and jax builds and
  reviews them so the PRs look like ones you opened by hand: your branch
  names, your git identity, nothing on the forge that mentions jax. See
  [README section 8](../README.md#8-ship-work-approved-elsewhere-as-plain-prs).

## Keeping agents honest

- Agents run with permission prompts off, because nobody is at the keyboard
  to answer them. The safety comes from jax refusing requests that break
  the rules, not from the prompts.
- jax checks who runs each command. An agent running a command only you may
  use (such as `jax spec freeze`) is refused. When you run a command meant
  for agents (such as `jax req done`), jax runs it but records a violation,
  so manual fixes stay visible.
- Reserved decisions, the light or full choice, spec freezes and probe
  approvals always come to you, even when a rule seems to match.
- With `isolate_user_config = true`, agents run under jax's own Claude and
  Codex profiles, so your personal instructions and skills do not leak into
  their work.
- Every message, review round, finding and state change is a row in the
  store, so you can always reconstruct who told whom what, and when.

## Glossary

- **Store**: the SQLite file (`~/.jax/stores/<repo>-<hash>/jax.db`) that
  holds the factory's state for one repository.
- **Spec**: the frozen description of what to build, with numbered
  requirements `[S-1]`, `[S-2]` and reserved decisions `[R-1]`. Each change
  makes a new version.
- **Ticket**: one piece of work (`T-3`) that owns some spec requirements and
  may depend on other tickets.
- **Claim**: one worker's turn at a ticket, numbered. A new owner means a
  new claim, branch and worktree.
- **Item**: anything waiting on a decision (`N-7`): a question, proposal,
  handover or stall.
- **Doorbell**: a one-line message jax types into an agent's terminal,
  pointing it at `jax whoami`.
- **Pass**: the timed loop that keeps the factory moving.
- **Review round**: one set of verdicts on a spec or a change. `continue`
  means findings must be fixed; `accepted` means done.
- **Ready gate**: the checks `jax ready` runs before a ticket is listed as
  ready to merge.
- **Taste rule**: an earlier answer of yours that the dispatcher may cite to
  answer a similar question.
- **Reserved decision**: a question only you may answer.
- **Forge**: where code lands. `github` (PRs) or `git` (branches on any git
  remote).
- **Runtime**: what runs the agents' terminals. Today that is Rex.
