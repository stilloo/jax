package core

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func answerItem(t *testing.T, f Factory, actor Actor, id, text, why, source string, code int) store.Result {
	t.Helper()
	return ticketWrite(t, f, actor.Name, "answer", func(tx *store.Tx) (string, error) { return f.Answer(tx, actor, id, text, why, source) }, code)
}
func addAnswerItem(t *testing.T, f Factory, id, kind string) {
	t.Helper()
	if _, err := f.Store.DB.Exec("INSERT INTO item(id,kind,ticket,body,spec_version,created_at,created_by) VALUES(?,?,'T-1','Choose a path\n1. First\n2. Second',1,'2026-11-05T00:00:00Z','worker-1')", id, kind); err != nil {
		t.Fatal(err)
	}
}
func completedFactory(t *testing.T) Factory {
	t.Helper()
	f := assignedFixture(t)
	if _, err := f.Store.DB.Exec("UPDATE agent SET family='claude' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	request(t, f, "start", RequestArgs{Claim: 1}, 0)
	request(t, f, "done", RequestArgs{Claim: 1, Ref: "17", SHA: "head"}, 0)
	return f
}
func TestAnswerOrder(t *testing.T) {
	for _, resume := range []string{"assigned", "done"} {
		var final string
		for _, order := range [][]string{{"N-1", "N-2"}, {"N-2", "N-1"}} {
			t.Run(resume+"/"+order[0], func(t *testing.T) {
				f := completedFactory(t)
				if resume == "assigned" {
					if _, err := f.Store.DB.Exec("UPDATE ticket SET done_pr=NULL,done_ref=NULL,done_head_sha=NULL,done_spec_version=NULL,done_family=NULL WHERE id='T-1'"); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := f.Store.DB.Exec("UPDATE ticket SET status='blocked' WHERE id='T-1'"); err != nil {
					t.Fatal(err)
				}
				addAnswerItem(t, f, "N-1", "question")
				addAnswerItem(t, f, "N-2", "stalled")
				addAnswerItem(t, f, "N-3", "over_time")
				before := specValue(t, f.Store.DB, "SELECT rev FROM ticket WHERE id='T-1'")
				answerItem(t, f, Actor{"human/terminal", "human"}, order[0], "Proceed", "", "", 0)
				if got := specValue(t, f.Store.DB, "SELECT status||'/'||rev FROM ticket WHERE id='T-1'"); got != "blocked/"+before {
					t.Fatalf("resumed before final answer: %s", got)
				}
				answerItem(t, f, Actor{"human/terminal", "human"}, order[1], "Proceed", "", "", 0)
				got := specValue(t, f.Store.DB, "SELECT status||'/'||COALESCE(done_pr,'NULL')||'/'||COALESCE(done_head_sha,'NULL')||'/'||COALESCE(done_spec_version,'NULL')||'/'||COALESCE(done_family,'NULL')||'/'||rev FROM ticket WHERE id='T-1'")
				want := resume + "/NULL/NULL/NULL/NULL/4"
				if resume == "done" {
					want = "done/17/head/1/claude/4"
				}
				if got != want {
					t.Fatalf("final ticket=%s want %s", got, want)
				}
				if final != "" && final != got {
					t.Fatalf("answer order changed result: %s vs %s", final, got)
				}
				final = got
				if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE text LIKE '%answered for T-1: Proceed' AND needs_worktree IS NULL"); got != "2" {
					t.Fatalf("answer outbox rows=%s", got)
				}
			})
		}
	}
}
func TestAnswerCompletionVersions(t *testing.T) {
	for _, affects := range []string{`["T-2"]`, `["T-1"]`, `["*"]`} {
		t.Run(affects, func(t *testing.T) {
			f := completedFactory(t)
			request(t, f, "needs-user", RequestArgs{Claim: 1, Question: "Which?"}, 0)
			if _, err := f.Store.DB.Exec("INSERT INTO spec SELECT 2,text,basis_commit,?,reserved,created_at,actor FROM spec WHERE version=1", affects); err != nil {
				t.Fatal(err)
			}
			answerItem(t, f, Actor{"human/terminal", "human"}, "N-1", "First", "because", "", 0)
			got, err := ReadTicket(f.Store.DB, "T-1")
			if err != nil {
				t.Fatal(err)
			}
			if affects == `["T-2"]` {
				if got.Status != "done" || !got.DonePR.Valid || got.DonePR.Int64 != 17 {
					t.Fatalf("unaffected completion=%+v", got)
				}
			} else if got.Status != "assigned" || got.DonePR.Valid || got.DoneRef.Valid || got.DoneSHA.Valid || got.DoneSpec.Valid || got.DoneFamily.Valid {
				t.Fatalf("outdated completion=%+v", got)
			}
		})
	}
}
func TestAnswerKindsAndIdempotency(t *testing.T) {
	for _, kind := range []string{"question", "blocked", "stalled", "over_time", "dead", "old_claim_merged"} {
		t.Run(kind, func(t *testing.T) {
			f := assignedFixture(t)
			addAnswerItem(t, f, "N-1", kind)
			want := "closed"
			if kind == "over_time" || kind == "dead" || kind == "old_claim_merged" {
				if _, err := f.Store.DB.Exec("UPDATE ticket SET status='blocked' WHERE id='T-1'"); err != nil {
					t.Fatal(err)
				}
			}
			result := answerItem(t, f, Actor{"human/terminal", "human"}, "N-1", "First", "explicit reason", "source", 0)
			effects := 0
			taste := 0
			if kind == "question" || kind == "blocked" || kind == "stalled" {
				want = "answered"
				effects = 1
			}
			if kind == "question" || kind == "stalled" {
				taste = 1
			}
			if kind == "over_time" || kind == "dead" || kind == "old_claim_merged" {
				if got := specValue(t, f.Store.DB, "SELECT status FROM ticket WHERE id='T-1'"); got != "blocked" {
					t.Fatalf("closed item resumed ticket: %s", got)
				}
			}
			if len(result.Effects) != effects {
				t.Fatalf("effects=%+v", result.Effects)
			}
			if got := specValue(t, f.Store.DB, "SELECT state||'/'||answer||'/'||answered_by||'/'||answered_at||'/'||answer_source FROM item WHERE id='N-1'"); got != want+"/First/human/terminal/2026-11-05T00:00:00Z/source" {
				t.Fatalf("answered item=%s", got)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM taste"); got != strconv.Itoa(taste) {
				t.Fatalf("taste count=%s", got)
			}
			if taste == 1 {
				if got := specValue(t, f.Store.DB, "SELECT fork||'/'||pick||'/'||why FROM taste"); got != "Choose a path/First/explicit reason" {
					t.Fatalf("taste=%s", got)
				}
			}
			before := domainSnapshot(t, f.Store)
			beforeTaste := specValue(t, f.Store.DB, "SELECT count(*) FROM taste")
			repeat := answerItem(t, f, Actor{"human/terminal", "human"}, "N-1", "First", "different why", "different source", 0)
			if repeat.Result != "no-op" || len(repeat.Effects) != 0 || domainSnapshot(t, f.Store) != before || specValue(t, f.Store.DB, "SELECT count(*) FROM taste") != beforeTaste {
				t.Fatalf("repeat changed state: %+v", repeat)
			}
			answerItem(t, f, Actor{"human/terminal", "human"}, "N-1", "Different", "", "", 3)
		})
	}
}
func TestAnswerPermissionsAndTerminalTickets(t *testing.T) {
	f := assignedFixture(t)
	addAnswerItem(t, f, "N-1", "question")
	before := domainSnapshot(t, f.Store)
	answerItem(t, f, Actor{"dispatcher", "dispatcher"}, "N-1", "First", "", "", 3)
	answerItem(t, f, Actor{"worker-1", "worker"}, "N-1", "First", "", "docs", 3)
	if got := domainSnapshot(t, f.Store); got != before {
		t.Fatal("refused answer changed records")
	}
	answerItem(t, f, Actor{"dispatcher", "dispatcher"}, "N-1", "First", "", "docs", 0)
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM taste"); got != "0" {
		t.Fatal("dispatcher wrote taste")
	}
	if got := specValue(t, f.Store.DB, "SELECT answer_source FROM item WHERE id='N-1'"); got != "docs" {
		t.Fatalf("source=%s", got)
	}
	addAnswerItem(t, f, "N-2", "proposal")
	if result := answerItem(t, f, Actor{"human/terminal", "human"}, "N-2", "yes", "", "", 3); result.Result != "rejected:use spec accept or spec reject" {
		t.Fatalf("proposal result=%+v", result)
	}
	answerItem(t, f, Actor{"human/terminal", "human"}, "missing", "yes", "", "", 4)
	for _, status := range []string{"merged", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			f := completedFactory(t)
			addAnswerItem(t, f, "N-1", "question")
			if _, err := f.Store.DB.Exec("UPDATE ticket SET status=? WHERE id='T-1'", status); err != nil {
				t.Fatal(err)
			}
			before := specValue(t, f.Store.DB, "SELECT status||'/'||rev||'/'||done_head_sha FROM ticket WHERE id='T-1'")
			outbox := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox")
			result := answerItem(t, f, Actor{"human/terminal", "human"}, "N-1", "yes", "", "", 0)
			if len(result.Effects) != 0 || specValue(t, f.Store.DB, "SELECT count(*) FROM outbox") != outbox {
				t.Fatal("terminal answer queued a doorbell")
			}
			if got := specValue(t, f.Store.DB, "SELECT status||'/'||rev||'/'||done_head_sha FROM ticket WHERE id='T-1'"); got != before {
				t.Fatal("terminal ticket changed")
			}
			if got := specValue(t, f.Store.DB, "SELECT why FROM taste"); got != "yes" {
				t.Fatalf("default why=%s", got)
			}
		})
	}
}
func TestAnswerRollback(t *testing.T) {
	f := completedFactory(t)
	addAnswerItem(t, f, "N-1", "question")
	if _, err := f.Store.DB.Exec("UPDATE ticket SET status='needs_user' WHERE id='T-1'; CREATE TRIGGER fail_answer BEFORE INSERT ON outbox WHEN NEW.text LIKE '%answered for%' BEGIN SELECT RAISE(ABORT,'answer delivery failure'); END"); err != nil {
		t.Fatal(err)
	}
	before := domainSnapshot(t, f.Store)
	logs := specValue(t, f.Store.DB, "SELECT count(*) FROM log")
	_, err := f.Store.Write(context.Background(), store.Request{Actor: "human/terminal", Command: "answer"}, func(tx *store.Tx) (string, error) {
		return f.Answer(tx, Actor{"human/terminal", "human"}, "N-1", "First", "", "")
	})
	var dbErr interface{ Code() int }
	if !errors.As(err, &dbErr) || dbErr.Code() != 1811 {
		t.Fatalf("expected SQLITE_CONSTRAINT_TRIGGER: %v", err)
	}
	if domainSnapshot(t, f.Store) != before || specValue(t, f.Store.DB, "SELECT count(*) FROM taste") != "0" || specValue(t, f.Store.DB, "SELECT count(*) FROM log") != logs {
		t.Fatal("failed answer committed partial state")
	}
}
