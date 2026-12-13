# Plan: send review findings back to the worker

## 1. Problem

The design (`docs/design/v0-overview.md`, step 7) says: "Open findings go
back to the worker as a message naming the ticket." Nothing does this. A
`jax review` round with verdict `continue` records its findings and returns;
it rings the owner only for `stalled`. The dispatcher role says "request
round n+1 once the worker resubmits", and the worker role never mentions
findings. In the 2026-12-13 multi-ticket run both plain-PR tickets sat idle
for 25 minutes after a `continue` round until the operator asked the
dispatcher to forward the findings; after that, fix and round 2 took about
a minute.

## 2. Change

- When `jax review` records a round with verdict `continue` and the ticket
  has an owner, jax queues one doorbell to the owner, in the same
  transaction: `review round <n> of <T> found <k> open findings; run jax
  whoami` (`<k>` counts the round's findings with state `open`, any
  severity). Ticket id as the outbox ticket, like other ticket doorbells. A
  replayed review (no-op) queues nothing. `accepted` and `stalled` are
  unchanged.
- `jax whoami`, for a worker, lists under each claim it owns the open
  findings of that claim's latest recorded round when its verdict is
  `continue`: one entry per finding with id, severity and the full evidence
  text. Nothing is listed once the latest round is `accepted`, or when the
  claim has no rounds.
- Worker role (`roles/worker.md`, Work and completion): when `whoami`
  lists open review findings for a claim, fix each in that claim's
  worktree, push, and resubmit `jax req done` with the new head; a finding
  you think is wrong goes to the dispatcher with `jax send dispatcher
  --ticket <T>` and your evidence, instead of silently skipping it.
- Dispatcher role: one sentence that jax sends the findings to the owner
  after a `continue` round, so the dispatcher does not message the worker
  itself.
- Doorbell text is one line: the full findings live in `whoami`, because
  long multi-line pastes are the delivery risk the doorbell format avoids.

## 3. Tests

- `continue` round: exactly one outbox row for the owner with the exact
  text and the ticket id; a replay of the same review adds none; an
  `accepted` round adds none for this purpose.
- `whoami` as the owner after a `continue` round prints each open finding's
  id, severity and evidence; after a later `accepted` round it prints none;
  another worker's `whoami` never shows them.
- Role texts: the existing roles tests (`roles/roles_test.go`) still pass;
  add an assertion for the new worker sentence if that file asserts role
  content.
- `make test` green. Regression check: the outbox test fails on the
  current `main`.

## 4. Log

| Step | Result |
|---|---|
| Build | `09a3b53`: owner doorbell on a `continue` round, open findings in the worker's `whoami`, worker and dispatcher role sentences; make test green; the doorbell test fails on the previous `review.go`. |
