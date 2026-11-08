package core

import (
	"context"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func TestRequestStartAndNoOp(t *testing.T) {
	f := assignedFixture(t)
	args := RequestArgs{Claim: 1}
	request(t, f, "start", args, 0)
	before := specValue(t, f.Store.DB, "SELECT rev||'/'||started_at FROM ticket WHERE id='T-1'")
	if !strings.HasSuffix(before, "/2026-11-05T00:00:00Z") {
		t.Fatalf("started=%s", before)
	}
	amendTicket(t, f)
	if _, err := f.Store.DB.Exec("UPDATE agent SET stop_for='T-1/c1:lost' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	result := request(t, f, "start", args, 0)
	if result.Result != "no-op" {
		t.Fatalf("repeat=%+v", result)
	}
	if got := specValue(t, f.Store.DB, "SELECT rev||'/'||started_at FROM ticket WHERE id='T-1'"); got != before {
		t.Fatal("repeat start changed ticket")
	}
}
func TestRequestStartGuards(t *testing.T) {
	for _, tc := range []struct {
		name, sql string
		stale     bool
	}{
		{"stale", "SELECT 1", true},
		{"other work", "UPDATE ticket SET owner='worker-1',status='in_progress' WHERE id='T-2'", false},
		{"pending stop", "UPDATE agent SET stop_for='T-other/c1:lost' WHERE name='worker-1'", false},
		{"wrong state", "UPDATE ticket SET status='done' WHERE id='T-1'", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := assignedFixture(t)
			if tc.stale {
				amendTicket(t, f)
			}
			if _, err := f.Store.DB.Exec(tc.sql); err != nil {
				t.Fatal(err)
			}
			request(t, f, "start", RequestArgs{Claim: 1}, 3)
		})
	}
}
func TestRequestDoneAndResubmit(t *testing.T) {
	f := assignedFixture(t)
	request(t, f, "start", RequestArgs{Claim: 1}, 0)
	args := RequestArgs{Claim: 1, Ref: "17", SHA: "first-head"}
	if result := request(t, f, "done", args, 3); result.Result != "rejected:agent has no recorded family" {
		t.Fatalf("missing family=%+v", result)
	}
	if _, err := f.Store.DB.Exec("UPDATE agent SET family='claude' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	request(t, f, "done", args, 0)
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM ticket WHERE id='T-1' AND status='done' AND done_pr=17 AND done_head_sha='first-head' AND done_spec_version=1 AND done_family='claude'"); got != "1" {
		t.Fatal("done fields incorrect")
	}
	if got := specValue(t, f.Store.DB, "SELECT pr FROM assignment WHERE ticket='T-1' AND claim=1"); got != "17" {
		t.Fatal("assignment PR missing")
	}
	before := specValue(t, f.Store.DB, "SELECT rev FROM ticket WHERE id='T-1'")
	amendTicket(t, f)
	if _, err := f.Store.DB.Exec("UPDATE agent SET family=NULL,stop_for='T-1/c1:lost' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	if result := request(t, f, "done", args, 0); result.Result != "no-op" {
		t.Fatalf("repeat=%+v", result)
	}
	if got := specValue(t, f.Store.DB, "SELECT rev FROM ticket WHERE id='T-1'"); got != before {
		t.Fatal("identical done changed revision")
	}
	args.Ref = "18"
	args.SHA = "new-head"
	if _, err := f.Store.DB.Exec("UPDATE agent SET family='claude' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	beforeDone := domainSnapshot(t, f.Store)
	if result := request(t, f, "done", args, 3); result.Result != "rejected:ticket is stale" {
		t.Fatalf("stale done=%+v", result)
	}
	if got := domainSnapshot(t, f.Store); got != beforeDone {
		t.Fatal("stale done changed records")
	}
	request(t, f, "reread", RequestArgs{Claim: 1, Version: 2}, 0)
	if _, err := f.Store.DB.Exec("UPDATE agent SET family='claude' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	request(t, f, "done", args, 0)
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM ticket WHERE id='T-1' AND done_pr=18 AND done_head_sha='new-head' AND done_spec_version=2 AND done_family='claude'"); got != "1" {
		t.Fatal("resubmit did not replace completion")
	}
	if got := specValue(t, f.Store.DB, "SELECT pr FROM assignment WHERE ticket='T-1' AND claim=1"); got != "18" {
		t.Fatal("resubmit left old assignment PR")
	}
}
func TestRequestReread(t *testing.T) {
	f := assignedFixture(t)
	amendTicket(t, f)
	before := specValue(t, f.Store.DB, "SELECT rev FROM ticket WHERE id='T-1'")
	if result := request(t, f, "reread", RequestArgs{Claim: 1, Version: 1}, 0); result.Result != "no-op" {
		t.Fatalf("already read=%+v", result)
	}
	if got := specValue(t, f.Store.DB, "SELECT rev FROM ticket WHERE id='T-1'"); got != before {
		t.Fatal("no-op reread changed revision")
	}
	request(t, f, "reread", RequestArgs{Claim: 1, Version: 3}, 3)
	request(t, f, "reread", RequestArgs{Claim: 1, Version: 2}, 0)
	if stale, _, err := Stale(f.Store.DB, "T-1"); err != nil || stale {
		t.Fatalf("reread stale=%v, %v", stale, err)
	}
	if _, err := f.Store.DB.Exec("UPDATE ticket SET status='merged'"); err != nil {
		t.Fatal(err)
	}
	request(t, f, "reread", RequestArgs{Claim: 1, Version: 3}, 3)
}
func TestRequestNeedsUser(t *testing.T) {
	for _, status := range []string{"in_progress", "done"} {
		t.Run(status, func(t *testing.T) {
			f := assignedFixture(t)
			if _, err := f.Store.DB.Exec("UPDATE ticket SET status=?,done_pr=17,done_head_sha='head',done_spec_version=1,done_family='claude' WHERE id='T-1'", status); err != nil {
				t.Fatal(err)
			}
			amendTicket(t, f)
			args := RequestArgs{Claim: 1, Question: "Which option?", Urgent: true, Options: []string{"A", "B"}}
			req := store.Request{Actor: "worker-1", Command: "req needs-user", RID: "question-request"}
			fn := func(tx *store.Tx) (string, error) {
				return f.Request(tx, Actor{"worker-1", "worker"}, "needs-user", "T-1", args)
			}
			first, err := f.Store.Write(context.Background(), req, fn)
			if err != nil || first.Code != 0 {
				t.Fatalf("question=%+v, %v", first, err)
			}
			replay, err := f.Store.Write(context.Background(), req, fn)
			if err != nil || !replay.Replayed {
				t.Fatalf("replay=%+v, %v", replay, err)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE kind='question' AND ticket='T-1' AND body=? AND urgent=1 AND spec_version=2 AND created_by='worker-1'", "Which option?\n1. A\n2. B"); got != "1" {
				t.Fatal("question metadata incorrect")
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM ticket WHERE id='T-1' AND status='needs_user' AND done_pr=17 AND done_head_sha='head' AND done_family='claude'"); got != "1" {
				t.Fatal("needs-user cleared completion")
			}
			request(t, f, "needs-user", args, 3)
		})
	}
}
func TestRequestIdentityAndClaimBeforeNoOp(t *testing.T) {
	for _, op := range []string{"start", "done", "needs-user", "reread"} {
		for _, change := range []string{"claim", "owner"} {
			t.Run(op+"/"+change, func(t *testing.T) {
				f := assignedFixture(t)
				if _, err := f.Store.DB.Exec("UPDATE ticket SET status='in_progress' WHERE id='T-1'"); err != nil {
					t.Fatal(err)
				}
				args := RequestArgs{Claim: 1, Version: 1, SHA: "head", Ref: "17", Question: "q"}
				if op == "done" {
					if _, err := f.Store.DB.Exec("UPDATE ticket SET status='done',done_pr=17,done_head_sha='head' WHERE id='T-1'"); err != nil {
						t.Fatal(err)
					}
				}
				if change == "claim" {
					args.Claim = 0
				} else {
					if _, err := f.Store.DB.Exec("UPDATE ticket SET owner='worker-2' WHERE id='T-1'"); err != nil {
						t.Fatal(err)
					}
				}
				request(t, f, op, args, 3)
			})
		}
	}
}
