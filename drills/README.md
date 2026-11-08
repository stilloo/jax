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
and no failed fake scenario. The dispatcher creates tickets, assigns work,
and submits reviews, so these actions do not count as human violations.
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
