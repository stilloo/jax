package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func shortenDoorbellWaits(t *testing.T) *[]time.Duration {
	t.Helper()
	oldPause, oldNow := doorbellPause, doorbellNow
	t.Cleanup(func() { doorbellPause, doorbellNow = oldPause, oldNow })
	now := time.Unix(0, 0)
	var waits []time.Duration
	doorbellNow = func() time.Time { return now }
	doorbellPause = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		now = now.Add(d)
		return ctx.Err()
	}
	return &waits
}

const roleDoorbell = "You are worker-2 in jax. Read …/worker.md, then run jax whoami"

const claudeNBSPComposer = "────────────────────────────────────────────────────────────────────────────────\n❯\u00a0\n────────────────────────────────────────────────────────────────────────────────\n  ⏵⏵ bypass permissions on (shift+tab to cycle) · ← 1 agent  worker-2."

const queuedDoorbell = "T-2 done at cdb47d2bf624f0e6def2f9f7d20ee25c9073da8b (jax/T-2-c1); review it"

const claudeQueuedScreen = "❯\u00a0" + queuedDoorbell + `
  ctrl+enter to send now

✽ Gusting… (35s · ↓ 3.5k tokens · thought for 9s)
  ⎿  Tip: Connect Claude to your IDE · /ide

────────────────────────────────────────────────────────────────────────────────
` + "❯\u00a0Press up to edit queued messages" + `
────────────────────────────────────────────────────────────────────────────────
  ⏵⏵ bypass permissions on (shift+tab to cycle) · esc to interrupt · ← 1 agent
`

const claudeBusyComposer = "────────────────────────────────────────────────────────────────────────────────\n❯\u00a0" + roleDoorbell + "\n────────────────────────────────────────────────────────────────────────────────\n  ⏵⏵ bypass permissions on (shift+tab to cycle) · esc to interrupt · ← 1 agent"
const codexBusyComposer = "• Working (35s · esc to interrupt)\n\n› " + roleDoorbell + "\n\n  100% context left · ? for shortcuts"

func TestComposerState(t *testing.T) {
	for _, tc := range []struct{ name, screen, text, want string }{
		{"claude real queued screen", claudeQueuedScreen, queuedDoorbell, "submitted"},
		{"claude queued sentinel", "❯\u00a0Press up to edit queued messages", roleDoorbell, "submitted"},
		{"claude queued sentinel exact", "❯ Press up to edit queued messages later", roleDoorbell, "unknown"},
		{"codex not Claude queued sentinel", "› Press up to edit queued messages", roleDoorbell, "unknown"},
		{"claude earlier queued sentinel", "❯ Press up to edit queued messages\n❯ unrelated", roleDoorbell, "unknown"},
		{"claude queued echo overrides bottom prompt", "❯\u00a0" + roleDoorbell + "\n  ctrl+enter to send now\n❯ unrelated", roleDoorbell, "submitted"},
		{"claude queued echo second line", "❯ " + roleDoorbell + "\n\n  ctrl+enter to send now\n› unrelated", roleDoorbell, "submitted"},
		{"claude queued echo hint too far", "❯ " + roleDoorbell + "\n\n\n  ctrl+enter to send now\n❯ unrelated", roleDoorbell, "unknown"},
		{"claude queued echo another message", "❯ other message\n  ctrl+enter to send now\n❯ unrelated", roleDoorbell, "unknown"},
		{"claude queued echo only exact text", "❯ " + roleDoorbell + " extra\n  ctrl+enter to send now\n❯ unrelated", roleDoorbell, "unknown"},
		{"codex not Claude queued echo", "› " + roleDoorbell + "\n  ctrl+enter to send now\n› unrelated", roleDoorbell, "unknown"},
		{"queued echo without prompt", roleDoorbell + "\n  ctrl+enter to send now\n❯ unrelated", roleDoorbell, "unknown"},
		{"indented queued echo", "  ❯ " + roleDoorbell + "\n  ctrl+enter to send now\n❯ unrelated", roleDoorbell, "unknown"},
		{"queued echo needs hint", "❯ " + roleDoorbell + "\n  send now\n❯ unrelated", roleDoorbell, "unknown"},
		{"queued echo needs text", "❯ \n  ctrl+enter to send now\n❯ unrelated", "", "unknown"},
		{"claude busy pending", claudeBusyComposer, roleDoorbell, "queued"},
		{"codex busy pending", codexBusyComposer, roleDoorbell, "queued"},
		{"codex idle pending", "› " + roleDoorbell + "\n\n  100% context left · ? for shortcuts", roleDoorbell, "pending"},
		{"claude busy thought spinner", "✽ Gusting… (35s · thought for 9s)\n❯ " + roleDoorbell, roleDoorbell, "queued"},
		{"claude busy tokens spinner", "✽ Gusting… (35s · ↓ 3.5k tokens)\n❯ " + roleDoorbell, roleDoorbell, "queued"},
		{"claude spinner without busy detail", "✽ Gusting… (35s)\n❯ " + roleDoorbell, roleDoorbell, "pending"},
		{"claude prose is not spinner", "Used 3.5k tokens · thought for 9s\n❯ " + roleDoorbell, roleDoorbell, "pending"},
		{"claude quoted spinner", "Quoted ✽ Gusting… (35s · ↓ 3.5k tokens)\n❯ " + roleDoorbell, roleDoorbell, "pending"},
		{"codex not Claude spinner", "✽ Gusting… (35s · ↓ 3.5k tokens)\n› " + roleDoorbell, roleDoorbell, "pending"},
		{"echo not busy CLI", "echo> " + roleDoorbell + "\nesc to interrupt", roleDoorbell, "pending"},
		{"busy unrelated composer", "› unrelated\nesc to interrupt", roleDoorbell, "unknown"},
		{"busy empty composer", "› \nesc to interrupt", roleDoorbell, "submitted"},
		{"codex busy paste placeholder", "› [Pasted Content 8192 chars]\nesc to interrupt", roleDoorbell, "queued"},
		{"claude busy paste placeholder", "❯ [Pasted text #1 +23 lines]\nesc to interrupt", roleDoorbell, "queued"},
		{"codex empty with footer", "› Ask Codex to do anything\n\n  100% context left · ? for shortcuts", roleDoorbell, "submitted"},
		{"codex empty", "›", roleDoorbell, "submitted"},
		{"codex placeholder contains short text", "› Ask Codex to do anything", "Codex", "submitted"},
		{"codex live wrapped", "› You are worker-2 in jax. Read …/worker.md, then run jax\n  whoamiT-2 assigned, claim 1; run jax whoami\n\n  100% context left", roleDoorbell, "pending"},
		{"codex pending below same echo", "› " + roleDoorbell + "\nresponse\n› " + roleDoorbell, roleDoorbell, "pending"},
		{"codex submitted echo", "› " + roleDoorbell + "\nresponse\n› Ask Codex to do anything\n? for shortcuts", roleDoorbell, "submitted"},
		{"claude empty", "❯   ", roleDoorbell, "submitted"},
		{"claude captured NBSP empty", claudeNBSPComposer, roleDoorbell, "submitted"},
		{"claude captured NBSP pending", strings.Replace(claudeNBSPComposer, "❯\u00a0", "❯\u00a0"+roleDoorbell, 1), roleDoorbell, "pending"},
		{"claude captured NBSP within pending text", strings.Replace(claudeNBSPComposer, "❯\u00a0", "❯\u00a0"+strings.ReplaceAll(roleDoorbell, " ", "\u00a0"), 1), roleDoorbell, "pending"},
		{"claude captured NBSP within wanted text", strings.Replace(claudeNBSPComposer, "❯\u00a0", "❯\u00a0"+roleDoorbell, 1), strings.ReplaceAll(roleDoorbell, " ", "\u00a0"), "pending"},
		{"claude NBSP selection dialog", "❯\u00a01. Yes, proceed", "Yes, proceed", "unknown"},
		{"claude wrapped", "❯ You are worker-2 in jax. Read …/worker.md, then run jax\n  whoami", roleDoorbell, "pending"},
		{"claude transcript", "> " + roleDoorbell + "\nresponse\n❯ ", roleDoorbell, "submitted"},
		{"respaced", "❯ alpha   beta\n  gamma", "alpha beta gamma", "pending"},
		{"newlines in text", "❯ alpha beta gamma", "alpha\nbeta\ngamma", "pending"},
		{"indented continuation marker", "› alpha\n  ❯ beta", "alpha ❯ beta", "pending"},
		{"indented prompt only", "  › ", roleDoorbell, "unknown"},
		{"dialog", "Do you trust this directory?\nYes / No", roleDoorbell, "unknown"},
		{"selection dialog", "❯ 1. Yes, proceed\n  2. Cancel", "Yes, proceed", "unknown"},
		{"codex selection", "› 12. Yes, proceed", "Yes, proceed", "unknown"},
		{"bordered composer", "│ › " + roleDoorbell + " │", roleDoorbell, "unknown"},
		{"bordered prompt line", "› " + roleDoorbell + " │", roleDoorbell, "unknown"},
		{"wide line", "› " + strings.Repeat("x", 4096) + roleDoorbell, roleDoorbell, "pending"},
		{"wide dialog", strings.Repeat("x", 4096), roleDoorbell, "unknown"},
		{"codex paste placeholder", "› [Pasted Content 8192 chars]", roleDoorbell, "pending"},
		{"claude paste placeholder", "❯ [Pasted text #1 +23 lines]", roleDoorbell, "pending"},
		{"paste continuation", "❯ \n  [Pasted text #1 +23 lines]", roleDoorbell, "pending"},
		{"placeholder without composer", "[Pasted Content 8192 chars]", roleDoorbell, "unknown"},
		{"quoted placeholder", "› unrelated [Pasted Content 8192 chars]", roleDoorbell, "unknown"},
		{"unknown codex suggestion", "› Summarize recent commits", roleDoorbell, "unknown"},
		{"claude codex suggestion", "❯ Ask Codex to do anything", roleDoorbell, "unknown"},
		{"empty text unrelated composer", "› unrelated", "", "unknown"},
		{"empty text empty composer", "› ", "", "submitted"},
		{"tab is empty composer", "❯\t", roleDoorbell, "submitted"},
		{"echo empty", "echo>   ", roleDoorbell, "submitted"},
		{"echo pending", "echo> " + roleDoorbell, roleDoorbell, "pending"},
		{"echo unknown", "echo> unrelated", roleDoorbell, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := composerState(tc.screen, tc.text); got != tc.want {
				t.Fatalf("state=%q want %q; screen=%q", got, tc.want, tc.screen)
			}
		})
	}
}

func TestDoorbellSubmission(t *testing.T) {
	pending := "› " + roleDoorbell
	stuck := "discard\n" + strings.Repeat("screen line\n", 9) + pending
	dialog := "discard\n" + strings.Repeat("screen line\n", 9) + "Do you trust this directory?"
	repeat := func(screen string, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = screen
		}
		return out
	}
	type phase struct {
		enter   bool
		screens []string
	}
	for _, tc := range []struct {
		name, initial string
		reuse, fail   bool
		phases        []phase
	}{
		{"claude queued screen", "❯ ", false, false, []phase{{true, []string{strings.ReplaceAll(claudeQueuedScreen, queuedDoorbell, roleDoorbell)}}}},
		{"claude queued echo", "❯ ", false, false, []phase{{true, []string{"❯ " + roleDoorbell + "\n  ctrl+enter to send now\n❯ unrelated"}}}},
		{"claude busy queued", "❯ ", false, false, []phase{{true, []string{claudeBusyComposer}}}},
		{"codex busy queued", "› ", false, false, []phase{{true, []string{codexBusyComposer}}}},
		{"reuse Claude queued text", claudeBusyComposer, true, false, nil},
		{"reuse Codex queued text", codexBusyComposer, true, false, nil},
		{"claude first enter", "❯ ", false, false, []phase{{true, []string{"❯ " + roleDoorbell, "❯ "}}}},
		{"claude NBSP first enter", claudeNBSPComposer, false, false, []phase{{true, []string{strings.Replace(claudeNBSPComposer, "❯\u00a0", "❯\u00a0"+roleDoorbell, 1), claudeNBSPComposer}}}},
		{"codex first enter", "› Ask Codex to do anything", false, false, []phase{{true, []string{pending, "› Ask Codex to do anything"}}}},
		{"codex submitted echo", "› ", false, false, []phase{{true, []string{pending, "› " + roleDoorbell + "\nresponse\n› "}}}},
		{"codex second enter", "› ", false, false, []phase{{true, repeat(pending, 11)}, {true, []string{pending, "› "}}}},
		{"never consumed", "› ", false, true, []phase{{true, repeat(stuck, 11)}, {true, repeat(stuck, 7)}}},
		{"reuse pending text", pending, true, false, []phase{{true, []string{"› "}}}},
		{"reuse paste placeholder", "› [Pasted Content 8192 chars]", true, false, []phase{{true, []string{"› "}}}},
		{"unknown keeps polling", "Do you trust this directory?", false, false, []phase{{true, []string{dialog, dialog, "❯ "}}}},
		{"unknown deadline no second enter", "❯ ", false, true, []phase{{true, repeat(dialog, 11)}, {false, repeat(dialog, 7)}}},
		{"unknown later submitted", "❯ ", false, false, []phase{{true, repeat(dialog, 11)}, {false, []string{dialog, "❯ "}}}},
		{"unknown after second enter", "❯ ", false, false, []phase{{true, repeat(pending, 11)}, {true, []string{dialog, "❯ "}}}},
		{"echo check agent", "echo> ", false, false, []phase{{true, []string{"echo> " + roleDoorbell, "echo> "}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waits := shortenDoorbellWaits(t)
			plan := []reply{{[]string{"capture", "-s", "s", "-b", "b", "--trim"}, tc.initial, 0}}
			if !tc.reuse {
				plan = append(plan, reply{[]string{"send", "-s", "s", "-b", "b", roleDoorbell}, "", 0})
			}
			expectedWaits := 0
			if !tc.reuse {
				expectedWaits++
			}
			last := ""
			for _, phase := range tc.phases {
				if phase.enter {
					plan = append(plan, reply{[]string{"send-key", "-s", "s", "-b", "b", "enter"}, "", 0})
				}
				for _, screen := range phase.screens {
					plan = append(plan, reply{[]string{"capture", "-s", "s", "-b", "b", "--trim"}, screen, 0})
					last = screen
				}
				expectedWaits += len(phase.screens) - 1
			}
			file := stub(t, plan...)
			advance := doorbellPause
			doorbellPause = func(ctx context.Context, d time.Duration) error {
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				var remaining []reply
				if err := json.Unmarshal(data, &remaining); err != nil {
					t.Fatal(err)
				}
				next := "capture"
				if d == 1500*time.Millisecond {
					next = "send-key"
				}
				if len(remaining) == 0 || remaining[0].Args[0] != next {
					t.Fatalf("wait %v before wrong Rex call: %s", d, data)
				}
				return advance(ctx, d)
			}
			req, _ := json.Marshal(map[string]string{"handle": "s/b", "text": roleDoorbell})
			_, err := run(context.Background(), "doorbell", strings.NewReader(string(req)))
			if tc.fail {
				if err == nil || !strings.Contains(err.Error(), strings.TrimPrefix(last, "discard\n")) || strings.Contains(err.Error(), "discard") {
					t.Fatalf("missing screen tail: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			finished(t, file)
			if len(*waits) != expectedWaits {
				t.Fatalf("waits=%v want %d", *waits, expectedWaits)
			}
			for i, wait := range *waits {
				want := 500 * time.Millisecond
				if !tc.reuse && i == 0 {
					want = 1500 * time.Millisecond
				}
				if wait != want {
					t.Fatalf("wait=%v want %v", wait, want)
				}
			}
		})
	}
}

func TestDoorbellFailures(t *testing.T) {
	for _, stage := range []string{"initial capture", "send", "settle", "enter", "capture", "poll", "second enter"} {
		t.Run(stage, func(t *testing.T) {
			shortenDoorbellWaits(t)
			capture := func(screen string) reply {
				return reply{[]string{"capture", "-s", "s", "-b", "b", "--trim"}, screen, 0}
			}
			enter := reply{[]string{"send-key", "-s", "s", "-b", "b", "enter"}, "", 0}
			plan := []reply{capture("› ")}
			if stage != "initial capture" {
				plan = append(plan, reply{[]string{"send", "-s", "s", "-b", "b", "hello"}, "", 0})
			}
			if stage != "initial capture" && stage != "send" && stage != "settle" {
				plan = append(plan, enter)
			}
			if stage == "capture" || stage == "poll" {
				plan = append(plan, capture("› hello"))
			}
			if stage == "second enter" {
				for i := 0; i < 11; i++ {
					plan = append(plan, capture("› hello"))
				}
				plan = append(plan, enter)
			}
			if stage != "settle" && stage != "poll" {
				plan[len(plan)-1].Out = "Error: disconnected"
				plan[len(plan)-1].Code = 1
			}
			if stage == "settle" || stage == "poll" {
				old := doorbellPause
				doorbellPause = func(ctx context.Context, d time.Duration) error {
					if stage == "settle" || d == 500*time.Millisecond {
						return context.Canceled
					}
					return old(ctx, d)
				}
			}
			file := stub(t, plan...)
			_, err := run(context.Background(), "doorbell", strings.NewReader(`{"handle":"s/b","text":"hello"}`))
			if stage == "settle" || stage == "poll" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("wait cancellation=%v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "disconnected") {
				t.Fatalf("rex failure=%v", err)
			}
			finished(t, file)
		})
	}
}
