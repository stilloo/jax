# GitHub forge

`landed` with a `head` requires a merged PR. A head equal to the PR's final
`headRefOid` landed regardless of merge strategy, including squash and
rebase merges. Otherwise, it checks ancestry against `mergeCommit.oid`
using `gh api repos/{owner}/{repo}/compare/{head}...{mergeCommit}`.
Only `ahead` and `identical` establish ancestry; `behind` and `diverged`
return `open` with the PR's final head. A landed response names the requested
head. For ancestry checks, missing merge commits, failed comparisons, and
unknown statuses return `unknown`. Without a head, PR state alone determines
landing.

The API call uses the origin's repository and host, including enterprise
hosts. Earlier heads still require ancestry evidence from the merge commit.

Merge detection reads PR state without a head; gate evidence and resubmit
doorbell checks always name the exact head being checked.
