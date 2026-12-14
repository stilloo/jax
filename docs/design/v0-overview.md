# jax v0: the shape of it

*A readable companion to `v0.md`, which is the rule book. This document
explains what v0 is and how it flows. Where the two disagree, `v0.md` wins.*

*Historical: this describes v0, before resident reviewers, the light
path and plain-PR mode. For how jax works today, read
[How jax works](../how-jax-works.md).*

*Naming: v0.1 was the core (the store and the rules, proven against fakes).
v0 is the first version that runs real agents. v0.2 is the first real
feature jax builds for itself.*

---

## 1. What jax is

jax is a small factory for software features. You freeze a spec; jax turns
it into tickets, hands tickets to AI workers running in terminal tabs,
collects their pull requests, has them reviewed by judges of a different
model family, and tells you when a PR is ready. You answer questions when a
worker gets stuck and you click merge. Everything else runs on a two-minute
timer with nobody at the keyboard.

Three ideas hold it together:

- **One store, one write path.** A SQLite file per repository holds every
  ticket, claim, question, review and verdict. Every change goes through one
  `jax` command that checks who is asking and what state things are in. The
  agents never touch the file; they run `jax` like you do.
- **Agents are told, not trusted.** A worker learns its job by running
  `jax whoami`. It reports progress by running `jax req …`. jax checks the
  claim number, the spec version and the owner on every request, and refuses
  anything stale. Doing something only you may do is recorded as a
  violation, and the exit gate for v0 is a day with zero of them.
- **Everything outside the rules is a plugin.** Where agents run (Rex tabs)
  and where code lands (GitHub, or a plain bare repo) are small separate
  programs that jax calls with JSON. The core never knows about Rex or
  GitHub.

What v0 adds to the v0.1 core: the real Rex runtime, hooks that tell jax an
agent is alive, the forge plugins, the dispatcher agent and its role file,
the full timer pass (liveness, stops, nudges, the dispatcher's wake-up), and
the commands to start, stop, watch and message agents.

---

## 2. The cast

```
                 you (terminal)
                 freeze spec · answer questions · click merge
                        │
   ┌────────────────────┼─────────────────────────────┐
   │                    ▼                              │
   │   jax CLI ──── SQLite store ──── export (git)    │   one machine
   │     ▲   ▲            ▲                            │
   │     │   │            │ every 2 min                │
   │  workers │        timer tab: `jax pass`           │
   │  (Rex)   │                                        │
   │          dispatcher (Rex)  ──spawns──▶ judges     │
   │                                        (short-lived)
   └───────────────────────────────────────────────────┘
          │ runtime plugin              │ forge plugin
          ▼                             ▼
      Rex session                 GitHub, or a bare git repo
```

- **You.** The only human. You own the spec, the reserved decisions, and
  the merge click. jax shows you one list, `jax needs-you`, and nothing
  else needs your attention.
- **Workers** (two in v0: one Claude Code, one Codex). Each lives in its
  own Rex tab, gets tickets one at a time, works in a git worktree made for
  that ticket, pushes a branch, opens a PR, and reports `done`.
- **The dispatcher** (Claude Code in a Rex tab). Reads `jax needs-you`,
  answers what it can from past decisions, runs review rounds by spawning
  judges, replans when a review stalls, and never answers a question you
  reserved for yourself.
- **Judges.** Short-lived `codex exec` and `claude -p` runs the dispatcher
  launches for each review. At least one must be from a different model
  family than the worker who wrote the code.
- **The timer.** A shell loop in its own tab that runs `jax pass` every
  two minutes. The pass is the only thing that acts without being asked.
- **The store.** `$JAX_HOME/stores/<repo>/jax.db`, plus an `export/`
  folder next to it that the pass rewrites as readable markdown and a
  JSONL snapshot after every run, committed to a small git repo.

---

## 3. What is on disk

```
$JAX_HOME/
  config.toml                      agents, runtime, forge, timer interval
  bin/jax                          the binary the factory runs
  trust.json, trust.lock           what jax added to your CLI configs
  stores/<key>/
    jax.db                         the store
    pass.lock                      one pass at a time
    export/                        markdown + snapshot.jsonl, a git repo
    spec/v1.md, v2.md …            every frozen spec version
    roles/worker.md, dispatcher.md the instructions agents read first
    hooks/claude.json              hook settings handed to Claude Code
  homes/<key>/<agent>/             where each agent starts; Codex finds
                                   its hooks in .codex/hooks.json here
  worktrees/<key>/T-3-c2/          one worktree per ticket claim
```

`<key>` identifies the repository the store belongs to. Your own clone of
the repo is never touched; workers push to its remote, and jax reads that
remote to know where a claim's branch starts.

---

## 4. A ticket's life

This is the main flow. Everything else exists to keep it moving or to stop
it safely.

```
 spec frozen ──▶ tickets added ──▶ open
                                     │ pass assigns to an idle worker
                                     ▼
                      worktree created, doorbell rung
                                     │ worker: jax whoami, cd, work
                                     ▼
                                in progress ──── jax req needs-user ──▶ waits for you
                                     │ worker: push, open PR,            │ you answer
                                     │ jax req done --sha --ref          ▼
                                     ▼                             back to work
                                   done ◀──────────────────────────┐
                                     │ dispatcher: review rounds   │ CI red: fix and
                                     │ you or dispatcher: jax ready│ resubmit done
                                     ▼                             │
                             on your needs-you list ───────────────┘
                                     │ you click merge
                                     ▼
                   pass sees it landed ──▶ merged, dependents unblocked,
                                           worktree removed
```

Step by step:

1. **You freeze a spec.** A markdown file with numbered requirement lines.
   jax stores it as version 1. Later changes are proposals; accepting one
   makes version 2, and every ticket the change affects becomes stale.
2. **Tickets are added**, by the dispatcher or by you, from a small TOML
   file: id, title, body, which spec lines it owns, which tickets it depends
   on, a size. jax checks that every spec line has exactly one owner.
3. **The pass assigns.** Each idle worker gets the oldest open ticket whose
   dependencies have all merged. Assignment creates a **claim**: claim 1 of
   T-3 is `T-3/c1`, with its own branch `jax/T-3-c1` and worktree. Then jax
   rings the worker's doorbell: "T-3 assigned, claim 1; run jax whoami".
4. **The worker starts.** It runs `jax whoami`, which tells it its tickets,
   the worktree paths, the spec version to read and whether anything is
   stale. It `cd`s into the worktree and runs `jax req start T-3 --claim 1`.
5. **The worker asks when it must.** `jax req needs-user T-3 --claim 1
   "which auth library?" --option … --option …` parks the ticket and puts
   the question on your list. Your answer goes back as a doorbell with the
   text, and the ticket returns to where it was. Your choice is also written
   to the taste ledger, so the dispatcher can answer the same kind of
   question next time.
6. **The worker finishes.** It pushes, opens a PR, and runs `jax req done
   T-3 --claim 1 --sha <head> --ref 42`. The ref is opaque to jax: a PR
   number on GitHub, a branch name on a bare repo.
7. **The dispatcher reviews.** It spawns judges, collects their findings,
   and records a round with `jax review`. Open findings go back to the
   worker as a message naming the ticket. Rounds continue until a round has
   no blocking findings (accepted) or the stall rule fires (section 8).
8. **The gate.** `jax ready T-3` runs six checks (section 9). On pass, the
   ticket appears under "Ready to merge" on your list, and on GitHub the
   commit gets a `jax/ready` status.
9. **You click merge.** On GitHub that is the merge button. On a bare repo
   it is a merge in a clone pushed to `main`.
10. **The pass notices.** The forge plugin reports the ref as landed; jax
    marks the ticket merged, unblocks tickets that depended on it, rings
    the owners of other finished PRs to merge `main`, and removes the
    worktree. If the ticket landed without a passing gate on that head,
    that is recorded as a violation: GitHub is the truth, but it was not
    supposed to happen.

---

## 5. When you are needed

`jax needs-you` is your whole interface while the factory runs. It lists:

- **Questions** from workers, oldest first, urgent ones on top, with the
  options they offered.
- **Spec proposals**: a worker or the dispatcher wants to change the spec.
  You accept (`jax spec accept N-7`, a new version) or reject with a reason.
- **Stalls**: a review that is not converging. The dispatcher usually acts
  first (reassign, split the ticket); you see it in case it does not.
- **Agents that look dead**, closed PRs, old claims that merged by
  accident: things that need a decision, not work.
- **Ready to merge**: tickets whose gate passed at their current head.
- **Config changes** waiting to take effect.

You answer with `jax answer N-7 "the second option" --why "…"`. The dispatcher
can answer too, but only when it can cite a source: a taste rule you
promoted earlier, or a named line in the spec. It never answers a question
on your reserved list.

```
$ jax needs-you
N-7 question T-3 [urgent]
  Which auth library? 1. passport  2. hand-rolled JWT
N-9 proposal T-5
  Add [S-12] rate limiting to the spec (see patch)
Ready to merge:
  T-2 #41 at 9f3c1a  (gate passed 11:42)
```

---

## 6. How agents learn things

Agents have no memory jax can rely on. They may be restarted at any time
and start empty. So jax never tells an agent anything it cannot re-ask for.

- **Doorbells.** Short typed messages into the agent's terminal: "T-3
  assigned, claim 1; run jax whoami", "N-7 answered for T-3: passport",
  "spec v2, reread", "T-5: checks red, fix in …". A doorbell is a pointer,
  never the content. Both CLIs queue typed input while they work, so a
  doorbell rung mid-turn is read at the end of the turn. jax records when
  each doorbell was delivered and, from the agent's hooks, when it was
  actually read.
- **`jax whoami`.** The full briefing, available at any moment: name,
  tickets with claim numbers and worktree paths, the current spec version
  and its path, which tickets are stale and since which version, a pending
  stop, unread messages, and the list of decisions reserved for you.
- **Role files.** The first doorbell an agent ever gets is "You are
  worker-1 in jax. Read roles/worker.md, then run jax whoami." The worker
  role says: run `whoami` first and before every push, `cd` into the
  worktree it names, pass `--claim` on every request, ask with `req
  needs-user` and stop that thread, never guess a reserved decision, never
  touch the store or another claim's worktree. The dispatcher role carries
  your judge flow: how many judges, which lenses, which models, and that
  findings are unioned and verified, never voted on.
- **Messages.** `jax send worker-2 "…" --ticket T-5` for peer messages, read
  with `jax inbox` on startup and when idle.

---

## 7. How jax knows an agent is alive

Two sources, and jax uses both:

- **Hooks.** Both CLIs can run a command on events: session start, prompt
  submitted, before and after each tool call, turn ended. jax installs
  hooks that run `jax __hook <event>`, which writes a log row and updates
  the agent's "last seen" fields. Claude Code gets them through a settings
  file jax passes on the command line; Codex reads them from a hooks file
  in the agent's home. Hooks are also how jax knows a doorbell has been
  read: the next "prompt submitted" after delivery.
- **Runtime status.** The Rex plugin reports whether the process is still
  there (exited is always detectable) and, for Claude Code, whether it is
  working or idle. Codex does not report that, so for Codex "idle" means
  "last hook was turn ended".

What the pass does with it, every two minutes:

| Situation | What happens |
|---|---|
| Agent process gone | Respawn it with the same name. Doorbells it never read are queued again. Three restarts in an hour: stop respawning, put a "dead" item on your list. |
| Working a ticket, no hook for 15 min (2 h if a tool call is running: builds are slow) | Restart it. If still silent 15 min later, "dead" item. |
| Working a ticket, no push for an hour | Doorbell asking for status. Another silent hour: an "over time" item. |
| Ticket has used more than its size allows (s 2 h, m 4 h, l 8 h) | "Over time" item, once per claim. |
| Idle and holding an assigned ticket it has not started, or a stale one | A reminder doorbell, at most every 15 min. |
| The laptop slept (pass gap of three intervals) | Clocks restart; nothing is blamed on the agent. |

---

## 8. Reassignment, stalls and stops

**One worktree per claim.** When T-3 moves from worker-1 to worker-2, that
is claim 2: a new branch `jax/T-3-c2` starting at claim 1's last pushed
commit, in a new worktree. Claim 1's worktree and number are now stale.
Anything worker-1 later tries under claim 1 is refused, and if worker-1's
old PR merges anyway, jax records a violation and tells the dispatcher. So a
confused old owner cannot land work on top of the new one.

**Stalled reviews.** A review stalls when it is not converging: three
rounds in a row with no fewer blocking findings, a finding that was fixed
and is open again, or a new high-severity finding appearing after two clean
rounds. On a stall the ticket is blocked, a "stalled" item lands on the
list, and the owner gets "review of T-3 stalled; stop work on T-3". The
dispatcher replans: reassign, or split the ticket into new ones that replace
it.

**Stopping an agent that is on the wrong thing.** A doorbell is read at the
end of the current turn, which may be too late when the agent is pushing to
a ticket it just lost. So jax sometimes stops the process: on the next pass,
if the agent is still active and still working on that ticket, the runtime
kills it and the following pass respawns it fresh; `whoami` rebriefs it.
"Working on that ticket" means: the ticket is in progress under it, or the
last doorbell it actually read sent it there, or it has read no ticket
doorbell since it was spawned. When in doubt jax stops; a needless stop
costs one respawn, a missed one lets lost work continue.

---

## 9. The ready gate

`jax ready T-3` prints six lines, pass or fail with a reason, and exits 0
only if all pass:

1. **Claim and ref current**: the ticket is done and has a ref.
2. **Head current**: the PR's head is the one `req done` reported. A push
   after `done` needs a new `done`.
3. **Spec current**: no spec version since then lists this ticket.
4. **Review accepted**: the latest round for this claim is accepted, under
   the current spec version. Commits since the reviewed head are reported
   ("3 commits since review") but do not fail the check.
5. **Cross-family**: that round's judges include a family other than the
   worker's.
6. **Checks green**: on GitHub, CI passed and the PR is mergeable. On a bare
   repo there are no checks, so this always passes.

Passing writes a gate row the merge check later compares against, and asks
the forge to record the verdict: on GitHub a `jax/ready` commit status and a
"Produced by jax, ticket T-3, spec v2" line in the PR description.

---

## 10. Where code lands: the forge

jax asks three questions about a ref and does not care who answers:

| jax asks | GitHub plugin | bare-repo plugin |
|---|---|---|
| Has this landed? | `gh pr view`: merged, closed, or open, and the current head | is the pushed head an ancestor of `main`? gone without landing means closed |
| Are the checks green? | CI results and mergeability | "no checks": green |
| Record the verdict | commit status + PR description line | nothing |

The GitHub plugin runs `gh` under its own login (`GH_CONFIG_DIR` in the
config), so jax's GitHub identity is a setting, separate from your shell's.
A closed PR is not the end: jax keeps watching it (it may reopen, or a new
PR may replace it) and puts one "ref closed" item on the list for the
dispatcher.

The v0 exit day runs on a bare repo on your disk, so nothing touches GitHub
until you want it to.

---

## 11. The pass, in order

`jax pass`, every two minutes, holding a lock so two never overlap. Each
step is its own transaction: a crash mid-pass leaves a valid store and the
next pass finishes the job.

1. **Merges.** Ask the forge about every unresolved ref. Landed: mark
   merged, unblock dependents, ring other finished owners to merge `main`,
   remove the worktree. Closed: an item for the dispatcher. Red checks on a
   finished ticket: ring the owner once per head.
2. **Repairs.** Create any worktree that should exist and does not. Deliver
   doorbells that are still queued, giving up after five failed attempts;
   an agent with no live process is not attempted at all.
3. **Agents.** Ask the runtime about each one; spawn any that should be
   running and is not; re-stop any that should be stopped and is not.
4. **Pushes.** Note each in-progress branch's new head.
5. **Hung.** Restart agents that went silent while working.
6. **Progress.** Ask silent owners for status; escalate to an item.
7. **Stops.** For each agent with a pending stop, decide once (section 8),
   then clear it.
8. **Nudges.** Remind idle owners of unstarted or stale tickets; expire
   unanswered messages.
9. **Over time.** Count working time against ticket size.
10. **Assign.** Give idle workers the oldest ready open ticket.
11. **Wake the dispatcher.** One doorbell listing new items.
12. (v0.2: urgent items go to a channel immediately.)
13. **Export.** Rewrite the readable export and the snapshot, commit it.

---

## 12. Starting, stopping, watching

```
jax up            mark every configured agent "running", start the timer tab;
                  the next pass spawns them
jax down          mark them stopped, stop them, release trust entries
jax stop worker-2 / jax start worker-2
jax peek worker-2 --lines 40      the last screen lines, secrets redacted
jax send worker-2 "…" / jax inbox
jax list                          who exists, who is busy, who is idle
jax whoami                        what jax thinks you are (as a human: name,
                                  spec version, reserved decisions)
```

The config is one TOML file:

```toml
runtime = "rex"
forge = "github"                  # or "git" for a bare repo
pass_every = "2m"
[forge_env]
GH_CONFIG_DIR = "~/.jax/gh"       # jax's own gh login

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
cli = ["codex", "--dangerously-bypass-approvals-and-sandbox"]
family = "openai"
```

Change a model or a CLI flag and jax notices on the next pass, records it,
shows it on your list, and applies it at that agent's next spawn. A role
change waits until the agent holds no tickets.

---

## 13. Safety and trust

- **Workers run with permission prompts off.** A worker that is waiting on
  a prompt looks exactly like a hung one, and nobody is there to answer. So
  Claude runs with `--dangerously-skip-permissions` and Codex with
  `--dangerously-bypass-approvals-and-sandbox`; jax adds
  `--dangerously-bypass-hook-trust` for Codex because the hooks are jax's
  own. The agents' safety comes from the rules jax enforces on every
  request, not from prompts.
- **jax edits your CLI config, carefully.** Both CLIs ask "trust this
  folder?" on first launch in a new directory. jax pre-answers that for each
  agent's home by adding an entry to `~/.codex/config.toml` and
  `~/.claude.json`: parsed and rewritten, never appended, under one lock for
  the whole machine, with a record of what was there before. `jax down`
  removes only what jax added.
- **Violations are counted, not prevented.** A human running a dispatcher
  command, a worker touching a ticket it does not own, a PR merging without
  a passing gate: each is allowed where it must be and recorded in the log.
  The exit day requires zero.
- **The export is not authority.** Lose the export and you lost nothing;
  lose `jax.db` and you restore from the last snapshot, by hand in v0.

---

## 14. When v0 is done

In this order, each with a pass/fail answer:

1. **Drill 3 again, with liveness on.** The needs-user round trip, now with
   the fake runtime's scripted agents firing hooks and the pass's hung,
   progress and over-time rules running on a test clock.
2. **`jax runtime check rex`.** Spawns a small echo program through the real
   Rex plugin and checks: prompt within 30 s, a doorbell echoed back, the
   same name gives the same tab, status reported, stop kills the process and
   its child, a doorbell sent while busy is seen after the turn.
3. **`jax forge check git`.** The bare-repo plugin against a scratch repo:
   open, landed, closed.
4. **The unattended day.** A bare fixture repo on your disk, a spec, a
   handful of scripted tickets, `jax up`, and nobody at the keyboard. Real
   Claude and Codex workers, the real dispatcher, real judges. You answer
   questions if they come and merge in a clone when the list says ready.
   Pass: every ticket merged, zero violations.
5. **`jax forge check github`**, once jax's own GitHub account exists: the
   same open/landed/closed check against a throwaway private repo, deleted
   afterwards.

---

## 15. Deliberately not in v0

A Telegram channel and schedules (v0.2). Cold-resume of a half-finished
feature across a reboot (v0.2's drill). Running on more than one machine. A
merge queue. Workers claiming their own tickets. A spend cap. A dashboard.
Replacing your issue tracker. Any attempt to detect a human typing into a
worker's tab.

---

## Glossary

- **Claim**: one assignment of one ticket to one worker; `T-3/c2` is the
  second time T-3 was assigned. Each claim has its own branch and worktree.
- **Doorbell**: a short message typed into an agent's terminal, pointing it
  at something to run.
- **Forge**: the plugin that knows where code lands (GitHub, or a bare git
  repo).
- **Gate**: `jax ready`, the six checks a PR must pass to appear as ready.
- **Needs-you**: your list.
- **Pass**: one run of the timer's work, every two minutes.
- **Ref**: what the forge calls a landing: a PR number, or a branch name.
- **Runtime**: the plugin that knows how to run and talk to agents (Rex).
- **Stale**: a ticket whose spec lines changed since its owner last read
  the spec; requests on it are refused until the owner rereads.
- **Taste ledger**: the record of your judgment calls, so the dispatcher can
  answer the same kind of question next time.
- **Violation**: an allowed-but-not-supposed-to-happen event, counted.
