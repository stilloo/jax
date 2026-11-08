# Git forge

`landed` with a `head` checks that exact commit's ancestry against the
remote default branch (falling back to `origin/main`). A landed response
names the requested head. The live ref tip cannot substitute for it.
Without a head, the live tip is checked, excluding the assignment base.
An unlanded head returns `open` with the live tip, or `closed` if the ref
is gone; unreadable ancestry returns `unknown`.

Merge detection probes the live ref without a head, then checks the last
submitted head when an open or missing ref has a different tip. This keeps
deleted-ref ancestry and replaced-claim detection intact. Gate evidence
and resubmit doorbell checks always name the exact head being checked.
