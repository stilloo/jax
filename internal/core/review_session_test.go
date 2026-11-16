package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func sessionIdea(t *testing.T, f Factory, name, idea string) {
	t.Helper()
	runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "session_idea:"+name, idea) })
}

func TestReviewSessionIdeaCommitsWithAssignment(t *testing.T) {
	f, _ := reviewerRuntime(t)
	requestSet(t, f, 1, 1, "head", 0)
	reviewExec(t, f, `CREATE TRIGGER fail_session BEFORE INSERT ON kv WHEN NEW.key LIKE 'session_idea:%' BEGIN SELECT RAISE(ABORT,'session failure');END`)
	if err := f.passReviews(context.Background()); err == nil || !strings.Contains(err.Error(), "session failure") {
		t.Fatalf("expected session write failure: %v", err)
	}
	wantState(t, f, "2", "SELECT count(*) FROM review_request WHERE state='queued' AND review_claim=0")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'session_idea:%'")
	wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE text LIKE 'review RV-%'")
	reviewExec(t, f, "DROP TRIGGER fail_session")
	reviewPass(t, f)
	wantState(t, f, "2", "SELECT count(*) FROM kv WHERE key LIKE 'session_idea:%' AND value='v1'")
	wantState(t, f, "2", "SELECT count(*) FROM review_request WHERE state='assigned' AND review_claim=1")
}

func TestReviewSessionPreference(t *testing.T) {
	for _, tc := range []struct {
		name, first, second, previous, want string
	}{
		{"warm before fresh", "", "v1", "", "claude-r2"},
		{"previous before warm", "", "v1", "claude-r1", "claude-r1"},
		{"previous before config order", "v1", "v1", "claude-r2", "claude-r2"},
		{"previous with wrong idea", "v1", "other", "claude-r2", "claude-r1"},
		{"warm tie uses config order", "v1", "v1", "", "claude-r1"},
		{"fresh tie uses config order", "", "", "", "claude-r1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := reviewerRuntime(t)
			if tc.previous != "" {
				requestSet(t, f, 1, 1, "head", 0)
				assignReview(t, f, "RV-1", tc.previous, 1)
				postReview(t, f, "RV-1", tc.previous, 1, 0, "none=true")
				waiveReview(t, f, "RS-1", "openai", 0)
			}
			if tc.first != "" {
				sessionIdea(t, f, "claude-r1", tc.first)
			}
			if tc.second != "" {
				sessionIdea(t, f, "claude-r2", tc.second)
			}
			requestSet(t, f, 2, 1, "head", 0)
			reviewPass(t, f)
			wantState(t, f, tc.want, "SELECT reviewer FROM review_request r JOIN review_set s ON s.id=r.set_id WHERE s.round=2 AND r.family='claude'")
			wantState(t, f, "v1", "SELECT value FROM kv WHERE key=?", "session_idea:"+tc.want)
			wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'restart_pending:%'")
		})
	}
}

func TestReviewerIdeaRestartChoosesFewestOpenSets(t *testing.T) {
	for _, tie := range []bool{false, true} {
		t.Run(fmt.Sprintf("tie=%v", tie), func(t *testing.T) {
			f, _ := reviewerRuntime(t)
			sessionIdea(t, f, "claude-r1", "first")
			sessionIdea(t, f, "claude-r2", "second")
			agentsPass(t, f)
			// All-waived rounds stay open; finished rounds do not reserve context.
			for i, idea := range []string{"first", "first", "second", "second", "second"} {
				round := i + 1
				requestSet(t, f, round, 1, "head", 0)
				reviewExec(t, f, "UPDATE review_set SET idea=? WHERE round=?", idea, round)
				if round >= 4 {
					id := fmt.Sprintf("RV-%d", round*2-1)
					assignReview(t, f, id, "claude-r2", 1)
					postReview(t, f, id, "claude-r2", 1, 0, "none=true")
				} else {
					waiveReview(t, f, fmt.Sprintf("RS-%d", round), "claude", 0)
				}
				waiveReview(t, f, fmt.Sprintf("RS-%d", round), "openai", 0)
			}
			ticketWrite(t, f, "human", "review cancel", func(tx *store.Tx) (string, error) {
				return f.CancelReview(tx, Actor{"human", "human"}, "RS-5")
			}, 0)
			if tie {
				ticketWrite(t, f, "human", "review cancel", func(tx *store.Tx) (string, error) {
					return f.CancelReview(tx, Actor{"human", "human"}, "RS-2")
				}, 0)
			}
			requestSet(t, f, 6, 1, "head", 0)
			reviewPass(t, f)
			chosen := "claude-r2"
			if tie {
				chosen = "claude-r1"
			}
			wantState(t, f, "1", "SELECT count(*) FROM kv WHERE key LIKE 'restart_pending:%'")
			wantState(t, f, "idea", "SELECT value FROM kv WHERE key=?", "restart_pending:"+chosen)
			wantState(t, f, "queued/0", "SELECT state||'/'||review_claim FROM review_request WHERE id='RV-11'")
			agentsPass(t, f)
			wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key IN (?,?)", "session_idea:"+chosen, "restart_pending:"+chosen)
			wantState(t, f, "1", "SELECT count(*) FROM log WHERE actor=? AND kind='restart' AND json_extract(detail,'$.reason')='idea'", chosen)
			// Keep the fresh session unavailable until its role is delivered.
			reviewExec(t, f, "UPDATE outbox SET delivered_at=NULL WHERE agent=? AND text LIKE 'You are %'", chosen)
			reviewPass(t, f)
			wantState(t, f, "queued/0", "SELECT state||'/'||review_claim FROM review_request WHERE id='RV-11'")
			wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'restart_pending:%'")
			reviewExec(t, f, "UPDATE outbox SET delivered_at='2026-11-05T00:00:00Z' WHERE agent=? AND text LIKE 'You are %'", chosen)
			reviewPass(t, f)
			wantState(t, f, chosen+"/1", "SELECT reviewer||'/'||review_claim FROM review_request WHERE id='RV-11'")
			wantState(t, f, "v1", "SELECT value FROM kv WHERE key=?", "session_idea:"+chosen)
			agentsPass(t, f)
			reviewPass(t, f)
			wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='restart'")
			wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'restart_pending:%'")
		})
	}
}

func TestReviewerIdeaRestartRequiresFreeCandidate(t *testing.T) {
	for _, condition := range []string{"busy", "same set", "stopped", "no handle", "exited", "stop flag", "stop pending", "restart pending"} {
		t.Run(condition, func(t *testing.T) {
			f, _ := reviewerRuntime(t)
			sessionIdea(t, f, "claude-r1", "other")
			reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='claude-r2'")
			requestSet(t, f, 1, 2, "head", 0)
			switch condition {
			case "busy":
				requestSet(t, f, 2, 1, "head", 0)
				assignReview(t, f, "RV-5", "claude-r1", 1)
			case "same set":
				assignReview(t, f, "RV-1", "claude-r1", 1)
				postReview(t, f, "RV-1", "claude-r1", 1, 0, "none=true")
			case "stopped":
				reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='claude-r1'")
			case "no handle":
				reviewExec(t, f, "UPDATE agent SET handle=NULL WHERE name='claude-r1'")
			case "exited":
				reviewExec(t, f, "UPDATE agent SET last_state='exited' WHERE name='claude-r1'")
			case "stop flag":
				reviewExec(t, f, "UPDATE agent SET stop_for='human' WHERE name='claude-r1'")
			case "stop pending":
				agentLog(t, f, "claude-r1", "stop", "applied", "", `{"pending":true,"handle":"old"}`)
			case "restart pending":
				reviewExec(t, f, "INSERT INTO kv VALUES('restart_pending:claude-r1','review_cap')")
			}
			reviewPass(t, f)
			wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'restart_pending:%' AND value='idea'")
		})
	}
}

func postSixReviews(t *testing.T, f Factory) {
	t.Helper()
	reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='claude-r2'")
	for round := 1; round <= 6; round++ {
		requestSet(t, f, round, 1, "head", 0)
		reviewPass(t, f)
		wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='restart_pending:claude-r1'")
		postReview(t, f, fmt.Sprintf("RV-%d", round*2-1), "claude-r1", 1, 0, "none=true")
		waiveReview(t, f, fmt.Sprintf("RS-%d", round), "openai", 0)
	}
}

func TestReviewerCapRestartsAfterSixPosts(t *testing.T) {
	f, _ := reviewerRuntime(t)
	postSixReviews(t, f)
	ticketWrite(t, f, "human", "review cancel", func(tx *store.Tx) (string, error) {
		return f.CancelReview(tx, Actor{"human", "human"}, "RS-1")
	}, 0)
	requestSet(t, f, 7, 1, "head", 0)
	reviewPass(t, f)
	wantState(t, f, "review_cap", "SELECT value FROM kv WHERE key='restart_pending:claude-r1'")
	wantState(t, f, "queued/0", "SELECT state||'/'||review_claim FROM review_request WHERE id='RV-13'")
	agentsPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key IN ('session_idea:claude-r1','restart_pending:claude-r1')")
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='review_cap'")
	// The test clock has not advanced: old posts still belong to the retired session.
	reviewPass(t, f)
	wantState(t, f, "claude-r1/1", "SELECT reviewer||'/'||review_claim FROM review_request WHERE id='RV-13'")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'restart_pending:%'")
	postReview(t, f, "RV-13", "claude-r1", 1, 0, "none=true")
	reviewPass(t, f)
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='restart'")
}

func TestReviewerCapWaitsForHeldRequest(t *testing.T) {
	f, _ := reviewerRuntime(t)
	postSixReviews(t, f)
	requestSet(t, f, 7, 1, "head", 0)
	assignReview(t, f, "RV-13", "claude-r1", 1)
	reviewPass(t, f)
	agentsPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='restart_pending:claude-r1'")
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE actor='claude-r1' AND kind='restart'")
	wantState(t, f, "assigned/1", "SELECT state||'/'||review_claim FROM review_request WHERE id='RV-13'")
	postReview(t, f, "RV-13", "claude-r1", 1, 0, "none=true")
	reviewPass(t, f)
	wantState(t, f, "review_cap", "SELECT value FROM kv WHERE key='restart_pending:claude-r1'")
}

func TestReviewerPlannedRestartDoesNotInterruptRequest(t *testing.T) {
	for _, reason := range []string{"idea", "review_cap"} {
		t.Run(reason, func(t *testing.T) {
			f, dir := reviewerRuntime(t)
			requestSet(t, f, 1, 1, "head", 0)
			reviewPass(t, f)
			if reason == "idea" {
				reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='claude-r2'")
				requestSet(t, f, 2, 1, "head", 0)
				reviewExec(t, f, "UPDATE review_set SET idea='next' WHERE id='RS-2'")
				runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "review_restart:RV-3", "claude-r1") })
			}
			runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "restart_pending:claude-r1", reason) })
			agentsPass(t, f)
			wantState(t, f, "0", "SELECT count(*) FROM log WHERE actor='claude-r1' AND kind='restart'")
			wantState(t, f, "assigned/1", "SELECT state||'/'||review_claim FROM review_request WHERE id='RV-1'")
			postReview(t, f, "RV-1", "claude-r1", 1, 0, "none=true")
			fakeReviewerState(t, f, dir, "claude-r1", "working")
			agentsPass(t, f)
			wantState(t, f, "0", "SELECT count(*) FROM log WHERE actor='claude-r1' AND kind='restart'")
			fakeReviewerState(t, f, dir, "claude-r1", "idle")
			agentsPass(t, f)
			wantState(t, f, "1", "SELECT count(*) FROM log WHERE actor='claude-r1' AND kind='restart' AND json_extract(detail,'$.reason')=?", reason)
		})
	}
}

func TestReviewerPlannedRestartsAreExempt(t *testing.T) {
	for _, reason := range []string{"cut", "idea", "review_cap"} {
		t.Run(reason, func(t *testing.T) {
			f, dir := reviewerRuntime(t)
			fakeReviewerState(t, f, dir, "claude-r1", "exited")
			agentsPass(t, f)
			if reason == "idea" {
				requestSet(t, f, 1, 1, "head", 0)
				reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='claude-r2'")
			}
			markRestart := func() {
				t.Helper()
				if reason == "idea" {
					sessionIdea(t, f, "claude-r1", "other")
					runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "review_restart:RV-1", "claude-r1") })
				}
				runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "restart_pending:claude-r1", reason) })
			}
			for i := 0; i < 3; i++ {
				markRestart()
				agentsPass(t, f)
			}
			fakeReviewerState(t, f, dir, "claude-r1", "exited")
			agentsPass(t, f)
			// Planned restarts neither consume the crash budget nor obey an exhausted one.
			markRestart()
			agentsPass(t, f)
			wantState(t, f, "4", "SELECT count(*) FROM log WHERE actor='claude-r1' AND kind='restart' AND json_extract(detail,'$.reason')=?", reason)
			wantState(t, f, "2", "SELECT count(*) FROM log WHERE actor='claude-r1' AND kind='restart' AND json_extract(detail,'$.reason')='exit'")
			wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='dead'")
			wantState(t, f, "running", "SELECT desired FROM agent WHERE name='claude-r1'")
			fakeReviewerState(t, f, dir, "claude-r1", "exited")
			agentsPass(t, f)
			wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='claude-r1'")
			wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='dead' AND body='claude-r1 restarted 3 times in an hour'")
		})
	}
}

func TestReviewerSessionRulesSkipSubprocessMode(t *testing.T) {
	f, _ := reviewerRuntime(t)
	postSixReviews(t, f)
	sessionIdea(t, f, "claude-r1", "other")
	requestSet(t, f, 7, 1, "head", 0)
	runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "review_mode", "subprocess") })
	reviewPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'restart_pending:%'")
	wantState(t, f, "other", "SELECT value FROM kv WHERE key='session_idea:claude-r1'")
	wantState(t, f, "2", "SELECT count(*) FROM review_request WHERE set_id='RS-7' AND state='queued'")
}

func TestReviewerIdeaRestartRequiresIdleCandidate(t *testing.T) {
	for _, tc := range []struct {
		state, hook, want string
	}{
		{"working", "stop", "claude-r2"},
		{"unknown", "stop", "claude-r2"},
		{"unsupported", "pre_tool", "claude-r2"},
		{"unsupported", "stop", "claude-r1"},
		{"idle", "pre_tool", "claude-r1"},
	} {
		t.Run(tc.state+"/"+tc.hook, func(t *testing.T) {
			f, dir := reviewerRuntime(t)
			sessionIdea(t, f, "claude-r1", "first")
			sessionIdea(t, f, "claude-r2", "second")
			fakeReviewerState(t, f, dir, "claude-r1", tc.state)
			reviewExec(t, f, "UPDATE agent SET last_hook=? WHERE name='claude-r1'", tc.hook)
			agentsPass(t, f)
			requestSet(t, f, 1, 1, "head", 0)
			reviewPass(t, f)
			wantState(t, f, "restart_pending:"+tc.want, "SELECT key FROM kv WHERE key LIKE 'restart_pending:%' AND value='idea'")
		})
	}
}

func pendingIdeaRestart(t *testing.T) (Factory, string) {
	t.Helper()
	f, dir := reviewerRuntime(t)
	sessionIdea(t, f, "claude-r1", "first")
	sessionIdea(t, f, "claude-r2", "second")
	agentsPass(t, f)
	requestSet(t, f, 1, 1, "head", 0)
	reviewPass(t, f)
	wantState(t, f, "idea", "SELECT value FROM kv WHERE key='restart_pending:claude-r1'")
	return f, dir
}

func TestReviewerIdeaRestartStaysWithRequestAcrossPasses(t *testing.T) {
	f, dir := pendingIdeaRestart(t)
	// The runtime becomes busy after selection, so liveness must defer the stop.
	fakeReviewerState(t, f, dir, "claude-r1", "working")
	for i := 0; i < 4; i++ {
		agentsPass(t, f)
		reviewPass(t, f)
		wantState(t, f, "1", "SELECT count(*) FROM kv WHERE key LIKE 'restart_pending:%' AND value='idea'")
		wantState(t, f, "claude-r1", "SELECT value FROM kv WHERE key='review_restart:RV-1'")
		wantState(t, f, "queued/0", "SELECT state||'/'||review_claim FROM review_request WHERE id='RV-1'")
		wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='restart'")
	}
	fakeReviewerState(t, f, dir, "claude-r1", "idle")
	agentsPass(t, f)
	reviewPass(t, f)
	wantState(t, f, "claude-r1/1", "SELECT reviewer||'/'||review_claim FROM review_request WHERE id='RV-1'")
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='idea'")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'review_restart:%' OR key LIKE 'restart_pending:%'")
}

func TestReviewerIdeaRestartWithdrawsWhenUnneeded(t *testing.T) {
	for _, outcome := range []string{"warm assignment", "cancelled", "waived"} {
		for _, agentsFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/agentsFirst=%v", outcome, agentsFirst), func(t *testing.T) {
				f, _ := pendingIdeaRestart(t)
				switch outcome {
				case "warm assignment":
					sessionIdea(t, f, "claude-r2", "v1")
				case "cancelled":
					ticketWrite(t, f, "human", "review cancel", func(tx *store.Tx) (string, error) {
						return f.CancelReview(tx, Actor{"human", "human"}, "RS-1")
					}, 0)
				case "waived":
					waiveReview(t, f, "RS-1", "claude", 0)
				}
				// Other planned reasons have independent causes and must survive pruning.
				runBookkeep(t, f, func(tx *store.Tx) error {
					if err := setKV(tx, "restart_pending:openai-r1", "cut"); err != nil {
						return err
					}
					return setKV(tx, "restart_pending:openai-r2", "review_cap")
				})
				if agentsFirst {
					agentsPass(t, f)
				}
				reviewPass(t, f)
				wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='restart_pending:claude-r1' OR key LIKE 'review_restart:%'")
				if !agentsFirst {
					wantState(t, f, "cut", "SELECT value FROM kv WHERE key='restart_pending:openai-r1'")
					wantState(t, f, "review_cap", "SELECT value FROM kv WHERE key='restart_pending:openai-r2'")
				}
				agentsPass(t, f)
				wantState(t, f, "0", "SELECT count(*) FROM log WHERE actor='claude-r1' AND kind='restart'")
				wantState(t, f, "first", "SELECT value FROM kv WHERE key='session_idea:claude-r1'")
				if outcome == "warm assignment" {
					wantState(t, f, "claude-r2/1", "SELECT reviewer||'/'||review_claim FROM review_request WHERE id='RV-1'")
				}
			})
		}
	}
}

func TestReviewerWhoamiPrintsSessionIdea(t *testing.T) {
	f, _ := reviewerRuntime(t)
	for _, idea := range []string{"none", "project-idea"} {
		if idea != "none" {
			sessionIdea(t, f, "claude-r1", idea)
		}
		var out bytes.Buffer
		if err := f.Read(context.Background(), Actor{"claude-r1", "reviewer"}, "whoami", "", false, &out); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "session idea: "+idea+"\n") {
			t.Fatal(out.String())
		}
	}
}

func TestReviewerIdeaStopRechecksDemand(t *testing.T) {
	f, _ := pendingIdeaRestart(t)
	ticketWrite(t, f, "human", "review cancel", func(tx *store.Tx) (string, error) {
		return f.CancelReview(tx, Actor{"human", "human"}, "RS-1")
	}, 0)
	handle := specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name='claude-r1'")
	ready, err := f.stopSession(context.Background(), "claude-r1", handle, "", "idea", 0)
	if err != nil || ready {
		t.Fatal(ready, err)
	}
	wantState(t, f, handle, "SELECT handle FROM agent WHERE name='claude-r1'")
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE actor='claude-r1' AND kind IN ('stop','restart')")
	wantState(t, f, "first", "SELECT value FROM kv WHERE key='session_idea:claude-r1'")
}

func TestReviewerFailedIdeaStopReleasesRequest(t *testing.T) {
	f, dir := pendingIdeaRestart(t)
	old := specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name='claude-r1'")
	realFake, err := exec.LookPath("jax-runtime-fake")
	if err != nil {
		t.Fatal(err)
	}
	fail := filepath.Join(dir, "fail-stop")
	wrapper := filepath.Join(filepath.Dir(realFake), "jax-runtime-idea-stop")
	script := `#!/bin/sh
if [ "$1" = stop ]; then
 request=$(cat)
 if [ "$request" = "{\"handle\":\"$JAX_IDEA_STOP_HANDLE\"}" ] && [ -f "$JAX_IDEA_STOP_FAIL" ]; then
  printf '{"error":{"code":"fake","message":"stop failed"}}'
  exit 1
 fi
 printf '%s' "$request" | "$JAX_IDEA_REAL_RUNTIME" "$@"
else
 exec "$JAX_IDEA_REAL_RUNTIME" "$@"
fi
`
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fail, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JAX_IDEA_REAL_RUNTIME", realFake)
	t.Setenv("JAX_IDEA_STOP_HANDLE", old)
	t.Setenv("JAX_IDEA_STOP_FAIL", fail)
	f.Config.Runtime = "idea-stop"
	failAgents := func() {
		t.Helper()
		warnings, err := f.passAgents(context.Background())
		if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0].Error(), "runtime stop claude-r1") {
			t.Fatalf("expected r1 stop failure: warnings=%v err=%v", warnings, err)
		}
	}
	failAgents()
	marker := specValue(t, f.Store.DB, "SELECT id FROM log WHERE actor='claude-r1' AND kind='stop' AND json_extract(detail,'$.pending')=1 AND json_extract(detail,'$.failed')=1")
	reviewPass(t, f)
	wantState(t, f, "claude-r2", "SELECT value FROM kv WHERE key='review_restart:RV-1'")
	wantState(t, f, "idea", "SELECT value FROM kv WHERE key='restart_pending:claude-r1'")
	wantState(t, f, "idea", "SELECT value FROM kv WHERE key='restart_pending:claude-r2'")
	wantState(t, f, "queued/0", "SELECT state||'/'||review_claim FROM review_request WHERE id='RV-1'")
	failAgents()
	reviewPass(t, f)
	wantState(t, f, "claude-r2/1", "SELECT reviewer||'/'||review_claim FROM review_request WHERE id='RV-1'")
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE actor='claude-r2' AND kind='restart' AND json_extract(detail,'$.reason')='idea'")
	wantState(t, f, "v1", "SELECT value FROM kv WHERE key='session_idea:claude-r2'")
	wantState(t, f, old, "SELECT handle FROM agent WHERE name='claude-r1'")
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE id=? AND json_extract(detail,'$.pending')=1", marker)
	wantState(t, f, "2", "SELECT count(*) FROM log WHERE kind='side_effect' AND detail='runtime stop claude-r1' AND result LIKE 'failed:%'")
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	agentsPass(t, f)
	reviewPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE id=? AND json_extract(detail,'$.pending')=0 AND json_extract(detail,'$.stopped')=1", marker)
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE actor='claude-r1' AND kind='restart' AND json_extract(detail,'$.reason')='idea'")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='restart_pending:claude-r1' OR key LIKE 'review_restart:%'")
	wantState(t, f, "claude-r2/1", "SELECT reviewer||'/'||review_claim FROM review_request WHERE id='RV-1'")
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]struct{ State string }
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	if state[old].State != "exited" {
		t.Fatal("old reviewer session was not stopped", state[old])
	}
}

func TestReviewerStoppedReservationReleasesRequest(t *testing.T) {
	f, _ := pendingIdeaRestart(t)
	reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='claude-r1'")
	reviewPass(t, f)
	wantState(t, f, "claude-r2", "SELECT value FROM kv WHERE key='review_restart:RV-1'")
	agentsPass(t, f)
	reviewPass(t, f)
	wantState(t, f, "claude-r2/1", "SELECT reviewer||'/'||review_claim FROM review_request WHERE id='RV-1'")
	wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='claude-r1'")
}
