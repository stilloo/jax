# Factory drills

Run `make drills` from the repository root. Each test builds `jax`,
`jax-runtime-fake`, both forge backends, and the fake `gh` from the current
tree into its own temporary `bin/`, first on `PATH`. Every drill uses a fresh bare origin,
clone with one commit and a spec, `JAX_HOME`, runtime scenario, and PR state.
The config uses the GitHub forge, fake runtime and test clock, with a
dispatcher and two workers: worker-1 is claude, worker-2 is openai.

Human commands run from the clone, outside agent homes and claim worktrees.
Dispatcher commands run from its home; worker commands run from their claim
worktree. `JAX_AGENT` is absent except on `JAX_AGENT=timer jax pass`.
Only the pass creates runtime handles. Store assertions use SQLite in
read-only mode; setup and transitions use the built CLI. PR creation pushes
an actual branch to the bare origin and records it in fake `prs.json`.
Merging changes that PR's state to `MERGED`, representing the human merge
click, and the pass detects it.

Every drill must have **zero violation log rows**, zero failed side effects,
and no failed fake scenario. Drill 6's missing-`role_file` store is the one
exception: it expects exactly the failed spawn's side-effect row. The dispatcher creates tickets, assigns work,
and submits reviews, so these actions do not count as human violations.
The separate `TestRoleDoorbellPrecedesHumanAssignment` regression deliberately
makes one human `assign` write and asserts exactly its counted violation;
it verifies the role doorbell arrived first in the fake runtime event log.
The fake proves state and ordering rules; these tests do not model real
agent timing or hosted GitHub behavior. Cold resume is outside these drills.

## Drill 2: two workers, one ticket

Test: `TestDrill2ReplacedClaim`.

1. Freeze the spec, spawn all agents through the timer pass, and create two
   tickets through the dispatcher.
2. Assign T-1 to worker-1. Its assignment doorbell triggers `req start` in
   claim 1's worktree. Commit `first.txt`, push the branch, and open PR 17.
3. Reassign T-1 to worker-2. Its doorbell starts claim 2. Verify claim 2's
   recorded base equals the first pushed head, and worker-1 has
   `stop_for = T-1/c1:lost`.
4. From the replaced claim's worktree, attempt `req done --claim 1` and
   require exit 3. Commit and push `late.txt` on the old branch afterward.
5. Remove claim 2's worktree through `git worktree remove` from the clone,
   then run the timer pass to repair it. Verify the recreated worktree's
   HEAD equals the recorded first pushed head, contains `first.txt`, and
   does not contain `late.txt`. Complete claim 2 with PR 18.
6. Run `ready 17`: numeric 17 is a ticket selector with no done ticket, so
   checks 1–5 fail and check 6 is skipped (exit 3). Run `ready T-1` and
   require checks 1–2 to pass for current ref 18. Run the timer pass and
   verify the old stop flag was cleared with one applied stop log row.
7. Finish worker-1's other assignment, then reassign T-1 back to worker-1
   as claim 3 and start it from the new worktree. From its claim-1 worktree,
   attempt `req done --claim 1` again. Require exit 3 and compare complete
   ticket/assignment snapshots to verify neither changed.
8. Complete T-1 from the claim-3 worktree with PR 20. Require success and
   verify both current completion and the claim-3 assignment record PR 20.

**Pass:** obsolete-owner and same-owner stale-claim requests are refused;
claim 2 repairs from its recorded base after a late push; readiness selects
the current ticket ref and refuses a missing ticket; the stop flag is
cleared and logged; current claim 3 completes
successfully. All checks must hold.

## Drill 3: needs-user round trip

Test: `TestDrill3NeedsUserRoundTrip`.

1. Spawn agents through the timer pass, create tickets, and assign T-1 to
   worker-1. Its doorbell scenario starts work and raises `needs-user`
   with a question and two choices.
2. Verify T-1 is `needs_user` and the question and choices appear in
   `needs-you --json`. Prepare its PR branch and fake PR record.
3. Advance the test clock ten minutes. From the human cwd, answer the
   question with an explanation for the taste ledger.
4. The answer's owner doorbell must contain the answer text. That doorbell
   triggers the next fake scenario step in the worktree: `req start`, then
   `req done`. The harness issues no resume or nudge command.
5. Inspect the store and runtime event log: the item is answered, a taste
   row records the question/answer/explanation, completion belongs to
   worker-1, and the answer doorbell precedes its successful scenario run.
   There must be no human command between the answer and that completion.
6. Verify the answered question is absent from `needs-you --json`.

**Pass:** the question is listed, answered, recorded in taste, and resumed
successfully by the doorbell scenario with no intervening human command.

## Drill 3 liveness

Test: `TestDrill3Liveness`, using the fake runtime and test clock.

1. An assignment doorbell starts T-1. Scripted `pre_tool` and `post_tool`
   hooks record activity under worker-1's identity. Refresh the hook ten
   minutes later, then pass at twenty minutes: no restart or dead item.
2. At sixteen minutes since the last hook, pass again. Require a hung
   restart, a runtime stop before the replacement spawn, and the unconsumed
   assignment replayed after the replacement's role doorbell. Its second
   `req start` must succeed with `no-op`.
3. Keep the replacement alive with hooks while the assignment has no push
   for over an hour. Across two passes, require exactly one status doorbell
   naming T-1, with `outbox.ticket = 'T-1'`.
4. Verify every scripted step ran, with zero violations, dead items, failed
   side effects, or fake-scenario failures. The drill uses a ten-minute pass
   interval so its deliberate time advances do not look like laptop sleep.

**Pass:** fresh hooks preserve the session, silence retires it and replays
work, and an alive owner with no push receives one ticket status request.
`TestDrill3NeedsUserRoundTrip` continues to test the question/answer path.

`TestForgeCheckGit` separately runs the built `jax forge check git` against
scratch local repositories. It requires exit 0 and all five contract checks
to print `PASS`, without network access.

## Drill 4: forced stall

Test: `TestDrill4ForcedStall`, with independent plateau and recurrence cases.

Under the design's unresolved-count rule (§9), the plateau stalls at round
3 and round 4 is refused. The recurrence variant stalls at round 2 and
meets the framing's “two rounds” wording.

1. Spawn agents, create tickets, and assign T-1. Its doorbell starts work;
   complete the claim and prepare its PR.
2. For the plateau case, submit two rounds with the same two open medium
   findings. Both must continue. Submit the same findings in round 3;
   unresolved counts are 2,2,2 and the verdict must be `stalled`.
3. In a fresh fixture, submit a fixed F-1 and open F-2 in round 1. Reopen
   F-1 and fix F-2 in round 2. Counts are 1,1, but recurrence must stall
   immediately in round 2.
4. In both cases, verify T-1 is `blocked` with completion fields retained,
   one open stalled item appears in `needs-you --json`, and the owner's
   stall doorbell is delivered.
5. Attempt a round-4 review. Require exit 3 because the ticket is blocked,
   and verify no further review round was stored.

**Pass:** the plateau stalls at round 3, recurrence stalls at round 2,
blocking and notification persist, and further review is refused.

## Drill 5: spec amendment round trip

Test: `TestDrill5SpecAmendment`, with GitHub and git variants. The git
variant uses ref `jax/T-1-c1` in each completion request, checks `ready`
rows by ref, and merges by fast-forwarding `main` in a second clone and
pushing it to the bare origin. The same gate, amendment and cleanup
assertions run for both forges.

1. Spawn agents, create tickets, and assign T-1 and T-2 to their respective
   workers. Assignment doorbells start both claims. Commit a change on T-1,
   complete it with `req done --ref 17`, accept a
   cross-family review at spec version 1, and verify `ready T-1` passes.
2. From worker-1's worktree, propose a patch naming only T-1. From the human
   cwd, accept it. Verify version 2 lists only T-1 as affected.
3. Check each owner's `whoami`: T-1 is stale at version 2; unlisted T-2
   remains fresh. T-1's `req start` and `req done` must both exit 3 until
   its owner confirms `req reread --version 2`.
4. Reread, restart, and resubmit completion at version 2. Run `ready T-1`:
   check 4 alone must fail because the retained version-1 review is obsolete.
5. Accept the next review at version 2. Require `ready T-1` exit 0 with all
   six checks passing and the ref listed under `ready` in
   `needs-you --json` (numeric ref 17 also has `pr: 17` in `ready_prs`).
6. Mark PR 17 merged and run the timer pass. Verify T-1 is `merged`, the
   assignment records the detected merge, its clean worktree is removed,
   and no `merged_ungated` violation exists.

**Pass:** staleness affects only the named ticket, requests require reread,
the old review fails the gate, the new review passes, and the gated merge
is detected without a violation.

## Drill 6: front door

Test: `TestDrill6FrontDoor`, one named sub-test per clause of [S-19]. The
config adds architects (`role = 'architect'`, a scripted CLI, a role step in
the scenario) and a one-hour `pass_every`, so clock advances of up to two
hours between passes do not read as laptop sleep. Five stores keep clauses
that need a clean state apart: the main store with one architect, a fresh
store for the hand-written freeze and the rejected cut, a `role_file` store,
a missing-`role_file` store, and a store with two architects. Before each
clock advance the agents not under test record a `prompt` hook, so the
idle-doorbell restart fires only where a clause means it to.

1. A human `send` before the architect's first spawn is delivered after its
   role doorbell. The fake session then exits; the drill holds the delivery
   lock of the replacement's role row through the pass, so the role waits.
   A second `send` delivers both through its own after-commit path, role
   first.
2. An unedited store `worker.md` with an older text and matching
   `.shipped` record is refreshed at the next spawn; an edited
   `dispatcher.md` is left alone and `jax list` names it.
3. An idle architect whose last hook is an old `stop` is not restarted
   after 2 h 1 min. After a `pre_tool` hook it survives 1 h and is restarted
   as `hung` at 2 h 1 min.
4. `jax ask` from the architect's home creates a `question` item with no
   ticket; `needs-you` lists it as `N-1 question (architect)` and its JSON
   has an empty ticket and `created_by`.
5. A human answer writes a taste line and rings the architect with
   `N-1 answered: <text>`. After `taste promote`, the dispatcher answers a
   second question with `--rule T1` and rings it the same way.
6. A working session silent since its spawn raises a `dead` item; answering
   it adds no outbox row and reaches no runtime.
7. Freezing a spec under the architect's home closes its open questions as
   `frozen as v2` with no taste line, sets `cut_pending:architect`, and
   rings `spec v2 frozen; cut tickets`.
8. In the fresh store, a freeze of the clone's `spec.md` leaves the open
   question open, sets no flag and rings nobody.
9. A second freeze while the cut is pending exits 3 with `tickets of v2 not
   yet cut by architect`.
10. The architect's `ticket add` succeeds with no violation, clears
    `cut_pending`, sets `restart_pending:architect=cut`, and the next pass
    assigns the two tickets whose dependencies allow it.
11. In the fresh store, a `ticket add` missing coverage exits 3 and changes
    no kv row and no ticket.
12. A `send` while `restart_pending` exists stays undelivered across a pass.
13. While the session is working the cut restart waits. Idle, it fires
    although two automatic restarts already lie within the hour; the fresh
    session gets its role doorbell, then the held message. Fifty minutes
    later one more automatic restart is allowed, which holds only because
    the cut is not counted.
14. `whoami` from the architect's home prints the origin URL and its items
    with answers; the outputs saved after the freeze and after the cut show
    `cut_pending=v2` and `restart_pending=cut`. The dispatcher's `whoami`
    prints the origin and no items.
15. Each agent gets a `send`: worker-1 stays idle, worker-2 is working, the
    dispatcher consumes it with a `prompt` hook. At 14 minutes nothing
    restarts; at 16 only worker-1 restarts as `unconsumed`, naming that
    delivery, and a later pass does not repeat it.
16. An architect with `role_file = 'my-roles/architect.md'` gets a role
    doorbell naming `$JAX_HOME/my-roles/architect.md`. Jax neither rewrites
    nor records that file and `jax list` never names it, while the store copy
    is still written. A `role_file` naming the store copy, directly or
    through a symlink, makes every command exit 1 with `role_file must not
    name a store file`. Changing the path logs an `org_change` with the old
    and new path; the running session gets nothing, and the next spawn's
    doorbell names the new file.
17. In its own store, a missing `role_file` fails the spawn with one
    `side_effect` row (`role file architect`), no handle, no outbox row and
    no runtime call for the architect.
18. Two architects each get an idea and ask a question. Freezing the first
    one's spec closes only its question, sets only its flag and rings only
    it; each `whoami` and `inbox` shows only its own. The second one's
    freeze waits for the first cut, which sets only the first one's
    `restart_pending`.

**Pass:** every sub-test passes in order, with no violation, no unexpected
side effect and no failed fake scenario.

## Unattended pass

Test: `TestUnattendedPass`.

1. Start with a fresh store containing a frozen spec, three open tickets in
   creation order T-1, T-2, T-3, and no runtime handles. The dispatcher
   creates the tickets from its home.
2. Configure a fake assignment-doorbell step for each worker that changes
   to its claim worktree and runs `req start`.
3. Run exactly one `JAX_AGENT=timer jax pass`, with no human command after
   initialization. It must spawn the dispatcher and both workers, then
   assign T-1 to worker-1 and T-2 to worker-2 in creation/config order.
4. Verify both worktrees exist, both assignment doorbells were delivered,
   and both scripted starts ran successfully from those worktrees.
5. Verify both tickets are `in_progress`, exactly two assignments exist,
   and exactly one timer pass completed. T-3 must still be open.
6. Run a second timer pass while both workers remain in progress. T-3 must
   stay open with no assignment, and the assignment count must remain two.

**Pass:** the first timer pass creates all handles, assigns both available
workers in order, creates their worktrees before the scenario commands,
and leaves both tickets in progress. The second pass skips both busy
workers and leaves T-3 queued, without human intervention.

## The unattended day

This is the human-run v0 exit gate, after the automated drills. It exercises
real timing with Claude and Codex workers against a local bare Git repo.

### Prerequisites

Run `jax runtime check rex` and require every check to pass. Install the
chosen jax build at `$JAX_HOME/bin/jax`, with `jax-runtime-rex` and
`jax-forge-git` also on `PATH`. The default `JAX_HOME` is `~/.jax`.
In the human shell use `export PATH="${JAX_HOME:-$HOME/.jax}/bin:$PATH"`; that shell must
have `$JAX_HOME/bin`, `claude`, `codex`, and `rex` on `PATH` before `jax up`.
Jax prepends `$JAX_HOME/bin` to each agent's PATH and otherwise passes the
PATH of the process that runs the spawning pass (the shell that ran `jax up`,
which the timer inherits). An agent's PATH is therefore `$JAX_HOME/bin`
followed by that pass's PATH. A version manager's per-shell entry in it,
such as an fnm multishell directory, may not outlive the shell that ran
`jax up`, and agents spawned later fail to find the tool. Setting
`[[agent]] env.PATH` pins a stable PATH for that agent; jax still puts
`$JAX_HOME/bin` first when the pinned value lacks it. Role files and human commands use bare
`jax`; only hooks use its absolute path. Agents must
already be logged into their CLIs. Configure `$JAX_HOME/config.toml` with a
Claude dispatcher, one Claude worker and one Codex worker:

```toml
runtime = "rex"
forge = "git"
pass_every = "2m"

[[agent]]
name = "dispatcher"
role = "dispatcher"
family = "claude"
cli = ["claude", "--dangerously-skip-permissions"]

[[agent]]
name = "worker-1"
role = "worker"
family = "claude"
cli = ["claude", "--dangerously-skip-permissions"]

[[agent]]
name = "worker-2"
role = "worker"
family = "openai"
cli = ["codex", "--dangerously-bypass-approvals-and-sandbox", "-c", "model_reasoning_effort=high"]
```

Reasoning effort is the user's CLI flag; the example chooses `high`.

Edit judge commands, models, and lenses in the store's
`$JAX_HOME/stores/<key>/roles/dispatcher.md` after the first spawn. These
edits persist across spawns, restarts, and `jax down`/`jax up`; deleting the
file restores the shipped copy at the next spawn.
The shipped dispatcher role requires two model families, the union of their
findings, and verification against the diff before submitting a review.

To run your own role text for one agent instead, set `[[agent]] role_file`
to a file you own, absolute or relative to `$JAX_HOME`. The agent's role
doorbell then names that file instead of the store copy; `role` still decides
its permissions and pass rules. Jax never writes, refreshes, records or lists
the file, and refuses a path under `$JAX_HOME/stores/`, symlinks followed. A
change is logged as `org_change` and applies at the agent's next spawn; a
missing file fails the spawn and every pass retries it. The file replaces the
shipped text entirely, so start from the store copy, which stays the
reference, and keep what the commands and the pass rely on.

### Setup

Use a new directory and a fresh store for this day. From a shell outside
any agent home or claim worktree, create a bare repo and its first clone:

```sh
mkdir jax-day
cd jax-day
git init --bare --initial-branch=main origin.git
git clone origin.git work
cd work
cat > spec.md <<'SPEC'
[S-1] Create day-a.txt containing exactly Alpha and a newline.
[S-2] Create day-b.txt containing exactly Bravo and a newline.
[S-3] Create day-c.txt containing exactly Charlie and a newline.
[S-4] Create day-d.txt containing exactly Delta and a newline.
SPEC
git add spec.md
git commit -m 'Freeze unattended-day tasks'
git push -u origin main
jax spec freeze spec.md
cat > tickets.toml <<'TICKETS'
[[ticket]]
id = "T-1"
title = "Write Alpha"
body = "Implement S-1; touch only day-a.txt. Verify its exact contents."
owns = ["S-1"]
size = "s"
[[ticket]]
id = "T-2"
title = "Write Bravo"
body = "Implement S-2; touch only day-b.txt. Verify its exact contents."
owns = ["S-2"]
size = "s"
[[ticket]]
id = "T-3"
title = "Write Charlie"
body = "Implement S-3; touch only day-c.txt. Verify its exact contents."
owns = ["S-3"]
size = "s"
[[ticket]]
id = "T-4"
title = "Write Delta"
body = "Implement S-4; touch only day-d.txt. Verify its exact contents."
owns = ["S-4"]
size = "s"
TICKETS
JAX_AGENT=dispatcher jax ticket add tickets.toml
rm tickets.toml
```

The ticket cut is a dispatcher action; running it as a human would record
an A10 violation. The four tickets have disjoint files and no dependencies.
Keep the initial clone as the human command directory. Create a second
clone for human merges, outside the agent homes and claim worktrees:

```sh
cd ..
git clone origin.git merge
cd work
jax up
```

### Run

Leave it alone. During the day the human's only actions are `jax needs-you`,
`jax answer <N> "<answer>"` when needed, and merging ready refs. Run human
commands from the initial clone, without `JAX_AGENT`. Never type into an
agent pane. The timer runs passes, workers run the tasks, and the dispatcher
runs reviews and `jax ready <T>`. Jax rings the dispatcher on every changed
completion with `<T> done at <sha> (<ref>); review it`. On each doorbell the
dispatcher also runs `jax list` and reviews `done` tickets whose latest
round is not accepted, recovering after a restart that lost the notice.

For a ref listed as ready by `jax needs-you`, fetch it into the merge clone,
merge it into main, and push to the bare repo. Substitute the listed branch
for the example ref:

```sh
cd ../merge
git fetch origin jax/T-1-c1
git switch main
git merge --no-edit FETCH_HEAD
git push origin main
cd ../work
```

An ordinary merge can create a merge commit when another ticket advanced
main while this ticket was in progress. The reviewed tip is still an
ancestor of main, so the gate and landed detection remain valid. Only a
textual conflict would require leaving the merge for the worker; the four
disjoint files rule conflicts out here. Repeat for each ready ref; the pass
detects the pushed merges.

### Acceptance and shutdown

Run the acceptance queries **immediately before `jax down`**, after the
pass has detected all four merges. Locate this repo's store from the spec
path printed by `jax whoami`: `jax.db` is beside that path's `spec/`
directory. A live store refuses `sqlite3 -readonly` because of WAL; use plain
`sqlite3` with SELECTs for these acceptance queries. Substitute its absolute
path below:

```sh
day_store='/absolute/path/to/the/day-store/jax.db'
sqlite3 "$day_store" "SELECT count(*) FROM log WHERE kind='violation';"
sqlite3 "$day_store" "SELECT count(*) FROM ticket;"
sqlite3 "$day_store" "SELECT count(*) FROM ticket WHERE status<>'merged';"
sqlite3 "$day_store" "SELECT count(*) FROM log WHERE kind='side_effect' AND result LIKE 'failed:%';"
```

The required results are `0`, `4`, `0`, `0`. The human must also report that
they typed into no agent pane. These are binary criteria: every ticket
merged, no violations, no failed side effects, and no human pane input.
Save the results, then stop the factory from the initial clone:

```sh
jax down
sqlite3 "$day_store" "SELECT command,result FROM log WHERE kind='violation';"
```

`down` deliberately records a counted violation. After measurement, expect
that single `down` violation row and nothing else; it is outside the saved
acceptance results. Verify no failed side effects were added during shutdown.

After the unattended day passes, run the GitHub forge check last, against
a throwaway private repository under jax's own GitHub login. Authenticate
that login in `~/.jax/gh` first, and use the same `GH_CONFIG_DIR` in any
configured `[forge_env]`:

```sh
GH_CONFIG_DIR=~/.jax/gh jax forge check github --repo '<owner>/jax-forge-check-<date>'
```

Substitute jax's account owner and the date. Require all check lines to
print `PASS`, then follow the printed cleanup command. This hosted check
and the unattended day are human-run; automated tests use fake CLIs and
scratch local repositories.

## Installing a new build

Install between features, when no ticket is live. Build in the jax source
tree, then stop and restart the factory from the human clone:

```sh
jax down
make build   # in the jax source tree
cp bin/jax bin/jax-runtime-* bin/jax-forge-* "${JAX_HOME:-$HOME/.jax}/bin/"
jax up
```

Jax looks for its runtime and forge plugins next to its own executable
before `PATH`, so keep them together in `$JAX_HOME/bin`. The first spawn
after `jax up` refreshes every unedited store role file and writes its
`.shipped` record: a copy identical to its record, or, in a store from
before records existed, identical to the text the previous build shipped.
An edited copy is never rewritten; `jax list` names it as edited and behind
the shipped text, and it is refreshed only by deleting it before a spawn.
A `role_file` is never refreshed; compare it with the new store copy by hand.
