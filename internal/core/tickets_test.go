package core

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

const ticketsTOML = `[[ticket]]
id='T-1'
title='One'
body='first'
owns=['S-1']
[[ticket]]
id='T-2'
title='Two'
body='second'
owns=['S-2']
`

func ticketFixture(t *testing.T) Factory {
	t.Helper()
	s, spec := specFixture(t)
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Freeze(tx, "[S-1] One\n[S-2] Two\n") }, 0)
	return Factory{Store: s, Config: Config{Runtime: "probe", Agents: []AgentConfig{{Name: "worker-1", Role: "worker", Family: "openai"}, {Name: "worker-2", Role: "worker", Family: "openai"}, {Name: "dispatcher", Role: "dispatcher"}}}}
}
func ticketWrite(t *testing.T, f Factory, actor, command string, fn func(*store.Tx) (string, error), want int) store.Result {
	t.Helper()
	result, err := f.Store.Write(context.Background(), store.Request{Actor: actor, Command: command}, fn)
	code := result.Code
	if err != nil {
		code = store.ExitCode(err)
	}
	if code != want {
		t.Fatalf("%s: %+v, %v code=%d want=%d", command, result, err, code, want)
	}
	return result
}
func addTickets(t *testing.T, f Factory) {
	t.Helper()
	ticketWrite(t, f, "human/terminal", "ticket add", func(tx *store.Tx) (string, error) { return f.AddTickets(tx, []byte(ticketsTOML)) }, 0)
}
func assignTicket(t *testing.T, f Factory, id, agent string) store.Result {
	t.Helper()
	ticket, err := ReadTicket(f.Store.DB, id)
	if err != nil {
		t.Fatal(err)
	}
	base := AssignmentBase{Claim: ticket.Claim, Rev: ticket.Rev, SHA: gitSpec(t, filepath.Dir(f.Store.RepoPath), "rev-parse", "HEAD")}
	return ticketWrite(t, f, "human/terminal", "assign", func(tx *store.Tx) (string, error) { return f.Assign(tx, id, agent, base) }, 0)
}
func request(t *testing.T, f Factory, op string, args RequestArgs, want int) store.Result {
	t.Helper()
	return ticketWrite(t, f, "worker-1", "req "+op, func(tx *store.Tx) (string, error) { return f.Request(tx, Actor{"worker-1", "worker"}, op, "T-1", args) }, want)
}
func assignedFixture(t *testing.T) Factory {
	t.Helper()
	f := ticketFixture(t)
	addTickets(t, f)
	assignTicket(t, f, "T-1", "worker-1")
	return f
}
func amendTicket(t *testing.T, f Factory) {
	t.Helper()
	_, err := f.Store.DB.Exec(`INSERT INTO spec(version,text,basis_commit,affects,reserved,created_at,actor) VALUES(2,'[S-1] Changed','sha','["T-1"]','[]','later','human/terminal')`)
	if err != nil {
		t.Fatal(err)
	}
}
func TestTicketAdd(t *testing.T) {
	f := ticketFixture(t)
	addTickets(t, f)
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM ticket WHERE status='open' AND epoch=1 AND spec_read=1 AND size='m' AND claim=0 AND external_id IS NULL AND deps='[]'"); got != "2" {
		t.Fatalf("new tickets=%s", got)
	}
	ticketWrite(t, f, "human/terminal", "ticket add", func(tx *store.Tx) (string, error) { return f.AddTickets(tx, []byte(ticketsTOML)) }, 3)
	if _, err := f.Store.DB.Exec("UPDATE ticket SET status='cancelled' WHERE id='T-1'"); err != nil {
		t.Fatal(err)
	}
	replacement := []byte("[[ticket]]\nid='T-3'\ntitle='replacement'\nbody='body'\nowns=['S-1']\ndeps=['T-2']\nsize='s'\nexternal_id='external'\n")
	ticketWrite(t, f, "human/terminal", "ticket add", func(tx *store.Tx) (string, error) { return f.AddTickets(tx, replacement) }, 0)
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM ticket WHERE id='T-3' AND size='s' AND external_id='external' AND deps='[\"T-2\"]'"); got != "1" {
		t.Fatal("optional fields lost")
	}
	if _, err := f.Store.DB.Exec("UPDATE ticket SET status='merged'"); err != nil {
		t.Fatal(err)
	}
	spec := Spec{GitDir: f.Store.RepoPath, Dir: fmt.Sprintf("%s/spec", strings.TrimSuffix(f.Store.Path, "/jax.db"))}
	specWrite(t, f.Store, func(tx *store.Tx) (string, error) { return spec.Freeze(tx, "[S-1] Next feature\n") }, 0)
	ticketWrite(t, f, "human/terminal", "ticket add", func(tx *store.Tx) (string, error) {
		return f.AddTickets(tx, []byte("[[ticket]]\nid='T-4'\nowns=['S-1']\n"))
	}, 0)
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM ticket WHERE id='T-4' AND epoch=2 AND spec_read=2"); got != "1" {
		t.Fatal("epoch ownership was not isolated")
	}
}
func TestTicketValidation(t *testing.T) {
	cases := []struct{ name, text, reason string }{
		{"duplicate ids", strings.Replace(ticketsTOML, "id='T-2'", "id='T-1'", 1), "duplicate"},
		{"missing dependency", strings.Replace(ticketsTOML, "body='first'", "body='first'\ndeps=['missing']", 1), "depend"},
		{"cycle", strings.Replace(strings.Replace(ticketsTOML, "body='first'", "body='first'\ndeps=['T-2']", 1), "body='second'", "body='second'\ndeps=['T-1']", 1), "cycle"},
		{"unknown spec item", strings.Replace(ticketsTOML, "S-2", "S-9", 1), "S-9"},
		{"overlap", strings.Replace(ticketsTOML, "owns=['S-2']", "owns=['S-1','S-2']", 1), "S-1"},
		{"coverage", "[[ticket]]\nid='T-1'\nowns=['S-1']\n", "S-2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := ticketFixture(t)
			result := ticketWrite(t, f, "human/terminal", "ticket add", func(tx *store.Tx) (string, error) { return f.AddTickets(tx, []byte(tc.text)) }, 3)
			if !strings.Contains(result.Result, tc.reason) {
				t.Fatalf("rejection=%s", result.Result)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM ticket"); got != "0" {
				t.Fatal("rejected add wrote tickets")
			}
		})
	}
}
func TestTicketRequiresSpecAndRollsBack(t *testing.T) {
	s, spec := specFixture(t)
	f := Factory{Store: s}
	ticketWrite(t, f, "human/terminal", "ticket add", func(tx *store.Tx) (string, error) { return f.AddTickets(tx, []byte(ticketsTOML)) }, 4)
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Freeze(tx, "[S-1] One\n[S-2] Two\n") }, 0)
	if _, err := s.DB.Exec("CREATE TRIGGER fail_ticket BEFORE INSERT ON ticket WHEN NEW.id='T-2' BEGIN SELECT RAISE(ABORT,'ticket failure'); END"); err != nil {
		t.Fatal(err)
	}
	_, err := s.Write(context.Background(), store.Request{Actor: "human/terminal", Command: "ticket add"}, func(tx *store.Tx) (string, error) { return f.AddTickets(tx, []byte(ticketsTOML)) })
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) || sqliteErr.Code() != 1811 {
		t.Fatalf("expected SQLITE_CONSTRAINT_TRIGGER: %v", err)
	}
	if got := specValue(t, s.DB, "SELECT count(*) FROM ticket"); got != "0" {
		t.Fatal("partial ticket batch committed")
	}
}
func TestAssignTransitions(t *testing.T) {
	for _, status := range []string{"open", "assigned", "in_progress", "done", "needs_user", "blocked"} {
		t.Run(status, func(t *testing.T) {
			f := assignedFixture(t)
			if _, err := f.Store.DB.Exec("UPDATE ticket SET status=?,done_pr=12,done_ref='12',done_head_sha='old',done_spec_version=1,done_family='claude' WHERE id='T-1'", status); err != nil {
				t.Fatal(err)
			}
			before, err := ReadTicket(f.Store.DB, "T-1")
			if err != nil {
				t.Fatal(err)
			}
			result := assignTicket(t, f, "T-1", "worker-2")
			want := status
			if status != "needs_user" && status != "blocked" {
				want = "assigned"
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM ticket WHERE id='T-1' AND status=? AND owner='worker-2' AND claim=2 AND spec_read=1 AND rev=? AND done_pr IS NULL AND done_ref IS NULL AND done_head_sha IS NULL AND done_spec_version IS NULL AND done_family IS NULL", want, before.Rev+1); got != "1" {
				t.Fatal("assignment fields incorrect")
			}
			if got := specValue(t, f.Store.DB, "SELECT owner FROM assignment WHERE ticket='T-1' AND claim=2"); got != "worker-2" {
				t.Fatal("missing claim row")
			}
			if len(result.Effects) < 2 || result.Effects[0].Kind != "worktree" || result.Effects[0].Claim != 2 {
				t.Fatalf("effects=%+v", result.Effects)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE agent='worker-2' AND text='T-1 assigned, claim 2; run jax whoami' AND needs_worktree='T-1/c2'"); got != "1" {
				t.Fatal("missing worktree-gated doorbell")
			}
			wantStop := ""
			if status == "in_progress" {
				wantStop = "T-1/c1:lost"
			}
			if got := specValue(t, f.Store.DB, "SELECT COALESCE(stop_for,'') FROM agent WHERE name='worker-1'"); got != wantStop {
				t.Fatalf("stop_for=%s", got)
			}
			wantRows := "0"
			if status == "in_progress" {
				wantRows = "1"
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text='T-1 reassigned, stop'"); got != wantRows {
				t.Fatalf("stop doorbells=%s", got)
			}
		})
	}
}
func TestAssignGuards(t *testing.T) {
	for _, tc := range []struct {
		name, sql, target string
		code              int
	}{
		{"stopped", "UPDATE agent SET desired='stopped' WHERE name='worker-2'", "worker-2", 3},
		{"pending stop", "UPDATE agent SET stop_for='other:lost' WHERE name='worker-2'", "worker-2", 3},
		{"assigned worker", "UPDATE ticket SET owner='worker-2',status='assigned' WHERE id='T-2'", "worker-2", 3},
		{"working worker", "UPDATE ticket SET owner='worker-2',status='in_progress' WHERE id='T-2'", "worker-2", 3},
		{"dependency done", "UPDATE ticket SET deps='[\"T-2\"]' WHERE id='T-1'", "worker-2", 3},
		{"merged", "UPDATE ticket SET status='merged' WHERE id='T-1'", "worker-2", 3},
		{"cancelled", "UPDATE ticket SET status='cancelled' WHERE id='T-1'", "worker-2", 3},
		{"dispatcher", "SELECT 1", "dispatcher", 3}, {"unknown worker", "SELECT 1", "missing", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := assignedFixture(t)
			if _, err := f.Store.DB.Exec(tc.sql); err != nil {
				t.Fatal(err)
			}
			before, err := ReadTicket(f.Store.DB, "T-1")
			if err != nil {
				t.Fatal(err)
			}
			base := AssignmentBase{Claim: before.Claim, Rev: before.Rev, SHA: "sha"}
			ticketWrite(t, f, "human/terminal", "assign", func(tx *store.Tx) (string, error) { return f.Assign(tx, "T-1", tc.target, base) }, tc.code)
			if got := specValue(t, f.Store.DB, "SELECT claim FROM ticket WHERE id='T-1'"); got != "1" {
				t.Fatal("rejected assignment changed claim")
			}
		})
	}
	f := assignedFixture(t)
	before, err := ReadTicket(f.Store.DB, "T-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, base := range []AssignmentBase{{Claim: 0, Rev: before.Rev, SHA: "sha"}, {Claim: before.Claim, Rev: before.Rev - 1, SHA: "sha"}} {
		_, err := f.Store.Write(context.Background(), store.Request{Actor: "human/terminal", Command: "assign"}, func(tx *store.Tx) (string, error) { return f.Assign(tx, "T-1", "worker-2", base) })
		var retry store.Retry
		if !errors.As(err, &retry) {
			t.Fatalf("changed snapshot: %v", err)
		}
	}
	if _, err := f.Store.DB.Exec("UPDATE ticket SET deps='[\"T-2\"]' WHERE id='T-1'; UPDATE ticket SET status='merged' WHERE id='T-2'"); err != nil {
		t.Fatal(err)
	}
	assignTicket(t, f, "T-1", "worker-2")
}
func TestAssignNoOpAnyStatus(t *testing.T) {
	for _, status := range []string{"assigned", "in_progress", "done", "needs_user", "blocked", "merged", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			f := assignedFixture(t)
			if _, err := f.Store.DB.Exec("UPDATE ticket SET status=? WHERE id='T-1'", status); err != nil {
				t.Fatal(err)
			}
			before := specValue(t, f.Store.DB, "SELECT rev FROM ticket WHERE id='T-1'")
			base, err := f.PrepareAssign(context.Background(), "T-1")
			base.Err = err
			result := ticketWrite(t, f, "human/terminal", "assign", func(tx *store.Tx) (string, error) {
				return f.Assign(tx, "T-1", "worker-1", base)
			}, 0)
			if result.Result != "no-op" || len(result.Effects) != 0 {
				t.Fatalf("no-op=%+v", result)
			}
			if got := specValue(t, f.Store.DB, "SELECT rev FROM ticket WHERE id='T-1'"); got != before {
				t.Fatal("no-op changed revision")
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM assignment"); got != "1" {
				t.Fatal("no-op created claim")
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox"); got != "1" {
				t.Fatal("no-op created doorbell")
			}
		})
	}
}

func TestDoneOrExitedDoesNotMakeWorkerBusy(t *testing.T) {
	f := assignedFixture(t)
	if _, err := f.Store.DB.Exec("UPDATE ticket SET owner='worker-2',status='done' WHERE id='T-2'; UPDATE agent SET last_state='exited' WHERE name='worker-2'"); err != nil {
		t.Fatal(err)
	}
	assignTicket(t, f, "T-1", "worker-2")
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM agent"); got != "3" {
		t.Fatalf("configured agent rows=%s", got)
	}
}
