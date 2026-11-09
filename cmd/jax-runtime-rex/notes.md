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
returns `pending`, `queued`, `submitted`, or `unknown`. Literal text is matched
without whitespace so wrapping, re-spacing, and concatenated notices remain
visible.
Codex doorbells longer than its paste threshold appear as
`[Pasted Content N chars]`; Claude can show `[Pasted text #1 +N lines]`.
Both placeholders count as pending even though the literal text is hidden.

Composer bodies use Unicode whitespace trimming. Claude Code renders its
empty composer as `❯\u00a0` (UTF-8 `E2 9D AF C2 A0`); the non-breaking space
must count as empty. `strings.Fields` also normalizes non-breaking spaces
within the captured input and the wanted text.

An empty composer confirms submission; Codex's `Ask Codex to do anything`
placeholder also confirms it. Earlier transcript echoes alone do not confirm
a pending composer. Bordered composers, selection dialogs such as
`❯ 1. Yes, proceed`, dialogs without a prompt, and unrecognized prompt text
remain `unknown`. Indented continuation markers are not new prompts.

Delivery polls every 500 ms for five seconds. Pending input at that deadline
gets one more Enter, followed by three more seconds of polling. Unknown
screens keep polling without another Enter. Both `submitted` and `queued`
succeed; unconfirmed delivery returns the last ten screen lines for the
core's retry.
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

## Queued messages

The 2026-11-08 live finding from store `work-3cbc9947` captured this Claude
screen. The prompt glyphs start at column zero and are followed by U+00A0:

```text
❯ T-2 done at cdb47d2bf624f0e6def2f9f7d20ee25c9073da8b (jax/T-2-c1); review it
  ctrl+enter to send now

✽ Gusting… (35s · ↓ 3.5k tokens · thought for 9s)
  ⎿  Tip: Connect Claude to your IDE · /ide

────────────────────────────────────────────────────────────────────────────────
❯ Press up to edit queued messages
────────────────────────────────────────────────────────────────────────────────
  ⏵⏵ bypass permissions on (shift+tab to cycle) · esc to interrupt · ← 1 agent
```

Claude sends this accepted message when its current turn ends. An exact
bottom-most Claude prompt body of `Press up to edit queued messages` counts
as submitted. So does a column-zero Claude prompt containing exactly our
text followed within two lines by `ctrl+enter to send now`, regardless of
the bottom-most prompt. Other messages, indented echoes, and more distant
hints do not confirm submission.

These pending-composer fixtures use the captured idle and busy footer forms
with the role doorbell substituted. The idle Claude footer has no interrupt
hint and remains pending:

```text
────────────────────────────────────────────────────────────────────────────────
❯ You are worker-2 in jax. Read …/worker.md, then run jax whoami
────────────────────────────────────────────────────────────────────────────────
  ⏵⏵ bypass permissions on (shift+tab to cycle) · ← 1 agent
```

The busy Claude footer makes the same pending text queued:

```text
────────────────────────────────────────────────────────────────────────────────
❯ You are worker-2 in jax. Read …/worker.md, then run jax whoami
────────────────────────────────────────────────────────────────────────────────
  ⏵⏵ bypass permissions on (shift+tab to cycle) · esc to interrupt · ← 1 agent
```

Codex also retains typed input until the next turn boundary. This busy
fixture is queued; removing the working line makes it idle and pending:

```text
• Working (35s · esc to interrupt)

› You are worker-2 in jax. Read …/worker.md, then run jax whoami

  100% context left · ? for shortcuts
```

Pending literal text or a paste placeholder is queued only when Claude or
Codex shows `esc to interrupt`, or when Claude shows a spinner line with
`· thought for` or `tokens`. The tests also isolate the spinner details:

```text
✽ Gusting… (35s · thought for 9s)
❯ You are worker-2 in jax. Read …/worker.md, then run jax whoami
```

```text
✽ Gusting… (35s · ↓ 3.5k tokens)
❯ You are worker-2 in jax. Read …/worker.md, then run jax whoami
```

A busy screen with unrelated or absent input retains its existing state.
Already queued input returns success at the initial capture without pasting
or pressing Enter. A queued state observed after the first Enter also
returns immediately. Idle pending input keeps the two-Enter path and its
unconfirmed-submission error if the composer stays frozen. All screen and
command-sequence tests use the Rex stub and temporary CLI config directories.
