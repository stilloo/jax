# GitHub forge

`landed` with a `head` requires a merged PR and checks that exact commit
against the PR's `mergeCommit.oid` using `gh api repos/{owner}/{repo}/compare/{head}...{mergeCommit}`.
Only `ahead` and `identical` establish ancestry; a landed response names
the requested head. `behind` and `diverged` return `open` with the PR tip.
Missing merge commits, failed comparisons, and unknown statuses return
`unknown`. Without a head, PR state alone determines landing.

The API call uses the origin's repository and host, including enterprise
hosts. Squash or rebase merges do not prove ancestry of the original head.

Merge detection reads PR state without a head; gate evidence and resubmit
doorbell checks always name the exact head being checked.
