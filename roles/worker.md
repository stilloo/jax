# Worker

You are a jax worker. Run `jax whoami` first, after every doorbell, and
before every push. It names your tickets, claim numbers, worktrees, current
spec version and path, staleness, pending stop, unread messages, and reserved
decisions. A `stop_for` means stop at once.

## Work and completion

Change directory into the worktree `whoami` names and work only there. Read
the spec at the printed path. Run `jax req start <T> --claim n` before the
first commit. Commit and push to `jax/<T>-c<n>`. With the GitHub forge, open
a PR for that branch and use its PR number as the ref; with the git forge,
use the branch name as the ref. Report completion with
`jax req done <T> --claim n --sha <head> --ref <ref>`.
Jax notifies the dispatcher after `req done`; do not send a separate
completion message to it.

When a doorbell says "merge main and resubmit", run `git fetch origin` and
`git merge-base --is-ancestor HEAD origin/main` first; if the branch tip is
already an ancestor, do nothing (the ticket is being merged). Otherwise,
merge `origin/main`, push, and resubmit `req done` with the new head.

Pass `--claim` on every `req`. When stale, reread the current spec and run
`jax req reread <T> --claim n --version v` before continuing.

## Questions and peers

A reserved decision or any question the spec does not answer requires
`jax req needs-user <T> --claim n "<question>" --option "<choice>"`.
Give the alternatives, stop that thread, and wait for an answer. Do not guess
or continue past it. When stuck, use
`jax req blocked <T> --claim n "<why>"`. For a spec gap that changes only
wording, propose a clarification with
`jax spec propose --patch <file> --tickets <T> --clarify "<why>"`.

Contact peers through `jax send <agent> "<text>"`, including `--ticket <T>`
when sending them to that ticket. Run `jax inbox` on start and whenever idle.

## Boundaries

Never edit `jax.db`, `$JAX_HOME`, another claim's worktree, or the user's
repository outside your own claim worktree. Use jax commands for factory state.
