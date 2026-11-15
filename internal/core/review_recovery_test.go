package core

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func TestReviewModeChangesOnlyAfterSuccessfulUp(t *testing.T) {
	f, dir := reviewerRuntime(t)
	human := Actor{"human", "human"}
	control(t, f, human, "up", "", "")
	wantState(t, f, "resident", "SELECT value FROM kv WHERE key='review_mode'")
	requestSet(t, f, 1, 1, "head", 0)
	reviewPass(t, f)
	f.Config.Reviews = "subprocess"
	fakeReviewerState(t, f, dir, "claude-r1", "exited")
	agentsPass(t, f)
	reviewPass(t, f)
	wantState(t, f, "assigned/2", "SELECT state||'/'||review_claim FROM review_request WHERE id='RV-1'")
	var out bytes.Buffer
	if err := f.Read(context.Background(), Actor{"claude-r1", "reviewer"}, "whoami", "", false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "reviews: resident") {
		t.Fatal(out.String())
	}
	recordSet(t, f, 1, "families=['claude','openai']", 3)
	postReview(t, f, "RV-1", "claude-r1", 2, 0, "none=true")
	postReview(t, f, "RV-2", "openai-r1", 1, 0, "none=true")
	recordSet(t, f, 1, "families=['claude','openai']", 0)
	wantState(t, f, "recorded", "SELECT state FROM review_set WHERE id='RS-1'")
	recordSet(t, f, 1, "families=['claude','openai']", 0)
	requestSet(t, f, 2, 1, "head", 0)
	reviewPass(t, f)
	wantState(t, f, "2", "SELECT count(*) FROM review_request WHERE set_id='RS-2' AND state='assigned'")
	result := ticketWrite(t, f, "human", "up", func(tx *store.Tx) (string, error) { return f.Control(tx, human, "up", "") }, 3)
	if !strings.Contains(result.Result, "cancel") || !strings.Contains(result.Result, "RS-2") {
		t.Fatal(result)
	}
	wantState(t, f, "resident", "SELECT value FROM kv WHERE key='review_mode'")
	agentsPass(t, f)
	reviewPass(t, f)
	wantState(t, f, "2", "SELECT count(*) FROM review_request WHERE set_id='RS-2' AND state='assigned'")
	ticketWrite(t, f, "human", "review cancel", func(tx *store.Tx) (string, error) { return f.CancelReview(tx, human, "RS-2") }, 0)
	control(t, f, human, "up", "", "")
	wantState(t, f, "subprocess", "SELECT value FROM kv WHERE key='review_mode'")
	// Editing back also waits for up to apply the new mode.
	f.Config.Reviews = "resident"
	agentsPass(t, f)
	reviewPass(t, f)
	wantState(t, f, "4", "SELECT count(*) FROM agent WHERE name LIKE '%-r%' AND desired='stopped' AND handle IS NULL")
	requestSet(t, f, 3, 1, "head", 3)
	recordSet(t, f, 2, "families=['claude','openai']", 0)
	wantState(t, f, "cancelled", "SELECT state FROM review_set WHERE id='RS-2'")
	out.Reset()
	if err := f.Read(context.Background(), Actor{"claude-r1", "reviewer"}, "whoami", "", false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "reviews: subprocess") {
		t.Fatal(out.String())
	}
}

func TestAppliedReviewModeKeepsAssignmentClock(t *testing.T) {
	f, _ := reviewerRuntime(t)
	control(t, f, Actor{"human", "human"}, "up", "", "")
	requestSet(t, f, 1, 1, "head", 0)
	reviewPass(t, f)
	f.Config.Reviews = "subprocess"
	reviewExec(t, f, "UPDATE agent SET last_hook='stop',last_hook_at='2026-11-05T00:00:00Z' WHERE name='claude-r1'")
	reviewExec(t, f, "UPDATE outbox SET delivered_at='2026-11-05T01:00:00Z' WHERE text='review RV-1 claim 1 assigned; run jax whoami'")
	setNow(t, 61)
	a, err := readAgent(f.Store.DB, "claude-r1")
	if err != nil {
		t.Fatal(err)
	}
	hung, err := f.hung(context.Background(), a)
	if err != nil || hung {
		t.Fatalf("assignment clock lost after config edit: hung=%v err=%v", hung, err)
	}
}

func TestRemovedReviewerRequeuesAndRetriesStop(t *testing.T) {
	for _, condition := range []string{"removed", "role changed", "failed stop"} {
		t.Run(condition, func(t *testing.T) {
			f, dir := reviewerRuntime(t)
			requestSet(t, f, 1, 1, "head", 0)
			reviewPass(t, f)
			old := specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name='claude-r1'")
			var agents []AgentConfig
			for _, a := range f.Config.Agents {
				if a.Name == "claude-r1" {
					if condition == "role changed" {
						a.Role = "worker"
					} else {
						continue
					}
				}
				agents = append(agents, a)
			}
			f.Config.Agents = agents
			fail, callsPath := filepath.Join(dir, "fail-stop"), filepath.Join(dir, "stop-calls")
			if condition == "failed stop" {
				realFake, err := exec.LookPath("jax-runtime-fake")
				if err != nil {
					t.Fatal(err)
				}
				wrapper := filepath.Join(filepath.Dir(realFake), "jax-runtime-retirement")
				script := `#!/bin/sh
if [ "$1" = stop ]; then
 printf 'stop\n' >> "$JAX_RETIRED_STOP_CALLS"
 if [ -f "$JAX_RETIRED_STOP_FAIL" ]; then printf '{"error":{"code":"fake","message":"stop failed"}}'; exit 1; fi
fi
exec "$JAX_RETIRED_REAL_RUNTIME" "$@"
`
				if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("JAX_RETIRED_REAL_RUNTIME", realFake)
				t.Setenv("JAX_RETIRED_STOP_FAIL", fail)
				t.Setenv("JAX_RETIRED_STOP_CALLS", callsPath)
				if err := os.WriteFile(fail, nil, 0600); err != nil {
					t.Fatal(err)
				}
				f.Config.Runtime = "retirement"
			}
			warnings, err := f.passAgents(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if condition == "failed stop" && len(warnings) != 1 {
				t.Fatalf("missing failed stop warning: %v", warnings)
			}
			reviewPass(t, f)
			wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='claude-r1'")
			wantState(t, f, "claude-r2/2", "SELECT reviewer||'/'||review_claim FROM review_request WHERE id='RV-1'")
			postReview(t, f, "RV-1", "claude-r1", 1, 3, "none=true")
			if condition == "failed stop" {
				wantState(t, f, old, "SELECT handle FROM agent WHERE name='claude-r1'")
				if err := os.Remove(fail); err != nil {
					t.Fatal(err)
				}
				agentsPass(t, f)
				data, err := os.ReadFile(callsPath)
				if err != nil || strings.Count(string(data), "stop\n") != 2 {
					t.Fatalf("stop not retried: %s %v", data, err)
				}
			}
			wantState(t, f, "0", "SELECT count(*) FROM agent WHERE name='claude-r1' AND handle IS NOT NULL")
			wantState(t, f, "0", "SELECT count(*) FROM log WHERE actor='claude-r1' AND kind='stop' AND json_extract(detail,'$.pending')=1")
		})
	}
}

func TestReviewsWaitWithoutBlockedItemsWhileDown(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(fmt.Sprintf("started=%v", started), func(t *testing.T) {
			f, _ := reviewerRuntime(t)
			human := Actor{"human", "human"}
			if started {
				control(t, f, human, "up", "", "")
			}
			requestSet(t, f, 1, 1, "head", 0)
			reviewPass(t, f)
			control(t, f, human, "down", "", "")
			if err := f.Pass(context.Background(), "", &bytes.Buffer{}); err != nil {
				t.Fatal(err)
			}
			wantState(t, f, "2", "SELECT count(*) FROM review_request WHERE state='queued'")
			wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='blocked' AND body LIKE 'no live % reviewer for RS-1'")
			control(t, f, human, "up", "", "")
			agentsPass(t, f)
			control(t, f, human, "stop", "claude-r1", "")
			control(t, f, human, "stop", "claude-r2", "")
			reviewPass(t, f)
			wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='blocked' AND body='no live claude reviewer for RS-1'")
		})
	}
}
