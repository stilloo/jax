package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func reviewerRuntime(t *testing.T) (Factory, string) {
	t.Helper()
	f, dir := fakeFreezeRuntime(t, residentFactory(t))
	ensureTestOrigin(t, f)
	var agents []AgentConfig
	for _, a := range f.Config.Agents {
		if a.Role == "reviewer" {
			a.CLI = []string{"agent"}
			agents = append(agents, a)
		}
	}
	f.Config.Agents = agents
	agentsPass(t, f)
	return f, dir
}
func reviewPass(t *testing.T, f Factory) {
	t.Helper()
	if err := f.passReviews(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func reviewExec(t *testing.T, f Factory, query string, args ...any) {
	t.Helper()
	if _, err := f.Store.DB.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}
func fakeReviewerState(t *testing.T, f Factory, dir, name, value string) {
	t.Helper()
	path := filepath.Join(dir, "state.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]map[string]any
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	handle := specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name=?", name)
	if state[handle] == nil {
		t.Fatal("missing runtime handle", handle)
	}
	state[handle]["state"] = value
	data, err = json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}
func TestReviewersSpawnAssignPostAndComplete(t *testing.T) {
	f, dir := reviewerRuntime(t)
	if err := f.createWorktree(context.Background(), store.Effect{Ticket: "T-1", Claim: 1}); err != nil {
		t.Fatal(err)
	}
	worktrees := gitSpec(t, filepath.Dir(f.Store.RepoPath), "worktree", "list", "--porcelain")
	requestSet(t, f, 1, 2, "head", 0)
	// The full pass must include review assignment after spawning agents.
	if err := f.Pass(context.Background(), "", &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "4", "SELECT count(*) FROM review_request WHERE state='assigned' AND review_claim=1")
	wantState(t, f, "4", "SELECT count(DISTINCT reviewer) FROM review_request WHERE state='assigned'")
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]struct {
		Cwd       string
		Doorbells []string
	}
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	for _, a := range f.Config.Agents {
		handle := specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name=?", a.Name)
		got := state[handle]
		if got.Cwd != filepath.Join(f.Store.Home, "homes", f.Store.Key, a.Name, "repo") || len(got.Doorbells) != 2 || !strings.Contains(got.Doorbells[0], "roles/reviewer.md") || !strings.HasPrefix(got.Doorbells[1], "review RV-") {
			t.Fatalf("spawn %+v", got)
		}
	}
	for _, a := range f.Config.Agents {
		if _, err := os.Stat(filepath.Join(f.Store.Home, "homes", f.Store.Key, a.Name, "repo")); err != nil {
			t.Fatalf("reviewer clone missing: %v", err)
		}
	}
	if got := gitSpec(t, filepath.Dir(f.Store.RepoPath), "worktree", "list", "--porcelain"); got != worktrees {
		t.Fatalf("reviewer created a claim worktree: %s", got)
	}
	for i, name := range []string{"claude-r1", "claude-r2", "openai-r1", "openai-r2"} {
		postReview(t, f, fmt.Sprintf("RV-%d", i+1), name, 1, 0, "none=true")
	}
	wantState(t, f, "complete", "SELECT state FROM review_set")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text='review round 1 of T-1 complete: RS-1'")
	reviewPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text='review round 1 of T-1 complete: RS-1'")
}
func TestReviewAssignmentEligibility(t *testing.T) {
	for _, condition := range []string{"stopped", "no handle", "exited", "stop pending", "restart pending", "stop flag", "busy", "posted in set", "role pending", "different idea"} {
		t.Run(condition, func(t *testing.T) {
			f, _ := reviewerRuntime(t)
			requestSet(t, f, 1, 2, "head", 0)
			switch condition {
			case "different idea":
				reviewExec(t, f, "INSERT INTO kv VALUES('session_idea:claude-r1','other')")
			case "stopped":
				reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='claude-r1'")
			case "no handle":
				reviewExec(t, f, "UPDATE agent SET handle=NULL WHERE name='claude-r1'")
			case "exited":
				reviewExec(t, f, "UPDATE agent SET last_state='exited' WHERE name='claude-r1'")
			case "stop flag":
				reviewExec(t, f, "UPDATE agent SET stop_for='human' WHERE name='claude-r1'")
			case "restart pending":
				reviewExec(t, f, "INSERT INTO kv VALUES('restart_pending:claude-r1','cut')")
			case "stop pending":
				agentLog(t, f, "claude-r1", "stop", "applied", "", `{"pending":true,"handle":"old"}`)
			case "role pending":
				reviewExec(t, f, "UPDATE outbox SET delivered_at=NULL WHERE agent='claude-r1'")
			case "busy":
				requestSet(t, f, 2, 1, "head", 0)
				assignReview(t, f, "RV-5", "claude-r1", 1)
			case "posted in set":
				assignReview(t, f, "RV-1", "claude-r1", 1)
				postReview(t, f, "RV-1", "claude-r1", 1, 0, "none=true")
			}
			reviewPass(t, f)
			wantState(t, f, "0", "SELECT count(*) FROM review_request WHERE reviewer='claude-r1' AND state='assigned' AND set_id='RS-1'")
			wantState(t, f, "1", "SELECT count(*) FROM review_request WHERE reviewer='claude-r2' AND state='assigned' AND set_id='RS-1'")
			wantState(t, f, "0", "SELECT count(*) FROM (SELECT reviewer FROM review_request WHERE state='assigned' GROUP BY reviewer HAVING count(*)>1)")
		})
	}
}
func TestReviewAssignmentOldestAndPreviousReviewer(t *testing.T) {
	f, _ := reviewerRuntime(t)
	requestSet(t, f, 1, 1, "head", 0)
	assignReview(t, f, "RV-1", "claude-r2", 1)
	postReview(t, f, "RV-1", "claude-r2", 1, 0, "none=true")
	waiveReview(t, f, "RS-1", "openai", 0)
	requestSet(t, f, 2, 1, "head", 0)
	requestSet(t, f, 3, 1, "head", 0)
	reviewPass(t, f)
	wantState(t, f, "claude-r2", "SELECT reviewer FROM review_request WHERE id='RV-3'")
	wantState(t, f, "claude-r1", "SELECT reviewer FROM review_request WHERE id='RV-5'")
	reviewPass(t, f)
	wantState(t, f, "4", "SELECT count(*) FROM review_request WHERE state='assigned'")
}
func TestReviewFamilyBlockedDeduplicatesAndWaitsForBusyPool(t *testing.T) {
	f, _ := reviewerRuntime(t)
	requestSet(t, f, 1, 2, "head", 0)
	reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name LIKE 'claude-%'")
	reviewPass(t, f)
	reviewPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='blocked' AND state='open' AND ticket IS NULL AND body='no live claude reviewer for RS-1'")
	reviewExec(t, f, "UPDATE item SET state='answered' WHERE kind='blocked'")
	reviewPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='blocked' AND state='open'")
	requestSet(t, f, 2, 1, "head", 0)
	reviewPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM item WHERE body='no live openai reviewer for RS-2'")
	control(t, f, Actor{"human", "human"}, "start", "claude-r1", "")
	reviewPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM review_request WHERE set_id='RS-1' AND reviewer='claude-r1' AND state='assigned'")
}
func TestReviewerLossRequeues(t *testing.T) {
	for _, loss := range []string{"restart", "human stop", "down", "exit", "hang", "restart limit"} {
		t.Run(loss, func(t *testing.T) {
			f, dir := reviewerRuntime(t)
			requestSet(t, f, 1, 1, "head", 0)
			reviewPass(t, f)
			old := specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name='claude-r1'")
			switch loss {
			case "restart":
				if _, err := f.stopSession(context.Background(), "claude-r1", old, "", "delivery", 0); err != nil {
					t.Fatal(err)
				}
			case "human stop", "down":
				command, name := "stop", "claude-r1"
				if loss == "down" {
					command, name = "down", ""
				}
				control(t, f, Actor{"human", "human"}, command, name, "")
			case "exit":
				fakeReviewerState(t, f, dir, "claude-r1", "exited")
				agentsPass(t, f)
			case "hang", "restart limit":
				fakeReviewerState(t, f, dir, "claude-r1", "working")
				reviewExec(t, f, "UPDATE agent SET last_hook='stop',last_hook_at='2026-11-05T00:00:00Z' WHERE name='claude-r1'")
				if loss == "restart limit" {
					for i := 0; i < 2; i++ {
						agentLog(t, f, "claude-r1", "restart", "applied", "", fmt.Sprintf(`{"generation":%d,"reason":"hung"}`, i-2))
					}
				}
				setNow(t, 16)
				agentsPass(t, f)
			}
			wantState(t, f, "queued/1", "SELECT state||'/'||review_claim FROM review_request WHERE id='RV-1'")
			postReview(t, f, "RV-1", "claude-r1", 1, 3, "none=true")
			if loss == "restart limit" {
				wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='claude-r1'")
				wantState(t, f, "0", "SELECT count(*) FROM agent WHERE name='claude-r1' AND handle IS NOT NULL")
				wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='dead' AND body='claude-r1 restarted 3 times in an hour'")
				data, err := os.ReadFile(filepath.Join(dir, "state.json"))
				if err != nil {
					t.Fatal(err)
				}
				var state map[string]struct{ State string }
				if err := json.Unmarshal(data, &state); err != nil {
					t.Fatal(err)
				}
				if state[old].State != "exited" {
					t.Fatal("limited reviewer still running")
				}
				setNow(t, 77)
				agentsPass(t, f)
				wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='claude-r1'")
			}
			if loss != "down" {
				reviewPass(t, f)
				wantState(t, f, "assigned/2", "SELECT state||'/'||review_claim FROM review_request WHERE id='RV-1'")
			}
		})
	}
}
func TestReviewerHungUsesAssignmentDeliveryAndLatestHook(t *testing.T) {
	for _, tc := range []struct {
		name, hook, hookAt, delivery string
		minute                       int
		hung                         bool
	}{
		{"undelivered", "stop", "2026-11-05T00:00:00Z", "", 100, false},
		{"new assignment", "stop", "2026-11-05T00:00:00Z", "2026-11-05T01:00:00Z", 61, false},
		{"delivery expired", "stop", "2026-11-05T00:00:00Z", "2026-11-05T01:00:00Z", 76, true},
		{"latest hook", "stop", "2026-11-05T01:10:00Z", "2026-11-05T01:00:00Z", 76, false},
		{"pre tool threshold", "pre_tool", "2026-11-05T01:01:00Z", "2026-11-05T01:00:00Z", 121, false},
		{"pre tool expired", "pre_tool", "2026-11-05T01:01:00Z", "2026-11-05T01:00:00Z", 182, true},
		{"no hook", "", "", "2026-11-05T01:00:00Z", 76, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := reviewerRuntime(t)
			requestSet(t, f, 1, 1, "head", 0)
			reviewPass(t, f)
			reviewExec(t, f, "UPDATE agent SET last_hook=?,last_hook_at=? WHERE name='claude-r1'", tc.hook, tc.hookAt)
			reviewExec(t, f, "UPDATE outbox SET delivered_at=NULLIF(?,'') WHERE text='review RV-1 claim 1 assigned; run jax whoami'", tc.delivery)
			setNow(t, tc.minute)
			a, err := readAgent(f.Store.DB, "claude-r1")
			if err != nil {
				t.Fatal(err)
			}
			if !a.Eligible {
				t.Fatal("assigned reviewer is not eligible for hung detection")
			}
			got, err := f.hung(context.Background(), a)
			if err != nil || got != tc.hung {
				t.Fatalf("hung=%v want %v: %v", got, tc.hung, err)
			}
		})
	}
}
func TestReviewRequeueCompareAndSwap(t *testing.T) {
	f := residentFactory(t)
	requestSet(t, f, 1, 1, "head", 0)
	assignReview(t, f, "RV-1", "claude-r1", 2)
	runBookkeep(t, f, func(tx *store.Tx) error { return requeueReview(tx, "RV-1", 1) })
	wantState(t, f, "assigned/2", "SELECT state||'/'||review_claim FROM review_request WHERE id='RV-1'")
	postReview(t, f, "RV-1", "claude-r1", 2, 0, "none=true")
	runBookkeep(t, f, func(tx *store.Tx) error { return requeueReview(tx, "RV-1", 2) })
	wantState(t, f, "posted/none=true", "SELECT state||'/'||verdict FROM review_request WHERE id='RV-1'")
	assignReview(t, f, "RV-2", "openai-r1", 1)
	runBookkeep(t, f, func(tx *store.Tx) error { return requeueReview(tx, "RV-2", 1) })
	wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE text='review RV-2 claim 1 assigned; run jax whoami' AND delivered_at IS NULL")
	postReview(t, f, "RV-2", "openai-r1", 1, 3, "none=true")
}
func TestReviewPostRacesRequeue(t *testing.T) {
	for _, order := range []string{"post first", "requeue first", "concurrent"} {
		t.Run(order, func(t *testing.T) {
			for i := 0; i < 8; i++ {
				f := residentFactory(t)
				requestSet(t, f, 1, 1, "head", 0)
				assignReview(t, f, "RV-1", "claude-r1", 1)
				var wg sync.WaitGroup
				start := make(chan struct{})
				posted, requeued := make(chan struct{}), make(chan struct{})
				var result store.Result
				var postErr, requeueErr error
				wg.Add(2)
				go func() {
					defer wg.Done()
					defer close(posted)
					<-start
					if order == "requeue first" {
						<-requeued
					}
					result, postErr = f.Store.Write(context.Background(), store.Request{Actor: "claude-r1", Command: "review post"}, func(tx *store.Tx) (string, error) {
						return f.PostReview(tx, Actor{"claude-r1", "reviewer"}, "RV-1", 1, []byte("none=true"))
					})
				}()
				go func() {
					defer wg.Done()
					defer close(requeued)
					<-start
					if order == "post first" {
						<-posted
					}
					requeueErr = f.Store.Bookkeep(context.Background(), store.Request{Actor: "pass", Command: "requeue"}, func(tx *store.Tx) error { return requeueReview(tx, "RV-1", 1) })
				}()
				close(start)
				wg.Wait()
				if postErr != nil || requeueErr != nil {
					t.Fatalf("post: %v, requeue: %v", postErr, requeueErr)
				}
				if order == "post first" && result.Code != 0 {
					t.Fatalf("post did not commit: %+v", result)
				}
				if result.Code == 0 {
					wantState(t, f, "posted/none=true", "SELECT state||'/'||verdict FROM review_request WHERE id='RV-1'")
				} else {
					if result.Code != 3 || result.Result != "rejected:not the current claim of RV-1" {
						t.Fatalf("unexpected post result: %+v", result)
					}
					wantState(t, f, "queued/none", "SELECT state||'/'||COALESCE(verdict,'none') FROM review_request WHERE id='RV-1'")
				}
			}
		})
	}
}

func TestReviewerCrashLimitRequiresHumanStart(t *testing.T) {
	f, dir := reviewerRuntime(t)
	for i := 0; i < 3; i++ {
		fakeReviewerState(t, f, dir, "claude-r1", "exited")
		agentsPass(t, f)
	}
	wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='claude-r1'")
	control(t, f, Actor{"human", "human"}, "start", "claude-r1", "")
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM agent WHERE name='claude-r1' AND desired='running' AND handle IS NOT NULL")
}
func TestReviewerRoleFileAndRefresh(t *testing.T) {
	f, _ := fakeFreezeRuntime(t, residentFactory(t))
	ensureTestOrigin(t, f)
	f.Config.Agents = f.Config.Agents[len(f.Config.Agents)-2:]
	role := filepath.Join(f.Store.Home, "reviewer-custom.md")
	if err := os.WriteFile(role, []byte("Custom reviewer"), 0600); err != nil {
		t.Fatal(err)
	}
	f.Config.Agents[0].RoleFile = role
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text=?", "You are openai-r1 in jax. Read "+role+", then run jax whoami")
	dir := filepath.Join(filepath.Dir(f.Store.Path), "roles")
	original := readFile(t, filepath.Join(dir, "reviewer.md"))
	for _, name := range []string{"reviewer.md", filepath.Join(".shipped", "reviewer.md")} {
		writeFile(t, filepath.Join(dir, name), []byte("old shipped reviewer"))
	}
	if err := writeRoleFiles(dir); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(dir, "reviewer.md")) != original {
		t.Fatal("unedited reviewer role did not refresh")
	}
	writeFile(t, filepath.Join(dir, "reviewer.md"), []byte("Human edited reviewer"))
	if err := writeRoleFiles(dir); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(dir, "reviewer.md")) != "Human edited reviewer" {
		t.Fatal("edited reviewer role overwritten")
	}
}

func TestReviewAssignmentOrdersSetsByRequestTime(t *testing.T) {
	f, _ := reviewerRuntime(t)
	requestSet(t, f, 1, 1, "head", 0)
	requestSet(t, f, 2, 1, "head", 0)
	reviewExec(t, f, "UPDATE review_set SET requested_at=CASE id WHEN 'RS-1' THEN '2026-11-05T02:00:00Z' ELSE '2026-11-05T01:00:00Z' END")
	reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name LIKE '%-r2'")
	reviewPass(t, f)
	wantState(t, f, "2", "SELECT count(*) FROM review_request WHERE set_id='RS-2' AND state='assigned'")
	wantState(t, f, "2", "SELECT count(*) FROM review_request WHERE set_id='RS-1' AND state='queued'")
}
func TestReviewsIgnoreClosedSets(t *testing.T) {
	f, _ := reviewerRuntime(t)
	for i, state := range []string{"cancelled", "complete", "recorded"} {
		requestSet(t, f, i+1, 1, "head", 0)
		reviewExec(t, f, "UPDATE review_set SET state=? WHERE round=?", state, i+1)
	}
	reviewPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM review_request WHERE state='assigned'")
}
func TestReviewerLimitBlocksUnavailableFamily(t *testing.T) {
	f, dir := reviewerRuntime(t)
	control(t, f, Actor{"human", "human"}, "stop", "claude-r2", "")
	requestSet(t, f, 1, 1, "head", 0)
	reviewPass(t, f)
	for i := 0; i < 3; i++ {
		fakeReviewerState(t, f, dir, "claude-r1", "exited")
		agentsPass(t, f)
		reviewPass(t, f)
	}
	wantState(t, f, "queued", "SELECT state FROM review_request WHERE id='RV-1'")
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='blocked' AND state='open' AND body='no live claude reviewer for RS-1'")
}
