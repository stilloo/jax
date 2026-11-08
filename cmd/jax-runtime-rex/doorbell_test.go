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

func TestDoorbellSubmission(t *testing.T) {
	text := "You are worker-2 in jax. Read …/worker.md, then run jax whoami"
	for _, tc := range []struct {
		name, pending, consumed string
		enters                  int
		fail                    bool
	}{
		{"claude first enter", "❯ " + text, "❯ ", 1, false},
		{"codex first enter", "› " + text, "› ", 1, false},
		{"codex submitted history", "› " + text, "› " + text + "\nresponse\n› Summarize recent commits", 1, false},
		{"codex second enter", "› You are worker-2 in jax. Read …/worker.md, then run jax\n  whoamiT-2 assigned, claim 1; run jax whoami", "› " + text + "\nresponse\n› ", 2, false},
		{"claude second enter", "❯ " + text, "❯ ", 2, false},
		{"never consumed", "discard\n" + strings.Repeat("screen line\n", 9) + "› " + text, "", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waits := shortenDoorbellWaits(t)
			plan := []reply{{[]string{"send", "-s", "s", "-b", "b", text}, "", 0}}
			for attempt := 1; attempt <= tc.enters; attempt++ {
				plan = append(plan, reply{[]string{"send-key", "-s", "s", "-b", "b", "enter"}, "", 0})
				polls := 11
				if attempt == 2 {
					polls = 7
				}
				if attempt == tc.enters && !tc.fail {
					polls = 2
				}
				for i := 0; i < polls; i++ {
					screen := tc.pending
					if attempt == tc.enters && !tc.fail && i == polls-1 {
						screen = tc.consumed
					}
					plan = append(plan, reply{[]string{"capture", "-s", "s", "-b", "b", "--trim"}, screen, 0})
				}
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
			_, err := run(context.Background(), "doorbell", strings.NewReader(`{"handle":"s/b","text":"`+text+`"}`))
			if tc.fail {
				if err == nil || !strings.Contains(err.Error(), strings.TrimPrefix(tc.pending, "discard\n")) || strings.Contains(err.Error(), "discard") {
					t.Fatalf("missing screen tail: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			finished(t, file)
			polls := 1
			if tc.enters == 2 {
				polls += 10
			}
			if tc.fail {
				polls = 16
			}
			if len(*waits) != polls+1 || (*waits)[0] != 1500*time.Millisecond {
				t.Fatalf("waits=%v", *waits)
			}
			for _, wait := range (*waits)[1:] {
				if wait != 500*time.Millisecond {
					t.Fatalf("poll interval=%v", wait)
				}
			}
		})
	}
}

func TestDoorbellFailures(t *testing.T) {
	for _, stage := range []string{"settle", "enter", "capture", "poll"} {
		t.Run(stage, func(t *testing.T) {
			shortenDoorbellWaits(t)
			plan := []reply{{[]string{"send", "-s", "s", "-b", "b", "hello"}, "", 0}}
			if stage != "settle" {
				plan = append(plan, reply{[]string{"send-key", "-s", "s", "-b", "b", "enter"}, "", 0})
			}
			if stage == "capture" || stage == "poll" {
				plan = append(plan, reply{[]string{"capture", "-s", "s", "-b", "b", "--trim"}, "› hello", 0})
			}
			if stage == "enter" || stage == "capture" {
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

func TestPendingDoorbell(t *testing.T) {
	for _, tc := range []struct {
		screen, text string
		want         bool
	}{
		{"› hello", "hello", true},
		{" ❯ hel\n  lo", "hello", true},
		{"› hello\n› ", "hello", false},
		{"❯ hello\n❯ ", "hello", false},
		{"quoted › hello", "hello", false},
		{"echo> ", "hello", false},
		{"› ", "", false},
		{"› other", "hello", false},
	} {
		if got := pendingDoorbell(tc.screen, tc.text); got != tc.want {
			t.Errorf("pending(%q,%q)=%v", tc.screen, tc.text, got)
		}
	}
}
