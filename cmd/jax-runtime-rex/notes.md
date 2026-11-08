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
was swallowed. Doorbell delivery first captures the composer; if the text is
already pending, it skips the paste and goes straight to Enter. Otherwise it
sends the text and waits 1.5 seconds before Enter.

`composerState` recognizes `❯`, `›`, and the check agent's `echo>` only at
column zero. It examines the bottom-most prompt through the screen end and
returns `pending`, `submitted`, or `unknown`. Literal text is matched without
whitespace so wrapping, re-spacing, and concatenated notices remain visible.
Codex doorbells longer than its paste threshold appear as
`[Pasted Content N chars]`; Claude can show `[Pasted text #1 +N lines]`.
Both placeholders count as pending even though the literal text is hidden.

Composer bodies use Unicode whitespace trimming. Claude Code renders its
empty composer as `❯\u00a0` (UTF-8 `E2 9D AF C2 A0`); the non-breaking space
must count as empty. `strings.Fields` also normalizes non-breaking spaces
within the captured input and the wanted text.

An empty composer confirms submission; Codex's `Ask Codex to do anything`
placeholder also confirms it. Earlier transcript echoes do not confirm a
pending composer. Bordered composers, selection dialogs such as
`❯ 1. Yes, proceed`, dialogs without a prompt, and unrecognized prompt text
remain `unknown`. Indented continuation markers are not new prompts.

Delivery polls every 500 ms for five seconds. Pending input at that deadline
gets one more Enter, followed by three more seconds of polling. Unknown
screens keep polling without another Enter. Only `submitted` succeeds;
unconfirmed delivery returns the last ten screen lines for the core's retry.
The overall operation budget remains 30 seconds. `doorbellPause` and
`doorbellNow` let stub tests advance through both waits without sleeping or
launching real agents. Empty `echo>` remains supported so the live runtime
check can confirm its built-in echo agent's submissions.

Every Rex invocation resolves the binary through PATH first, then `REX_BIN`,
then the standard Rex Server install:

```text
$HOME/Library/Application Support/com.superlogical.rex/RexServer/Versions/Current/Rex Server.app/Contents/MacOS/rex
```

The executable path is passed directly to `exec.CommandContext`, preserving
spaces without shell interpolation. Stub tests cover all three sources,
including an empty PATH and a temporary HOME for the standard install.
