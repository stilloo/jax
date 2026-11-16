package core

import (
	"context"
	"fmt"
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
			for i := 0; i < 3; i++ {
				runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "restart_pending:claude-r1", reason) })
				agentsPass(t, f)
			}
			fakeReviewerState(t, f, dir, "claude-r1", "exited")
			agentsPass(t, f)
			// Planned restarts neither consume the crash budget nor obey an exhausted one.
			runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "restart_pending:claude-r1", reason) })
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
