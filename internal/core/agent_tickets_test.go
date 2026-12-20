package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

var ticketScheduler = Actor{"planner", "scheduler"}

func agentTicketFixture(t *testing.T) Factory {
	t.Helper()
	f := decisionScheduler(t, ticketFixture(t))
	addTickets(t, f)
	return f
}
func supportingTickets(ids ...string) string {
	var out strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&out, "[[ticket]]\nid='%s'\ntitle='Support %s'\nowns=[]\n", id, id)
	}
	return out.String()
}
func addTicketsAs(t *testing.T, f Factory, actor Actor, data, replaces string, code int) store.Result {
	t.Helper()
	return ticketWrite(t, f, actor.Name, "ticket add", func(tx *store.Tx) (string, error) {
		return f.AddTicketsAs(tx, actor, []byte(data), replaces)
	}, code)
}
func acceptTickets(t *testing.T, f Factory, actor Actor, id string, code int) store.Result {
	t.Helper()
	return ticketWrite(t, f, actor.Name, "spec accept", func(tx *store.Tx) (string, error) {
		return f.SpecAccept(tx, Spec{}, actor, id)
	}, code)
}
func rejectTickets(t *testing.T, f Factory, id, reason string, code int) store.Result {
	t.Helper()
	return ticketWrite(t, f, decisionHuman.Name, "spec reject", func(tx *store.Tx) (string, error) {
		return f.SpecReject(tx, Spec{}, id, reason)
	}, code)
}
func heldTicketID(t *testing.T, result store.Result) string {
	t.Helper()
	if !strings.HasPrefix(result.Result, "held N-") || result.Code != 0 || len(result.Effects) != 0 {
		t.Fatalf("expected committed hold without effects: %+v", result)
	}
	return strings.TrimSuffix(strings.Fields(result.Result)[1], ":")
}
func holdTickets(t *testing.T, f Factory, data, replaces string) string {
	t.Helper()
	return heldTicketID(t, addTicketsAs(t, f, ticketScheduler, data, replaces, 0))
}
func wantUnchanged(t *testing.T, f Factory, before string) {
	t.Helper()
	if decisionSnapshot(t, f) != before {
		t.Fatal("refusal changed domain state")
	}
}

func TestAddedTicketCapConfig(t *testing.T) {
	if (Config{}).addedTicketCap() != 3 {
		t.Fatal("literal default cap")
	}
	t.Setenv("JAX_HOME", t.TempDir())
	for _, tc := range []struct {
		text   string
		cap    int
		reason string
	}{
		{"", 3, ""}, {"added_ticket_cap=0\n", 0, ""}, {"added_ticket_cap=-1\n", 0, "added_ticket_cap must be at least 0"},
	} {
		writeFile(t, filepath.Join(os.Getenv("JAX_HOME"), "config.toml"), []byte(tc.text))
		config, err := LoadConfig()
		if tc.reason != "" {
			if err == nil || err.Error() != tc.reason {
				t.Fatalf("config error: %v", err)
			}
		} else if err != nil || config.addedTicketCap() != tc.cap {
			t.Fatalf("config: %+v, %v", config, err)
		}
	}
}

func TestAgentTicketPermissions(t *testing.T) {
	for _, actor := range []Actor{decisionWorker, {"other", "scheduler"}} {
		t.Run("direct/"+actor.Name, func(t *testing.T) {
			f := agentTicketFixture(t)
			before := decisionSnapshot(t, f)
			got := addTicketsAs(t, f, actor, supportingTickets("T-3"), "", 3)
			if got.Result != "rejected:not allowed for "+actor.Name {
				t.Fatal(got)
			}
			wantUnchanged(t, f, before)
		})
	}
	f := agentTicketFixture(t)
	for _, mode := range []string{"agent", "pass"} {
		execState(t, f, "UPDATE kv SET value=? WHERE key='schedule_mode'", mode)
		for _, actor := range []Actor{decisionHuman, {"dispatcher", "dispatcher"}, {"architect", "architect"}, decisionWorker, {"judge", "reviewer"}, ticketScheduler, {"other", "scheduler"}} {
			want := actor.Role == "human" || actor.Role == "dispatcher" || actor.Role == "architect" || mode == "agent" && actor == ticketScheduler
			ok, violation, err := f.Allowed(f.Store.DB, actor, "ticket add", PermissionArgs{})
			if err != nil || ok != want || violation != (actor.Role == "human") {
				t.Fatalf("%s %v: %t %t %v", mode, actor, ok, violation, err)
			}
		}
	}
	for _, kind := range []string{"tickets", "added"} {
		for _, actor := range []Actor{decisionHuman, {"dispatcher", "dispatcher"}} {
			ok, _, err := f.Allowed(f.Store.DB, actor, "answer", PermissionArgs{ItemKind: kind})
			if err != nil || ok {
				t.Fatalf("answer %s %v: %v", kind, actor, err)
			}
		}
	}
	execState(t, f, "UPDATE kv SET value='agent' WHERE key='schedule_mode'")
	for _, actor := range []Actor{{"dispatcher", "dispatcher"}, ticketScheduler} {
		ok, _, err := f.Allowed(f.Store.DB, actor, "spec accept", PermissionArgs{})
		if err != nil || ok {
			t.Fatalf("accept %v: %v", actor, err)
		}
	}
}

func TestSchedulerAddsTicket(t *testing.T) {
	f := agentTicketFixture(t)
	got := addTicketsAs(t, f, ticketScheduler, supportingTickets("T-3", "T-4"), "", 0)
	if got.Result != "applied" || len(got.Effects) != 0 {
		t.Fatal(got)
	}
	wantState(t, f, "2", "SELECT count(*) FROM ticket WHERE id IN ('T-3','T-4') AND added_by='planner' AND epoch=1 AND status='open'")
	for i, id := range []string{"T-3", "T-4"} {
		wantState(t, f, id+" added by planner: Support "+id, "SELECT body FROM item WHERE id=? AND kind='added' AND ticket=? AND created_by='planner'", fmt.Sprintf("N-%d", i+1), id)
	}
	wantState(t, f, "0", "SELECT count(*) FROM outbox")
	for _, tc := range []struct {
		data, target, reason string
		code                 int
	}{
		{"[[ticket]]\nid='T-5'\nowns=['S-1']\n", "", "T-5: a ticket the scheduler adds owns no spec items unless it uses --replaces", 3},
		{supportingTickets("T-5"), "T-2", "T-2 is assigned; the scheduler replaces only open tickets", 3},
		{supportingTickets("T-5"), "missing", "", 4},
		{"[[ticket", "", "invalid tickets:", 3},
	} {
		if tc.target == "T-2" {
			assignTicket(t, f, "T-2", "worker-1")
		}
		before := decisionSnapshot(t, f)
		got := addTicketsAs(t, f, ticketScheduler, tc.data, tc.target, tc.code)
		if tc.reason != "" && !strings.Contains(got.Result, tc.reason) {
			t.Fatal(got)
		}
		wantUnchanged(t, f, before)
	}
	// Replacement children inherit ownership and each generates a notice.
	f = agentTicketFixture(t)
	data := "[[ticket]]\nid='T-3'\ntitle='Child'\nowns=['S-1']\n" + supportingTickets("T-4")
	addTicketsAs(t, f, ticketScheduler, data, "T-1", 0)
	wantState(t, f, "cancelled", "SELECT status FROM ticket WHERE id='T-1'")
	wantState(t, f, "T-3,T-4", "SELECT value FROM kv WHERE key='replaced_by:T-1'")
	wantState(t, f, "2", "SELECT count(*) FROM item WHERE kind='added' AND state='open'")
	// Notices neither prevent assignment nor survive replacement of their ticket.
	assignTicket(t, f, "T-3", "worker-1")
	addTicketsAs(t, f, decisionHuman, "[[ticket]]\nid='T-5'\nowns=['S-1']\n", "T-3", 0)
	wantState(t, f, "closed/replaced by T-5", "SELECT state||'/'||answer FROM item WHERE ticket='T-3' AND kind='added'")
	t.Run("unowned spec items require replacement", func(t *testing.T) {
		f := decisionScheduler(t, ticketFixture(t))
		before := decisionSnapshot(t, f)
		got := addTicketsAs(t, f, ticketScheduler, ticketsTOML, "", 3)
		if got.Result != "rejected:T-1: a ticket the scheduler adds owns no spec items unless it uses --replaces" {
			t.Fatal(got)
		}
		wantUnchanged(t, f, before)
	})
}

func TestAddedByPerActor(t *testing.T) {
	for _, actor := range []Actor{decisionHuman, {"coordinator", "dispatcher"}, {"architect", "architect"}} {
		t.Run(actor.Role, func(t *testing.T) {
			f := ticketFixture(t)
			addTicketsAs(t, f, actor, ticketsTOML, "", 0)
			want := actor.Role
			if actor.Role == "architect" {
				want = "NULL"
			}
			wantState(t, f, "2", "SELECT count(*) FROM ticket WHERE COALESCE(added_by,'NULL')=?", want)
			wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='added'")
		})
	}
	s, spec := specFixture(t)
	f := Factory{Store: s}
	path := filepath.Join(filepath.Dir(s.Path), "tickets.toml")
	writeFile(t, path, []byte(ticketsTOML))
	specWrite(t, s, func(tx *store.Tx) (string, error) {
		return spec.Freeze(tx, "[S-1] One\n[S-2] Two\n", FreezeArgs{TicketsPath: path, Cut: func(tx *store.Tx, data []byte) (string, error) { return f.AddTickets(tx, data) }})
	}, 0)
	wantState(t, f, "2", "SELECT count(*) FROM ticket WHERE added_by IS NULL")
	wantState(t, f, "0", "SELECT count(*) FROM item")
}

func TestDispatcherTicketAddAgentMode(t *testing.T) {
	f := schedulerFixture(t)
	actor := Actor{"dispatcher", "dispatcher"}
	before := decisionSnapshot(t, f)
	got := addTicketsAs(t, f, actor, supportingTickets("T-3"), "", 3)
	if got.Result != "rejected:in agent mode the dispatcher adds tickets only with --replaces; ask the scheduler" {
		t.Fatal(got)
	}
	wantUnchanged(t, f, before)
	addTicketsAs(t, f, actor, "[[ticket]]\nid='T-3'\nowns=['S-1']\n", "T-1", 0)
	wantState(t, f, "dispatcher", "SELECT added_by FROM ticket WHERE id='T-3'")
	for i, mode := range []string{"pass", ""} {
		if mode == "" {
			execState(t, f, "DELETE FROM kv WHERE key='schedule_mode'")
		} else {
			execState(t, f, "UPDATE kv SET value=? WHERE key='schedule_mode'", mode)
		}
		addTicketsAs(t, f, actor, supportingTickets(fmt.Sprintf("T-%d", i+4)), "", 0)
	}
	for _, state := range []string{"live", "stopped", "dead", "removed", "handle grace", "missing handle"} {
		t.Run(state, func(t *testing.T) {
			f := schedulerFixture(t)
			switch state {
			case "stopped":
				execState(t, f, "UPDATE agent SET desired='stopped' WHERE name='planner'")
			case "dead":
				agentLog(t, f, "planner", "dead", "applied", "", "{}")
			case "removed":
				f.Config.Agents = f.Config.Agents[:len(f.Config.Agents)-1]
			case "handle grace", "missing handle":
				execState(t, f, "UPDATE agent SET handle=NULL WHERE name='planner'")
				runBookkeep(t, f, f.schedulerHandle)
				seconds := 240
				if state == "missing handle" {
					seconds++
				}
				schedulerAt(t, seconds)
			}
			wantState(t, f, "agent", "SELECT value FROM kv WHERE key='schedule_mode'")
			before := decisionSnapshot(t, f)
			code := 0
			if state == "live" || state == "handle grace" {
				code = 3
			}
			got := addTicketsAs(t, f, actor, supportingTickets("T-3"), "", code)
			if code == 3 {
				if got.Result != "rejected:in agent mode the dispatcher adds tickets only with --replaces; ask the scheduler" {
					t.Fatal(got)
				}
				wantUnchanged(t, f, before)
			} else {
				if got.Result != "applied" || len(got.Effects) != 0 {
					t.Fatal(got)
				}
				wantState(t, f, "dispatcher/open", "SELECT added_by||'/'||status FROM ticket WHERE id='T-3'")
				wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='added'")
			}
		})
	}

}

func TestTicketAddHeld(t *testing.T) {
	f := agentTicketFixture(t)
	addTicketsAs(t, f, ticketScheduler, supportingTickets("T-3", "T-4", "T-5"), "", 0)
	execState(t, f, "DELETE FROM item")
	data := "# preserve this comment\n[[ticket]]\nid='T-7'\ntitle='Replacement'\nowns=['S-1']\n"
	execState(t, f, "UPDATE ticket SET deps='[\"T-1\"]' WHERE id='T-2'")
	beforeTickets := specValue(t, f.Store.DB, "SELECT json_group_array(json_object('id',id,'status',status,'deps',deps,'rev',rev)) FROM ticket")
	req := store.Request{Actor: "planner", Command: "ticket add", RID: "hold-once"}
	result, err := f.Store.Write(context.Background(), req, func(tx *store.Tx) (string, error) { return f.AddTicketsAs(tx, ticketScheduler, []byte(data), "T-1") })
	if err != nil || result.Result != "held N-1: over the cap of 3; waiting for the human" {
		t.Fatalf("%+v %v", result, err)
	}
	id := heldTicketID(t, result)
	wantState(t, f, result.Result, "SELECT result FROM log WHERE rid='hold-once'")
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE id=? AND kind='tickets' AND state='open' AND ticket IS NULL AND created_by='planner' AND body='over the cap of 3 in epoch 1: T-7 Replacement (replaces T-1)'", id)
	var held heldTickets
	if err := json.Unmarshal([]byte(specValue(t, f.Store.DB, "SELECT value FROM kv WHERE key=?", "tickets:"+id)), &held); err != nil {
		t.Fatal(err)
	}
	if held.Epoch != 1 || held.Replaces != "T-1" || held.TOML != data {
		t.Fatalf("held=%+v", held)
	}
	wantState(t, f, beforeTickets, "SELECT json_group_array(json_object('id',id,'status',status,'deps',deps,'rev',rev)) FROM ticket")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='replaced_by:T-1'")
	wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='added'")
	wantState(t, f, "0", "SELECT count(*) FROM outbox")
	before := decisionSnapshot(t, f)
	replay, err := f.Store.Write(context.Background(), req, func(*store.Tx) (string, error) { t.Fatal("replayed callback"); return "", nil })
	if err != nil || !replay.Replayed || replay.Result != result.Result || replay.Code != 0 || len(replay.Effects) != 0 {
		t.Fatalf("%+v %v", replay, err)
	}
	wantUnchanged(t, f, before)
}

func TestHeldValidatesFirst(t *testing.T) {
	for _, tc := range []struct{ name, data, target, setup string }{
		{"duplicate", supportingTickets("T-1"), "", ""},
		{"dependency", supportingTickets("T-7") + "deps=['missing']\n", "", ""},
		{"cycle", supportingTickets("T-7") + "deps=['T-7']\n", "", ""},
		{"unknown item", "[[ticket]]\nid='T-7'\nowns=['S-1','S-9']\n", "T-1", `UPDATE ticket SET owns='["S-1","S-9"]' WHERE id='T-1'`},
		{"uncovered", "[[ticket]]\nid='T-7'\nowns=['S-1']\n", "T-1", "UPDATE spec SET text=text||'[S-3] Third'"},
		{"replacement owns", supportingTickets("T-7"), "T-1", ""},
		{"replacement duplicate", "[[ticket]]\nid='T-2'\nowns=['S-1']\n", "T-1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := agentTicketFixture(t)
			zero := 0
			f.Config.AddedTicketCap = &zero
			if tc.setup != "" {
				execState(t, f, tc.setup)
			}
			before := decisionSnapshot(t, f)
			base := ticketWrite(t, f, "human/terminal", "ticket add", func(tx *store.Tx) (string, error) { return f.AddTickets(tx, []byte(tc.data), tc.target) }, 3)
			wantUnchanged(t, f, before)
			got := addTicketsAs(t, f, ticketScheduler, tc.data, tc.target, 3)
			if got.Result != base.Result {
				t.Fatalf("scheduler=%s base=%s", got.Result, base.Result)
			}
			wantUnchanged(t, f, before)
		})
	}
}

func TestCapCount(t *testing.T) {
	t.Run("batch held whole and boundary applies", func(t *testing.T) {
		f := agentTicketFixture(t)
		addTicketsAs(t, f, ticketScheduler, supportingTickets("T-3", "T-4"), "", 0)
		holdTickets(t, f, supportingTickets("T-5", "T-6"), "")
		wantState(t, f, "0", "SELECT count(*) FROM ticket WHERE id IN ('T-5','T-6')")
		if got := addTicketsAs(t, f, ticketScheduler, supportingTickets("T-7"), "", 0); got.Result != "applied" {
			t.Fatal(got)
		}
	})
	t.Run("cancelled replacements count", func(t *testing.T) {
		f := agentTicketFixture(t)
		addTicketsAs(t, f, ticketScheduler, supportingTickets("T-3"), "", 0)
		addTicketsAs(t, f, ticketScheduler, supportingTickets("T-4", "T-5"), "T-3", 0)
		holdTickets(t, f, supportingTickets("T-6"), "")
		wantState(t, f, "3", "SELECT count(*) FROM ticket WHERE added_by='planner'")
	})
	t.Run("earlier epoch excluded", func(t *testing.T) {
		f := agentTicketFixture(t)
		addTicketsAs(t, f, ticketScheduler, supportingTickets("T-3", "T-4", "T-5"), "", 0)
		execState(t, f, "UPDATE ticket SET status='cancelled'")
		spec := Spec{GitDir: f.Store.RepoPath, Dir: filepath.Join(filepath.Dir(f.Store.Path), "spec")}
		specWrite(t, f.Store, func(tx *store.Tx) (string, error) { return spec.Freeze(tx, "[S-1] Next\n", FreezeArgs{}) }, 0)
		addTicketsAs(t, f, decisionHuman, "[[ticket]]\nid='T-6'\nowns=['S-1']\n", "", 0)
		if got := addTicketsAs(t, f, ticketScheduler, supportingTickets("T-7"), "", 0); got.Result != "applied" {
			t.Fatal(got)
		}
	})
	t.Run("zero holds", func(t *testing.T) {
		f := agentTicketFixture(t)
		writeFile(t, filepath.Join(os.Getenv("JAX_HOME"), "config.toml"), []byte("added_ticket_cap=0\n"))
		config, err := LoadConfig()
		if err != nil {
			t.Fatal(err)
		}
		f.Config.AddedTicketCap = config.AddedTicketCap
		holdTickets(t, f, supportingTickets("T-3"), "")
	})
}

func TestAcceptHeldTickets(t *testing.T) {
	for _, mode := range []string{"agent", "pass"} {
		for _, replaces := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/replaces=%t", mode, replaces), func(t *testing.T) {
				f := agentTicketFixture(t)
				addTicketsAs(t, f, ticketScheduler, supportingTickets("T-3", "T-4"), "", 0)
				data := supportingTickets("T-7", "T-8")
				target := ""
				if replaces {
					data = "[[ticket]]\nid='T-7'\nowns=['S-1']\n" + supportingTickets("T-8")
					target = "T-1"
				}
				id := holdTickets(t, f, data, target)
				for _, actor := range []Actor{{"dispatcher", "dispatcher"}, ticketScheduler} {
					before := decisionSnapshot(t, f)
					acceptTickets(t, f, actor, id, 3)
					wantUnchanged(t, f, before)
				}
				execState(t, f, "UPDATE kv SET value=? WHERE key='schedule_mode'", mode)
				got := acceptTickets(t, f, decisionHuman, id, 0)
				wantState(t, f, "2", "SELECT count(*) FROM ticket WHERE id IN ('T-7','T-8') AND added_by='human'")
				wantState(t, f, "accepted/human/terminal/2026-11-05T00:00:00Z", "SELECT state||'/'||answered_by||'/'||answered_at FROM item WHERE id=?", id)
				wantState(t, f, "2", "SELECT count(*) FROM item WHERE kind='added'")
				wantState(t, f, "1", "SELECT count(*) FROM kv WHERE key=?", "tickets:"+id)
				if mode == "agent" {
					wantState(t, f, "N-3 accepted: T-7, T-8 added", "SELECT text FROM outbox WHERE agent='planner'")
					if len(got.Effects) != 1 {
						t.Fatal(got)
					}
					// Two counted tickets plus one reaches three, so the add applies.
					if got := addTicketsAs(t, f, ticketScheduler, supportingTickets("T-9"), "", 0); got.Result != "applied" {
						t.Fatal(got)
					}
				} else {
					wantState(t, f, "0", "SELECT count(*) FROM outbox")
					if len(got.Effects) != 0 {
						t.Fatal(got)
					}
				}
				if replaces {
					wantState(t, f, "cancelled", "SELECT status FROM ticket WHERE id='T-1'")
					wantState(t, f, "T-7,T-8", "SELECT value FROM kv WHERE key='replaced_by:T-1'")
				}
				before := decisionSnapshot(t, f)
				if got := acceptTickets(t, f, decisionHuman, id, 3); got.Result != "rejected:"+id+" is not open" {
					t.Fatal(got)
				}
				wantUnchanged(t, f, before)
				acceptTickets(t, f, decisionHuman, "missing", 4)
			})
		}
	}
}

func TestAcceptHeldAfterEpochChange(t *testing.T) {
	f := agentTicketFixture(t)
	zero := 0
	f.Config.AddedTicketCap = &zero
	id := holdTickets(t, f, supportingTickets("T-7"), "")
	execState(t, f, "UPDATE ticket SET status='cancelled'")
	spec := Spec{GitDir: f.Store.RepoPath, Dir: filepath.Join(filepath.Dir(f.Store.Path), "spec")}
	specWrite(t, f.Store, func(tx *store.Tx) (string, error) { return spec.Freeze(tx, "[S-1] Next\n", FreezeArgs{}) }, 0)
	addTicketsAs(t, f, decisionHuman, "[[ticket]]\nid='T-9'\nowns=['S-1']\n", "", 0)
	before := decisionSnapshot(t, f)
	if got := acceptTickets(t, f, decisionHuman, id, 3); got.Result != "rejected:N-1 was for epoch 1; ask the scheduler to resubmit" {
		t.Fatal(got)
	}
	wantUnchanged(t, f, before)
	rejectTickets(t, f, id, "new epoch", 0)
}

func TestAcceptHeldRevalidates(t *testing.T) {
	f := agentTicketFixture(t)
	zero := 0
	f.Config.AddedTicketCap = &zero
	id := holdTickets(t, f, supportingTickets("T-7"), "")
	addTicketsAs(t, f, decisionHuman, supportingTickets("T-7"), "", 0)
	before := decisionSnapshot(t, f)
	if got := acceptTickets(t, f, decisionHuman, id, 3); got.Result != "rejected:duplicate ticket: T-7" {
		t.Fatal(got)
	}
	wantUnchanged(t, f, before)
	wantState(t, f, "open", "SELECT state FROM item WHERE id=?", id)
}

func TestRejectHeldTickets(t *testing.T) {
	for _, mode := range []string{"agent", "pass"} {
		t.Run(mode, func(t *testing.T) {
			f := agentTicketFixture(t)
			zero := 0
			f.Config.AddedTicketCap = &zero
			id := holdTickets(t, f, supportingTickets("T-7"), "")
			execState(t, f, "UPDATE kv SET value=? WHERE key='schedule_mode'", mode)
			got := rejectTickets(t, f, id, "too much", 0)
			wantState(t, f, "rejected/too much/human/terminal/2026-11-05T00:00:00Z", "SELECT state||'/'||answer||'/'||answered_by||'/'||answered_at FROM item WHERE id=?", id)
			wantState(t, f, "0", "SELECT count(*) FROM ticket WHERE id='T-7'")
			wantState(t, f, "0", "SELECT count(*) FROM taste")
			wantState(t, f, "1", "SELECT count(*) FROM kv WHERE key=?", "tickets:"+id)
			if mode == "agent" {
				wantState(t, f, "N-1 rejected: too much", "SELECT text FROM outbox WHERE agent='planner'")
				if len(got.Effects) != 1 {
					t.Fatal(got)
				}
			} else {
				wantState(t, f, "0", "SELECT count(*) FROM outbox")
				if len(got.Effects) != 0 {
					t.Fatal(got)
				}
			}
			before := decisionSnapshot(t, f)
			if got := rejectTickets(t, f, id, "again", 3); got.Result != "rejected:"+id+" is not open" {
				t.Fatal(got)
			}
			wantUnchanged(t, f, before)
		})
	}
}

func TestSpecAcceptRoutesProposals(t *testing.T) {
	for _, accept := range []bool{false, true} {
		t.Run(fmt.Sprint(accept), func(t *testing.T) {
			s, spec := specFixture(t)
			freezeSpec(t, s, spec)
			f := Factory{Store: s}
			addSpecTicket(t, s, "T-1", "open", "")
			id := proposeSpec(t, s, spec, "change", []string{"T-1"}, amendment)
			if accept {
				specWrite(t, s, func(tx *store.Tx) (string, error) { return f.SpecAccept(tx, spec, decisionHuman, id) }, 0)
				wantState(t, f, "2", "SELECT max(version) FROM spec")
				wantState(t, f, amendedSpec, "SELECT text FROM spec WHERE version=2")
				wantState(t, f, "accepted", "SELECT state FROM item WHERE id=?", id)
			} else {
				specWrite(t, s, func(tx *store.Tx) (string, error) { return f.SpecReject(tx, spec, id, "keep it") }, 0)
				wantState(t, f, "1", "SELECT max(version) FROM spec")
				wantState(t, f, "rejected", "SELECT state FROM item WHERE id=?", id)
			}
		})
	}
}

func TestAnswerRefusedOnTicketsAndAdded(t *testing.T) {
	f := assignedFixture(t)
	for i, kind := range []string{"tickets", "added"} {
		id := fmt.Sprintf("N-%d", i+1)
		addAnswerItem(t, f, id, kind)
		for _, actor := range []Actor{decisionHuman, {"dispatcher", "dispatcher"}} {
			before := decisionSnapshot(t, f)
			got := answerItem(t, f, actor, id, "yes", "", "", 3)
			reason := "use spec accept or spec reject"
			if kind == "added" {
				reason = "use jax ack"
			}
			if got.Result != "rejected:"+reason {
				t.Fatal(got)
			}
			wantUnchanged(t, f, before)
		}
	}
}

func TestAckAddedNotices(t *testing.T) {
	f := assignedFixture(t)
	for i, kind := range []string{"added", "decision", "added", "tickets", "question", "scheduler"} {
		addAnswerItem(t, f, fmt.Sprintf("N-%d", i+1), kind)
	}
	ackDecision(t, f, decisionHuman, "N-1", 0)
	wantState(t, f, "closed/human/terminal/NULL/2026-11-05T00:00:00Z", "SELECT state||'/'||answered_by||'/'||COALESCE(answer,'NULL')||'/'||answered_at FROM item WHERE id='N-1'")
	ackDecision(t, f, decisionHuman, "all", 0)
	wantState(t, f, "3", "SELECT count(*) FROM item WHERE state='closed' AND kind IN ('decision','added')")
	wantState(t, f, "3", "SELECT count(*) FROM item WHERE state='open' AND kind IN ('tickets','question','scheduler')")
	before := decisionSnapshot(t, f)
	if got := ackDecision(t, f, decisionHuman, "N-4", 3); got.Result != "rejected:N-4 is not a decision or added notice" {
		t.Fatal(got)
	}
	wantUnchanged(t, f, before)
}

func TestDispatcherNotRungForTicketItems(t *testing.T) {
	for _, question := range []bool{false, true} {
		t.Run(fmt.Sprint(question), func(t *testing.T) {
			f := assignedFixture(t)
			addAnswerItem(t, f, "N-1", "added")
			addAnswerItem(t, f, "N-2", "tickets")
			if question {
				addAnswerItem(t, f, "N-3", "question")
			}
			execState(t, f, "DELETE FROM outbox")
			if err := f.passDispatcher(context.Background()); err != nil {
				t.Fatal(err)
			}
			wantState(t, f, "2", "SELECT count(*) FROM item WHERE kind IN ('added','tickets') AND seen_at='2026-11-05T00:00:00Z'")
			if question {
				wantState(t, f, "new: N-3; run jax needs-you", "SELECT text FROM outbox")
			} else {
				wantState(t, f, "0", "SELECT count(*) FROM outbox")
			}
		})
	}
}

func TestWhoamiAddedCount(t *testing.T) {
	f := agentTicketFixture(t)
	runBookkeep(t, f, f.EnsureAgents)
	addTicketsAs(t, f, ticketScheduler, supportingTickets("T-3", "T-4"), "", 0)
	ticketWrite(t, f, "pass", "item", func(tx *store.Tx) (string, error) { return addItem(tx, "scheduler", "", "Human choice", false) }, 0)
	for _, actor := range []Actor{ticketScheduler, decisionWorker} {
		var out bytes.Buffer
		if err := f.Read(context.Background(), actor, "whoami", "", false, &out); err != nil {
			t.Fatal(err)
		}
		text := out.String()
		if actor.Role == "scheduler" {
			last := -1
			for _, line := range []string{"available: worker-2", "added: 2 of 3 this epoch", "N-3 Human choice"} {
				i := strings.Index(text, line)
				if i <= last {
					t.Fatalf("missing or unordered %q: %s", line, text)
				}
				last = i
			}
		} else if strings.Contains(text, "added:") {
			t.Fatal(text)
		}
	}
}

func TestSchedulerCannotClearPendingCut(t *testing.T) {
	f := decisionScheduler(t, ticketFixture(t))
	execState(t, f, "INSERT INTO kv(key,value) VALUES('cut_pending:architect','v1')")
	before := decisionSnapshot(t, f)
	if got := addTicketsAs(t, f, ticketScheduler, supportingTickets("T-3"), "", 3); got.Result != "rejected:uncovered spec items: S-1,S-2" {
		t.Fatal(got)
	}
	wantUnchanged(t, f, before)
	wantState(t, f, "v1", "SELECT value FROM kv WHERE key='cut_pending:architect'")
}

func TestAddedNoticesNeverBlock(t *testing.T) {
	f, _, _ := readyFixture(t, readyBinary(t))
	addAnswerItem(t, f, "N-1", "added")
	runReady(t, f, 0)
	request(t, f, "needs-user", RequestArgs{Claim: 1, Question: "Which?"}, 0)
	id := specValue(t, f.Store.DB, "SELECT id FROM item WHERE kind='question'")
	answerItem(t, f, decisionHuman, id, "First", "", "", 0)
	wantState(t, f, "done", "SELECT status FROM ticket WHERE id='T-1'")
	wantState(t, f, "open", "SELECT state FROM item WHERE id='N-1'")
	runReady(t, f, 0)
	n, err := f.NeedsYou(context.Background())
	if err != nil || len(n.Ready) != 1 {
		t.Fatalf("notice blocked ready list: %+v %v", n, err)
	}
}
