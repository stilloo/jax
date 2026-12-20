package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

var earlyOwner = Actor{"worker-1", "worker"}

func earlyFixture(t *testing.T) Factory {
	t.Helper()
	f := remoteFactory(t)
	for i := range f.Config.Agents {
		if f.Config.Agents[i].Name == earlyOwner.Name {
			f.Config.Agents[i].Family = "claude"
		}
	}
	f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "claude-r1", Role: "reviewer", Family: "claude"}, AgentConfig{Name: "openai-r1", Role: "reviewer", Family: "openai"})
	runBookkeep(t, f, f.EnsureAgents)
	reviewExec(t, f, "UPDATE agent SET family='claude' WHERE name='worker-1'")
	assignTicket(t, f, "T-1", "worker-1")
	request(t, f, "start", RequestArgs{Claim: 1}, 0)
	pushEarlyHead(t, f)
	wantState(t, f, "claude", "SELECT family FROM agent WHERE name='worker-1'")
	a, ok := f.Config.Agent("worker-1")
	if !ok || a.Family != "claude" {
		t.Fatalf("configured owner: %+v", a)
	}
	return f
}
func pushEarlyHead(t *testing.T, f Factory) string {
	t.Helper()
	repo := filepath.Dir(f.Store.RepoPath)
	commitSpec(t, repo)
	gitSpec(t, repo, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
	return gitSpec(t, repo, "rev-parse", "HEAD")
}
func earlyReview(t *testing.T, f Factory, actor Actor, family string, code int) store.Result {
	t.Helper()
	base := f.PrepareEarlyReview(context.Background(), "T-1")
	return ticketWrite(t, f, actor.Name, "review early", func(tx *store.Tx) (string, error) { return f.EarlyReview(tx, actor, "T-1", family, base) }, code)
}
func earlyHead(t *testing.T, f Factory) string {
	t.Helper()
	return gitSpec(t, filepath.Dir(f.Store.RepoPath), "rev-parse", "HEAD")
}
func TestEarlyReviewCreatesRoundZeroSet(t *testing.T) {
	f := earlyFixture(t)
	reviewExec(t, f, "INSERT INTO kv VALUES('spec_slug:v1','idea')")
	reviewExec(t, f, "DELETE FROM outbox")
	base := f.PrepareEarlyReview(context.Background(), "T-1")
	req := store.Request{Actor: earlyOwner.Name, Command: "review early", RID: "early-request"}
	apply := func(tx *store.Tx) (string, error) { return f.EarlyReview(tx, earlyOwner, "T-1", "", base) }
	for _, replay := range []bool{false, true} {
		r, err := f.Store.Write(context.Background(), req, apply)
		if err != nil || r.Code != 0 || r.Result != "RS-1 RV-1" || r.Replayed != replay {
			t.Fatalf("%+v %v", r, err)
		}
	}
	wantState(t, f, "1", `SELECT count(*) FROM review_set s JOIN assignment a ON a.ticket=s.ticket AND a.claim=s.claim WHERE s.id='RS-1' AND round=0 AND subject='T-1' AND s.ticket='T-1' AND s.claim=1 AND idea='idea' AND head_sha=? AND per_family=1 AND spec_version=1 AND s.base_sha=a.base_sha AND path IS NULL AND state='open' AND requested_by='worker-1' AND requested_at='2026-11-05T00:00:00Z'`, base.Head)
	wantState(t, f, "1", "SELECT count(*) FROM review_set")
	wantState(t, f, "1", "SELECT count(*) FROM review_request WHERE id='RV-1' AND set_id='RS-1' AND family='openai' AND lens IS NULL AND state='queued'")
	wantState(t, f, "0", "SELECT count(*) FROM outbox")
}
func TestEarlyReviewRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		code         int
	}{
		{"subprocess", "early reviews need resident reviewers", 3},
		{"single family", "no reviewer of another family than claude is configured", 3},
		{"unknown family", "no reviewer of family gemini is configured", 3},
		{"assigned", "T-1 is assigned; early reviews are for work in progress", 3},
		{"done", "T-1 is done; early reviews are for work in progress", 3},
		{"blocked", "T-1 is blocked; early reviews are for work in progress", 3},
		{"needs_user", "T-1 is needs_user; early reviews are for work in progress", 3},
		{"other worker", "not allowed for worker-2", 3},
		{"reviewer", "not allowed for openai-r1", 3},
		{"architect", "not allowed for architect", 3},
		{"dispatcher", "not allowed for dispatcher", 3},
		{"human", "not allowed for human/terminal", 3},
		{"nothing pushed", "nothing pushed to jax/T-1-c1", 3},
		{"base pushed", "nothing pushed since claim 1's base", 3},
		{"open early", "early review RS-1 of T-1 is still open", 3},
		{"moved claim", "", 1}, {"unknown ticket", "", 4}, {"git error", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := earlyFixture(t)
			actor := earlyOwner
			family, ticket := "", "T-1"
			base := f.PrepareEarlyReview(context.Background(), ticket)
			switch tc.name {
			case "subprocess":
				reviewExec(t, f, "INSERT INTO kv VALUES('review_mode','subprocess')")
			case "single family":
				f.Config.Agents = f.Config.Agents[:len(f.Config.Agents)-1]
			case "unknown family":
				family = "gemini"
			case "assigned", "done", "blocked", "needs_user":
				reviewExec(t, f, "UPDATE ticket SET status=? WHERE id='T-1'", tc.name)
			case "other worker":
				actor = Actor{"worker-2", "worker"}
			case "reviewer":
				actor = Actor{"openai-r1", "reviewer"}
			case "architect":
				actor = Actor{"architect", "architect"}
			case "dispatcher":
				actor = Actor{"dispatcher", "dispatcher"}
			case "human":
				actor = Actor{"human/terminal", "human"}
			case "nothing pushed":
				gitSpec(t, filepath.Dir(f.Store.RepoPath), "push", "-q", "origin", ":refs/heads/jax/T-1-c1")
				base = f.PrepareEarlyReview(context.Background(), ticket)
			case "base pushed":
				sha := specValue(t, f.Store.DB, "SELECT base_sha FROM assignment WHERE ticket='T-1'")
				gitSpec(t, filepath.Dir(f.Store.RepoPath), "push", "-q", "--force", "origin", sha+":refs/heads/jax/T-1-c1")
				base = f.PrepareEarlyReview(context.Background(), ticket)
			case "open early":
				earlyReview(t, f, actor, "", 0)
			case "moved claim":
				pushEarlyHead(t, f)
				replacement, err := f.PrepareAssign(context.Background(), ticket)
				if err != nil {
					t.Fatal(err)
				}
				ticketWrite(t, f, "human", "assign", func(tx *store.Tx) (string, error) {
					return f.Assign(tx, ticket, "worker-2", replacement)
				}, 0)
				actor = Actor{"worker-2", "worker"}
				ticketWrite(t, f, actor.Name, "req start", func(tx *store.Tx) (string, error) {
					return f.Request(tx, actor, "start", ticket, RequestArgs{Claim: 2})
				}, 0)
				wantState(t, f, "1", "SELECT count(*) FROM assignment WHERE ticket='T-1' AND claim=2 AND owner='worker-2' AND base_sha<>?", base.Head)
			case "unknown ticket":
				ticket = "missing"
				base = f.PrepareEarlyReview(context.Background(), ticket)
			case "git error":
				gitSpec(t, filepath.Dir(f.Store.RepoPath), "remote", "remove", "origin")
				base = f.PrepareEarlyReview(context.Background(), ticket)
				if base.Err == nil {
					t.Fatal("missing git error")
				}
			}
			before := specValue(t, f.Store.DB, "SELECT (SELECT count(*) FROM review_set)||'/'||(SELECT count(*) FROM review_request)||'/'||(SELECT count(*) FROM outbox)")
			var ruleErr error
			r := ticketWrite(t, f, actor.Name, "review early", func(tx *store.Tx) (string, error) {
				result, err := f.EarlyReview(tx, actor, ticket, family, base)
				ruleErr = err
				return result, err
			}, tc.code)
			if tc.name == "moved claim" {
				var retry store.Retry
				if !errors.As(ruleErr, &retry) {
					t.Fatalf("changed claim: expected store.Retry, got %v", ruleErr)
				}
			}
			if tc.reason != "" && r.Result != "rejected:"+tc.reason {
				t.Fatal(r)
			}
			wantState(t, f, before, "SELECT (SELECT count(*) FROM review_set)||'/'||(SELECT count(*) FROM review_request)||'/'||(SELECT count(*) FROM outbox)")
		})
	}
}
func TestEarlyReviewFamilyChoice(t *testing.T) {
	for _, tc := range []struct{ name, family, want string }{{"sorted", "", "gemini"}, {"config fallback", "", "gemini"}, {"recorded family", "", "claude"}, {"override", "claude", "claude"}} {
		t.Run(tc.name, func(t *testing.T) {
			f := earlyFixture(t)
			f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "gemini-r", Role: "reviewer", Family: "gemini"})
			if tc.name == "config fallback" {
				reviewExec(t, f, "UPDATE agent SET family=NULL WHERE name='worker-1'")
			}
			if tc.name == "recorded family" {
				reviewExec(t, f, "UPDATE agent SET family='openai' WHERE name='worker-1'")
			}
			earlyReview(t, f, earlyOwner, tc.family, 0)
			wantState(t, f, tc.want, "SELECT family FROM review_request")
		})
	}
}
func TestEarlyReviewPermissions(t *testing.T) {
	for _, tc := range []struct {
		actor Actor
		args  PermissionArgs
		want  bool
	}{
		{earlyOwner, PermissionArgs{Owner: "worker-1"}, true},
		{Actor{"worker-2", "worker"}, PermissionArgs{Owner: "worker-1"}, false},
		{Actor{"a", "architect"}, PermissionArgs{}, false}, {Actor{"r", "reviewer"}, PermissionArgs{}, false},
		{Actor{"dispatcher", "dispatcher"}, PermissionArgs{}, false}, {Actor{"human", "human"}, PermissionArgs{}, false},
		{Actor{"planner", "scheduler"}, PermissionArgs{}, false}, {Actor{"planner", "scheduler"}, PermissionArgs{SchedulerActive: true}, true},
	} {
		ok, violation := Allowed(tc.actor, "review early", tc.args)
		if ok != tc.want || violation {
			t.Fatalf("%+v: %v %v", tc, ok, violation)
		}
	}
	f := schedulerFixture(t)
	for _, tc := range []struct {
		mode, name string
		want       bool
	}{{"agent", "planner", true}, {"pass", "planner", false}, {"agent", "other", false}} {
		reviewExec(t, f, "UPDATE kv SET value=? WHERE key='schedule_mode'", tc.mode)
		ok, violation, err := f.Allowed(f.Store.DB, Actor{tc.name, "scheduler"}, "review early", PermissionArgs{})
		if err != nil || ok != tc.want || violation {
			t.Fatalf("%+v: %v %v %v", tc, ok, violation, err)
		}
	}
}
func TestSchedulerEarlyReview(t *testing.T) {
	f := schedulerFixture(t)
	f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "claude-r1", Role: "reviewer", Family: "claude"}, AgentConfig{Name: "openai-r1", Role: "reviewer", Family: "openai"})
	assignTicket(t, f, "T-1", "worker-1")
	reviewExec(t, f, "UPDATE agent SET family='claude' WHERE name='worker-1'")
	request(t, f, "start", RequestArgs{Claim: 1}, 0)
	pushEarlyHead(t, f)
	earlyReview(t, f, Actor{"planner", "scheduler"}, "", 0)
	wantState(t, f, "planner", "SELECT requested_by FROM review_set")
	assignReview(t, f, "RV-1", "openai-r1", 1)
	postReview(t, f, "RV-1", "openai-r1", 1, 0, "none=true\n")
	wantState(t, f, "openai-r1/planner", "SELECT sender||'/'||recipient FROM message")
	wantState(t, f, "0", "SELECT count(*) FROM message WHERE recipient='worker-1'")
}
func TestEarlyReviewPostSendsVerdict(t *testing.T) {
	for _, text := range []string{"none=true\n", "[[finding]]\nseverity='P1'\nsummary='fix'\nevidence='repro'\ntouches_spec=true\n"} {
		t.Run(text, func(t *testing.T) {
			f := earlyFixture(t)
			earlyReview(t, f, earlyOwner, "", 0)
			assignReview(t, f, "RV-1", "openai-r1", 1)
			r := postReview(t, f, "RV-1", "openai-r1", 1, 3, "none=false")
			if r.Result != "rejected:invalid verdict: use either none = true or findings" {
				t.Fatal(r)
			}
			wantState(t, f, "open", "SELECT state FROM review_set")
			reviewExec(t, f, "DELETE FROM outbox")
			if r := postReview(t, f, "RV-1", "openai-r1", 1, 0, text); r.Result != "applied" {
				t.Fatal(r)
			}
			wantState(t, f, "posted", "SELECT state FROM review_request")
			wantState(t, f, "recorded", "SELECT state FROM review_set")
			wantState(t, f, "1", "SELECT count(*) FROM message WHERE sender='openai-r1' AND recipient='worker-1' AND ticket='T-1' AND urgent=0 AND reply_to IS NULL AND expect_by IS NULL AND body=?", fmt.Sprintf("early review RS-1 of T-1 at %s (advisory, not a review round):\n%s", earlyHead(t, f), text))
			wantState(t, f, "1", "SELECT count(*) FROM message")
			wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND ticket='T-1' AND text='M-1 from openai-r1; run jax inbox'")
			wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE text LIKE 'review round%'")
			wantState(t, f, "0/0", "SELECT (SELECT count(*) FROM review_round)||'/'||(SELECT count(*) FROM finding)")
			if r := earlyReview(t, f, earlyOwner, "", 0); r.Result != "RS-2 RV-2" {
				t.Fatal(r)
			}
		})
	}
}
func TestEarlyVerdictPostRollsBack(t *testing.T) {
	for _, table := range []string{"message", "outbox"} {
		t.Run(table, func(t *testing.T) {
			f := earlyFixture(t)
			earlyReview(t, f, earlyOwner, "", 0)
			assignReview(t, f, "RV-1", "openai-r1", 1)
			reviewExec(t, f, "DELETE FROM outbox")
			reviewExec(t, f, "CREATE TRIGGER fail_verdict BEFORE INSERT ON "+table+" BEGIN SELECT RAISE(ABORT,'verdict failure'); END")
			_, err := f.Store.Write(context.Background(), store.Request{Actor: "openai-r1", Command: "review post"}, func(tx *store.Tx) (string, error) {
				return f.PostReview(tx, Actor{"openai-r1", "reviewer"}, "RV-1", 1, []byte("none=true"))
			})
			var sqliteErr interface{ Code() int }
			if !errors.As(err, &sqliteErr) || sqliteErr.Code() != 1811 || !strings.Contains(err.Error(), "verdict failure") {
				t.Fatalf("expected verdict SQLITE_CONSTRAINT_TRIGGER: %v", err)
			}
			wantState(t, f, "assigned", "SELECT state FROM review_request")
			wantState(t, f, "open", "SELECT state FROM review_set")
			wantState(t, f, "0/0", "SELECT (SELECT count(*) FROM message)||'/'||(SELECT count(*) FROM outbox)")
			reviewExec(t, f, "DROP TRIGGER fail_verdict")
			postReview(t, f, "RV-1", "openai-r1", 1, 0, "none=true")
			wantState(t, f, "recorded", "SELECT state FROM review_set")
			wantState(t, f, "1", "SELECT count(*) FROM message")
		})
	}
}
func TestEarlyReviewCancellation(t *testing.T) {
	for _, cause := range []string{"done", "reassign", "cancel", "recorded"} {
		t.Run(cause, func(t *testing.T) {
			f := earlyFixture(t)
			earlyReview(t, f, earlyOwner, "", 0)
			assignReview(t, f, "RV-1", "openai-r1", 1)
			if cause == "recorded" {
				postReview(t, f, "RV-1", "openai-r1", 1, 0, "none=true")
			}
			switch cause {
			case "done", "recorded":
				request(t, f, "done", RequestArgs{Claim: 1, Ref: "branch", SHA: earlyHead(t, f)}, 0)
			case "reassign":
				assignTicket(t, f, "T-1", "worker-2")
			case "cancel":
				ticketWrite(t, f, "human", "review cancel", func(tx *store.Tx) (string, error) { return f.CancelReview(tx, Actor{"human", "human"}, "RS-1") }, 0)
			}
			if cause == "recorded" {
				wantState(t, f, "recorded", "SELECT state FROM review_set")
				return
			}
			wantState(t, f, "cancelled", "SELECT state FROM review_set")
			wantState(t, f, "cancelled", "SELECT state FROM review_request")
			wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE text='review RV-1 claim 1 assigned; run jax whoami'")
			wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text='early review of T-1 cancelled: RS-1'")
			wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='review cancelled'")
			if r := postReview(t, f, "RV-1", "openai-r1", 1, 3, "none=true"); r.Result != "rejected:not the current claim of RV-1" {
				t.Fatal(r)
			}
		})
	}
}
func TestEarlyReviewWaiveRefused(t *testing.T) {
	f := earlyFixture(t)
	earlyReview(t, f, earlyOwner, "", 0)
	if r := waiveReview(t, f, "RS-1", "openai", 3); r.Result != "rejected:RS-1 is an early review; cancel it with jax review cancel" {
		t.Fatal(r)
	}
	wantState(t, f, "queued", "SELECT state FROM review_request")
}
func TestEarlySetInvisibleToFormalRounds(t *testing.T) {
	f := earlyFixture(t)
	earlyReview(t, f, earlyOwner, "", 0)
	assignReview(t, f, "RV-1", "openai-r1", 1)
	postReview(t, f, "RV-1", "openai-r1", 1, 0, "none=true")
	head := earlyHead(t, f)
	request(t, f, "done", RequestArgs{Claim: 1, Ref: "branch", SHA: head}, 0)
	if r := requestSet(t, f, 1, 1, head, 0); r.Result != "RS-2 RV-2 RV-3" {
		t.Fatal(r)
	}
	for _, round := range []int{0, 1} {
		r := ticketWrite(t, f, "dispatcher", "review", func(tx *store.Tx) (string, error) {
			return f.Review(tx, Actor{"dispatcher", "dispatcher"}, "T-1", 1, 1, round, head, []byte("families=['openai']"))
		}, 3)
		if r.Result != fmt.Sprintf("rejected:round %d of T-1 has no complete set", round) {
			t.Fatal(r)
		}
	}
	r := ticketWrite(t, f, "dispatcher", "check review", func(tx *store.Tx) (string, error) {
		return checkReviewSet(tx, "T-1", 1, 0, head, []string{"openai"}, true)
	}, 3)
	if r.Result != "rejected:round 0 of T-1 has no complete set" {
		t.Fatal(r)
	}
	if r := requestSet(t, f, 0, 1, head, 3); r.Result != "rejected:round, per-family and head are required and must be positive" {
		t.Fatal(r)
	}
	wantState(t, f, "0", "SELECT count(*) FROM review_round")
	var out bytes.Buffer
	if err := f.Read(context.Background(), earlyOwner, "whoami", "", false, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), " severity=") {
		t.Fatal(out.String())
	}
}
func TestReadyIgnoresEarlyReview(t *testing.T) {
	f, _, _ := readyFixture(t, readyBinary(t))
	reviewExec(t, f, "DELETE FROM review_round")
	reviewExec(t, f, `INSERT INTO review_set(id,subject,idea,round,ticket,claim,head_sha,per_family,state,requested_by,requested_at) SELECT 'RS-1',id,'v1',0,id,claim,done_head_sha,1,'recorded',owner,'now' FROM ticket WHERE id='T-1'`)
	reviewExec(t, f, `INSERT INTO review_request(id,set_id,family,state,reviewer,verdict) VALUES('RV-1','RS-1','openai','posted','openai-r1','none=true')`)
	out, _ := runReady(t, f, 3)
	if !strings.Contains(out, "FAIL 4 review accepted: no accepted review") {
		t.Fatal(out)
	}
}
func TestEarlyReviewDuringRework(t *testing.T) {
	for _, condition := range []string{"continue", "unchanged head", "resubmitted", "formal open", "formal complete unrecorded", "accepted", "latest accepted"} {
		t.Run(condition, func(t *testing.T) {
			f := earlyFixture(t)
			reviewed := earlyHead(t, f)
			request(t, f, "done", RequestArgs{Claim: 1, Ref: "branch", SHA: reviewed}, 0)
			reviewExec(t, f, `INSERT INTO review_round(ticket,claim,round,spec_version,head_sha,families,unresolved,verdict,at,actor) VALUES('T-1',1,1,1,?,'["openai"]',1,'continue','now','dispatcher')`, reviewed)
			if condition == "accepted" {
				reviewExec(t, f, "UPDATE review_round SET verdict='accepted'")
			}
			if condition == "latest accepted" {
				reviewExec(t, f, `INSERT INTO review_round SELECT ticket,claim,2,spec_version,head_sha,families,0,'accepted',at,actor FROM review_round`)
			}
			if condition == "formal open" || condition == "formal complete unrecorded" {
				requestSet(t, f, 2, 1, reviewed, 0)
				if condition == "formal complete unrecorded" {
					assignReview(t, f, "RV-1", "claude-r1", 1)
					postReview(t, f, "RV-1", "claude-r1", 1, 0, "none=true")
					assignReview(t, f, "RV-2", "openai-r1", 1)
					postReview(t, f, "RV-2", "openai-r1", 1, 0, "none=true")
					wantState(t, f, "complete", "SELECT state FROM review_set WHERE round=2")
				}
			}
			head := reviewed
			if condition != "unchanged head" {
				head = pushEarlyHead(t, f)
			}
			if condition == "resubmitted" {
				request(t, f, "done", RequestArgs{Claim: 1, Ref: "branch", SHA: head}, 0)
			}
			if condition == "continue" {
				earlyReview(t, f, earlyOwner, "", 0)
				wantState(t, f, head, "SELECT head_sha FROM review_set WHERE round=0")
			} else {
				before := specValue(t, f.Store.DB, "SELECT (SELECT count(*) FROM review_set)||'/'||(SELECT count(*) FROM review_request)||'/'||(SELECT count(*) FROM outbox)")
				if r := earlyReview(t, f, earlyOwner, "", 3); r.Result != "rejected:T-1 is done; early reviews are for work in progress" {
					t.Fatal(r)
				}
				wantState(t, f, before, "SELECT (SELECT count(*) FROM review_set)||'/'||(SELECT count(*) FROM review_request)||'/'||(SELECT count(*) FROM outbox)")
			}
		})
	}
}

func TestRepeatedDoneCancelsEarlyReview(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			f := earlyFixture(t)
			reviewed := earlyHead(t, f)
			args := RequestArgs{Claim: 1, Ref: "branch", SHA: reviewed}
			request(t, f, "done", args, 0)
			reviewExec(t, f, `INSERT INTO review_round(ticket,claim,round,spec_version,head_sha,families,unresolved,verdict,at,actor) VALUES('T-1',1,1,1,?,'["openai"]',1,'continue','now','dispatcher')`, reviewed)
			pushEarlyHead(t, f)
			earlyReview(t, f, earlyOwner, "", 0)
			assignReview(t, f, "RV-1", "openai-r1", 1)
			requestSet(t, f, 2, 1, reviewed, 0)
			revision := specValue(t, f.Store.DB, "SELECT rev FROM ticket WHERE id='T-1'")
			if fail {
				reviewExec(t, f, `CREATE TRIGGER fail_cancel BEFORE INSERT ON outbox WHEN NEW.text LIKE 'early review%' BEGIN SELECT RAISE(ABORT,'cancellation failure'); END`)
				_, err := f.Store.Write(context.Background(), store.Request{Actor: earlyOwner.Name, Command: "req done"}, func(tx *store.Tx) (string, error) {
					return f.Request(tx, earlyOwner, "done", "T-1", args)
				})
				var sqliteErr interface{ Code() int }
				if !errors.As(err, &sqliteErr) || sqliteErr.Code() != 1811 || !strings.Contains(err.Error(), "cancellation failure") {
					t.Fatalf("expected cancellation SQLITE_CONSTRAINT_TRIGGER: %v", err)
				}
				wantState(t, f, "open", "SELECT state FROM review_set WHERE id='RS-1'")
				wantState(t, f, "assigned", "SELECT state FROM review_request WHERE id='RV-1'")
				wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text='review RV-1 claim 1 assigned; run jax whoami'")
				wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='review cancelled'")
				reviewExec(t, f, "DROP TRIGGER fail_cancel")
			}
			if r := request(t, f, "done", args, 0); r.Result != "no-op" {
				t.Fatal(r)
			}
			wantState(t, f, "cancelled", "SELECT state FROM review_set WHERE id='RS-1'")
			wantState(t, f, "cancelled", "SELECT state FROM review_request WHERE id='RV-1'")
			wantState(t, f, "open", "SELECT state FROM review_set WHERE id='RS-2'")
			wantState(t, f, "2", "SELECT count(*) FROM review_request WHERE set_id='RS-2' AND state='queued'")
			wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE text='review RV-1 claim 1 assigned; run jax whoami'")
			wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text='early review of T-1 cancelled: RS-1'")
			wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text LIKE 'T-1 done at%'")
			wantState(t, f, revision, "SELECT rev FROM ticket WHERE id='T-1'")
		})
	}
}

func queueReview(t *testing.T, f Factory, id, idea, family string, round int) {
	t.Helper()
	reviewExec(t, f, `INSERT INTO review_set(id,subject,ticket,idea,round,head_sha,per_family,requested_by,requested_at) VALUES(?,?,?,?,?,'head',1,'worker-1','2026-11-04T00:00:00Z')`, "RS-"+id, "T-"+id, "T-"+id, idea, round)
	if family != "" {
		reviewExec(t, f, `INSERT INTO review_request(id,set_id,family) VALUES(?,?,?)`, "RV-"+id, "RS-"+id, family)
	}
}
func TestEarlyRequestsAllocatedAfterFormal(t *testing.T) {
	t.Run("one reviewer per family", func(t *testing.T) {
		f, _ := reviewerRuntime(t)
		reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name IN ('claude-r2','openai-r2')")
		queueReview(t, f, "early", "v1", "claude", 0)
		requestSet(t, f, 1, 1, "head", 0)
		reviewPass(t, f)
		wantState(t, f, "2", "SELECT count(*) FROM review_request WHERE set_id<>'RS-early' AND state='assigned'")
		wantState(t, f, "queued", "SELECT state FROM review_request WHERE id='RV-early'")
		postReview(t, f, "RV-1", "claude-r1", 1, 0, "none=true")
		postReview(t, f, "RV-2", "openai-r1", 1, 0, "none=true")
		reviewPass(t, f)
		wantState(t, f, "assigned", "SELECT state FROM review_request WHERE id='RV-early'")
	})
	t.Run("two reviewers same family", func(t *testing.T) {
		f, _ := reviewerRuntime(t)
		queueReview(t, f, "early", "v1", "claude", 0)
		queueReview(t, f, "formal", "v1", "claude", 1)
		reviewPass(t, f)
		wantState(t, f, "assigned/assigned", "SELECT (SELECT state FROM review_request WHERE id='RV-early')||'/'||(SELECT state FROM review_request WHERE id='RV-formal')")
		wantState(t, f, "1", "SELECT (SELECT id FROM outbox WHERE text='review RV-formal claim 1 assigned; run jax whoami') < (SELECT id FROM outbox WHERE text='review RV-early claim 1 assigned; run jax whoami')")
	})
}
func TestEarlyRequestWaitsWhileFormalQueued(t *testing.T) {
	f, _ := reviewerRuntime(t)
	requestSet(t, f, 1, 2, "head", 0)
	assignReview(t, f, "RV-1", "claude-r1", 1)
	postReview(t, f, "RV-1", "claude-r1", 1, 0, "none=true")
	reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='claude-r2'")
	queueReview(t, f, "early", "v1", "claude", 0)
	reviewPass(t, f)
	wantState(t, f, "queued", "SELECT state FROM review_request WHERE id='RV-2'")
	wantState(t, f, "queued", "SELECT state FROM review_request WHERE id='RV-early'")
	waiveReview(t, f, "RS-1", "claude", 0)
	reviewPass(t, f)
	wantState(t, f, "assigned/claude-r1", "SELECT state||'/'||reviewer FROM review_request WHERE id='RV-early'")
}
func TestEarlyRequestNeverRestartsOrBlocks(t *testing.T) {
	for _, condition := range []string{"stopped", "other idea"} {
		t.Run(condition, func(t *testing.T) {
			f, _ := reviewerRuntime(t)
			if condition == "stopped" {
				reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name LIKE 'claude-r%'")
			} else {
				reviewExec(t, f, "INSERT INTO kv VALUES('session_idea:claude-r1','other'),('session_idea:claude-r2','other')")
			}
			queueReview(t, f, "early", "v1", "claude", 0)
			agentsPass(t, f)
			reviewPass(t, f)
			wantState(t, f, "queued", "SELECT state FROM review_request WHERE id='RV-early'")
			wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='blocked'")
			wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'restart_pending:%' OR key LIKE 'review_restart:%'")
			queueReview(t, f, "formal", "v1", "claude", 1)
			reviewPass(t, f)
			if condition == "stopped" {
				wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='blocked' AND body='no live claude reviewer for RS-formal'")
			} else {
				wantState(t, f, "1", "SELECT count(*) FROM kv WHERE key LIKE 'restart_pending:%'")
				wantState(t, f, "1", "SELECT count(*) FROM kv WHERE key='review_restart:RV-formal'")
			}
		})
	}
}
func TestEarlyReviewerNotPreferredForRoundOne(t *testing.T) {
	f, _ := reviewerRuntime(t)
	reviewExec(t, f, "INSERT INTO kv VALUES('session_idea:claude-r1','v1'),('session_idea:claude-r2','v1')")
	queueReview(t, f, "early", "v1", "claude", 0)
	reviewExec(t, f, "UPDATE review_set SET subject='T-1' WHERE id='RS-early'")
	assignReview(t, f, "RV-early", "claude-r2", 1)
	postReview(t, f, "RV-early", "claude-r2", 1, 0, "none=true")
	requestSet(t, f, 1, 1, "head", 0)
	reviewPass(t, f)
	wantState(t, f, "claude-r1", "SELECT reviewer FROM review_request WHERE id='RV-1'")
}
func TestIdeaRestartIgnoresEarlySets(t *testing.T) {
	f, _ := reviewerRuntime(t)
	reviewExec(t, f, "INSERT INTO kv VALUES('session_idea:claude-r1','a'),('session_idea:claude-r2','b')")
	queueReview(t, f, "a1", "a", "", 0)
	queueReview(t, f, "a2", "a", "", 0)
	queueReview(t, f, "b", "b", "", 1)
	queueReview(t, f, "c", "c", "claude", 1)
	agentsPass(t, f)
	reviewPass(t, f)
	wantState(t, f, "claude-r1", "SELECT value FROM kv WHERE key='review_restart:RV-c'")
}
func TestUpCancelsEarlySetsOnSubprocessSwitch(t *testing.T) {
	for _, formal := range []bool{false, true} {
		t.Run(fmt.Sprint(formal), func(t *testing.T) {
			f, _ := reviewerRuntime(t)
			queueReview(t, f, "early", "v1", "claude", 0)
			if formal {
				requestSet(t, f, 1, 1, "head", 0)
			}
			f.Config.Reviews = "subprocess"
			code := 0
			if formal {
				code = 3
			}
			r := ticketWrite(t, f, "human", "up", func(tx *store.Tx) (string, error) { return f.Control(tx, Actor{"human", "human"}, "up", "") }, code)
			if formal {
				if r.Result != "rejected:cancel unrecorded review sets before switching to subprocess: RS-1" {
					t.Fatal(r)
				}
				wantState(t, f, "open", "SELECT state FROM review_set WHERE id='RS-early'")
			} else {
				wantState(t, f, "cancelled", "SELECT state FROM review_set WHERE id='RS-early'")
				wantState(t, f, "cancelled", "SELECT state FROM review_request WHERE id='RV-early'")
				wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text='early review of T-early cancelled: RS-early'")
				wantState(t, f, "subprocess", "SELECT value FROM kv WHERE key='review_mode'")
			}
		})
	}
}
func TestReviewShowMarksEarlySet(t *testing.T) {
	f := earlyFixture(t)
	earlyReview(t, f, earlyOwner, "", 0)
	var out bytes.Buffer
	if err := f.ShowReview(context.Background(), "RS-1", &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "round: 0 (early, advisory)\n") {
		t.Fatal(out.String())
	}
	request(t, f, "done", RequestArgs{Claim: 1, Ref: "branch", SHA: earlyHead(t, f)}, 0)
	requestSet(t, f, 1, 1, earlyHead(t, f), 0)
	out.Reset()
	if err := f.ShowReview(context.Background(), "RS-2", &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "round: 1\n") || strings.Contains(out.String(), "advisory") {
		t.Fatal(out.String())
	}
}
