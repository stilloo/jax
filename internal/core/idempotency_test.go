package core

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func domainSnapshot(t *testing.T, s *store.Store) string {
	t.Helper()
	var snapshot []string
	for _, table := range []string{"ticket", "assignment", "item", "outbox"} {
		rows, err := s.DB.Query(`PRAGMA table_info("` + table + `")`)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for rows.Next() {
			var cid, notnull, pk int
			var name, typ string
			var def any
			if err := rows.Scan(&cid, &name, &typ, &notnull, &def, &pk); err != nil {
				t.Fatal(err)
			}
			names = append(names, `"`+name+`"`)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		rows, err = s.DB.Query("SELECT " + strings.Join(names, ",") + " FROM " + table + " ORDER BY rowid")
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values := make([]any, len(names))
			refs := make([]any, len(names))
			for i := range refs {
				refs[i] = &values[i]
			}
			if err := rows.Scan(refs...); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(values)
			if err != nil {
				t.Fatal(err)
			}
			snapshot = append(snapshot, table+":"+string(data))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	return strings.Join(snapshot, "\n")
}
func TestContentNoOpSnapshots(t *testing.T) {
	for _, op := range []string{"assign", "start", "done", "reread"} {
		t.Run(op, func(t *testing.T) {
			f := assignedFixture(t)
			args := RequestArgs{Claim: 1, Version: 1, Ref: "17", SHA: "head"}
			if op == "start" || op == "done" {
				request(t, f, "start", args, 0)
			}
			if op == "done" {
				if _, err := f.Store.DB.Exec("UPDATE agent SET family='claude' WHERE name='worker-1'"); err != nil {
					t.Fatal(err)
				}
				request(t, f, "done", args, 0)
			}
			before := domainSnapshot(t, f.Store)
			var result store.Result
			if op == "assign" {
				ticket, err := ReadTicket(f.Store.DB, "T-1")
				if err != nil {
					t.Fatal(err)
				}
				base := AssignmentBase{Claim: ticket.Claim, Rev: ticket.Rev, SHA: "head"}
				result = ticketWrite(t, f, "human/terminal", "assign", func(tx *store.Tx) (string, error) { return f.Assign(tx, "T-1", "worker-1", base) }, 0)
			} else {
				result = request(t, f, op, args, 0)
			}
			if result.Result != "no-op" || len(result.Effects) != 0 {
				t.Fatalf("no-op result=%+v", result)
			}
			if after := domainSnapshot(t, f.Store); after != before {
				t.Fatalf("no-op records changed\nbefore=%s\nafter=%s", before, after)
			}
		})
	}
}
func TestAssignDoneDependency(t *testing.T) {
	f := assignedFixture(t)
	if _, err := f.Store.DB.Exec(`UPDATE ticket SET deps='["T-2"]' WHERE id='T-1'; UPDATE ticket SET status='done' WHERE id='T-2'`); err != nil {
		t.Fatal(err)
	}
	t1, err := ReadTicket(f.Store.DB, "T-1")
	if err != nil {
		t.Fatal(err)
	}
	base := AssignmentBase{Claim: t1.Claim, Rev: t1.Rev, SHA: "sha"}
	result := ticketWrite(t, f, "human/terminal", "assign", func(tx *store.Tx) (string, error) { return f.Assign(tx, "T-1", "worker-2", base) }, 3)
	if result.Result != "rejected:dependency is not merged: T-2" {
		t.Fatalf("dependency result=%+v", result)
	}
	if _, err := f.Store.DB.Exec("UPDATE ticket SET status='merged' WHERE id='T-2'"); err != nil {
		t.Fatal(err)
	}
	ticketWrite(t, f, "human/terminal", "assign", func(tx *store.Tx) (string, error) { return f.Assign(tx, "T-1", "worker-2", base) }, 0)
}
func TestRequestRereadTerminal(t *testing.T) {
	for _, status := range []string{"merged", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			f := assignedFixture(t)
			amendTicket(t, f)
			if _, err := f.Store.DB.Exec("UPDATE ticket SET status=? WHERE id='T-1'", status); err != nil {
				t.Fatal(err)
			}
			before := domainSnapshot(t, f.Store)
			request(t, f, "reread", RequestArgs{Claim: 1, Version: 2}, 3)
			if after := domainSnapshot(t, f.Store); after != before {
				t.Fatal("terminal reread changed records")
			}
		})
	}
}
func TestTicketIDValidation(t *testing.T) {
	for _, id := range []string{"", "../T", "a/b", "-bad", "a b"} {
		t.Run(id, func(t *testing.T) {
			f := ticketFixture(t)
			text := strings.Replace(ticketsTOML, "id='T-1'", "id='"+id+"'", 1)
			result := ticketWrite(t, f, "human/terminal", "ticket add", func(tx *store.Tx) (string, error) { return f.AddTickets(tx, []byte(text)) }, 3)
			if result.Result != "rejected:invalid ticket id: "+id {
				t.Fatalf("invalid ID result=%+v", result)
			}
		})
	}
	f := ticketFixture(t)
	ticketWrite(t, f, "human/terminal", "ticket add", func(tx *store.Tx) (string, error) {
		return f.AddTickets(tx, []byte(strings.Replace(ticketsTOML, "T-1", "Ticket_1.a-b", 1)))
	}, 0)
}
