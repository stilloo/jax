# Doorbell submission

The 2026-11-08 live finding from store `work-348d942f` reported two doorbells
concatenated in Codex's composer. The stub reproduces this screen exactly
as transcribed in the handoff (including its abbreviated role path):

```text
› You are worker-2 in jax. Read …/worker.md, then run jax
  whoamiT-2 assigned, claim 1; run jax whoami
```

This is a deterministic reproduction of the reported composer contents, not
a new live capture. The first Enter arrived during Codex's paste burst and
was swallowed. Submission now waits 1.5 seconds after the paste, sends Enter,
and captures every 500 ms for five seconds. Pending text gets one more Enter
and three more seconds. A stuck composer returns the last ten screen lines.
The overall operation still has its 30-second budget.

Only the last Claude `❯` or Codex `›` prompt is considered pending input;
submitted messages above a later prompt do not trigger another Enter.
Whitespace is removed for matching so terminal line wrapping does not hide
pending text, including text concatenated with another doorbell. Screens
without these composers (including the runtime-check echo agent) need no
submission retry. `doorbellPause` and `doorbellNow` let stub tests advance a
fake clock through both waits without sleeping or launching real agents.

Every Rex invocation resolves the binary through PATH first, then `REX_BIN`,
then the standard Rex Server install:

```text
$HOME/Library/Application Support/com.superlogical.rex/RexServer/Versions/Current/Rex Server.app/Contents/MacOS/rex
```

The executable path is passed directly to `exec.CommandContext`, preserving
spaces without shell interpolation. Stub tests cover all three sources,
including an empty PATH and a temporary HOME for the standard install.
