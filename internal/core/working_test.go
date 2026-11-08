package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func agentLog(t *testing.T, f Factory, agent, kind, result, ticket, detail string) int64 {
	t.Helper()
	if kind == "delivered" {
		var fields map[string]any
		if err := json.Unmarshal([]byte(detail), &fields); err != nil {
			t.Fatal(err)
		}
		if fields == nil {
			fields = map[string]any{}
		}
		if _, ok := fields["marker"]; !ok {
			marker := agentLog(t, f, agent, "delivering", "applied", ticket, detail)
			fields["marker"] = marker
			data, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			detail = string(data)
		}
	}
	r, err := f.Store.DB.Exec("INSERT INTO log(at,actor,command,ticket,kind,result,detail) VALUES('2026-11-05T00:00:00Z',?,'test',NULLIF(?,''),?,?,?)", agent, ticket, kind, result, detail)
	if err != nil {
		t.Fatal(err)
	}
	id, err := r.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}
func workingFixture(t *testing.T) Factory {
	t.Helper()
	f := completedFactory(t)
	if _, err := f.Store.DB.Exec("UPDATE ticket SET owner='worker-1',status='done' WHERE id='T-2';INSERT INTO ticket(id,title,body,epoch,owns,status,owner,claim,spec_read,updated_at) VALUES('T-live','live','',1,'[]','in_progress','worker-1',1,1,'now')"); err != nil {
		t.Fatal(err)
	}
	agentLog(t, f, "worker-1", "spawn", "applied", "", "")
	return f
}
func assertWorking(t *testing.T, f Factory, want ...string) {
	t.Helper()
	got, err := WorkingIn(f.Store.DB, "worker-1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("working=%v want %v", got, want)
	}
}
func TestWorkingInConsumptionAndSessionBoundary(t *testing.T) {
	f := workingFixture(t)
	assertWorking(t, f, "T-1", "T-2", "T-live")
	agentLog(t, f, "worker-1", "hook", "prompt", "", "{}")
	agentLog(t, f, "worker-1", "delivered", "applied", "T-1", `{"outbox":1}`)
	agentLog(t, f, "worker-2", "hook", "prompt", "", "{}")
	assertWorking(t, f, "T-1", "T-2", "T-live")
	agentLog(t, f, "worker-1", "hook", "pre_tool", "", "{}")
	agentLog(t, f, "worker-1", "request", "prompt", "", "{}")
	assertWorking(t, f, "T-1", "T-2", "T-live")
	agentLog(t, f, "worker-1", "hook", "prompt", "", "{}")
	assertWorking(t, f, "T-1", "T-live")
	agentLog(t, f, "worker-2", "spawn", "applied", "", "")
	agentLog(t, f, "worker-2", "delivered", "applied", "T-2", "{}")
	agentLog(t, f, "worker-2", "hook", "prompt", "", "{}")
	assertWorking(t, f, "T-1", "T-live")
	agentLog(t, f, "worker-1", "delivered", "applied", "T-2", `{"outbox":2}`)
	agentLog(t, f, "worker-1", "hook", "prompt", "", "{}")
	assertWorking(t, f, "T-2", "T-live")
	agentLog(t, f, "worker-1", "delivered", "applied", "T-1", `{"outbox":3}`)
	agentLog(t, f, "worker-2", "hook", "prompt", "", "{}")
	assertWorking(t, f, "T-2", "T-live")
	agentLog(t, f, "worker-1", "hook", "prompt", "", "{}")
	// Null-ticket stop messages cannot replace the latest consumed ticket.
	agentLog(t, f, "worker-1", "delivered", "applied", "", `{"outbox":4}`)
	agentLog(t, f, "worker-1", "hook", "prompt", "", "{}")
	assertWorking(t, f, "T-1", "T-live")
	if _, err := f.Store.DB.Exec("UPDATE ticket SET owner='worker-2' WHERE id='T-1'"); err != nil {
		t.Fatal(err)
	}
	assertWorking(t, f, "T-live")
	// A new boundary excludes prior deliveries even at the same timestamp.
	agentLog(t, f, "worker-1", "spawn", "applied", "", "")
	assertWorking(t, f, "T-2", "T-live")
	if _, err := f.Store.DB.Exec("UPDATE ticket SET status='merged' WHERE id='T-2'"); err != nil {
		t.Fatal(err)
	}
	assertWorking(t, f, "T-live")
	if _, err := f.Store.DB.Exec("UPDATE ticket SET status='cancelled' WHERE id='T-2'"); err != nil {
		t.Fatal(err)
	}
	assertWorking(t, f, "T-live")
}
func TestAssignUsesWorkingInBeforeOwnershipChanges(t *testing.T) {
	for _, where := range []string{"fresh", "T-1", "T-2", "in-progress"} {
		t.Run(where, func(t *testing.T) {
			f := workingFixture(t)
			if where != "fresh" {
				target := where
				if target == "in-progress" {
					target = "T-2"
					if _, err := f.Store.DB.Exec("UPDATE ticket SET status='in_progress' WHERE id='T-1'"); err != nil {
						t.Fatal(err)
					}
				}
				agentLog(t, f, "worker-1", "delivered", "applied", target, "{}")
				agentLog(t, f, "worker-1", "hook", "prompt", "", "{}")
			}
			assignTicket(t, f, "T-1", "worker-2")
			want := "T-1/c1:lost"
			if where == "T-2" {
				want = "NULL"
			}
			if got := specValue(t, f.Store.DB, "SELECT COALESCE(stop_for,'NULL') FROM agent WHERE name='worker-1'"); got != want {
				t.Fatalf("%s want %s", got, want)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE text='T-1 reassigned, stop' AND ticket IS NULL"); got != map[bool]string{true: "0", false: "1"}[where == "T-2"] {
				t.Fatal(got)
			}
			if got := specValue(t, f.Store.DB, "SELECT ticket FROM outbox WHERE text LIKE 'T-1 assigned, claim 2%'"); got != "T-1" {
				t.Fatal(got)
			}
		})
	}
}
func TestDeliveredLogIsAtomicAndAttributed(t *testing.T) {
	f := assignedFixture(t)
	runtimeProbe(t)
	f.Config.Runtime = "probe"
	if _, err := f.Store.DB.Exec("UPDATE agent SET handle='h1';UPDATE outbox SET needs_worktree=NULL"); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := f.Store.DB.QueryRow("SELECT id FROM outbox LIMIT 1").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Store.DB.Exec("CREATE TRIGGER fail_delivered BEFORE INSERT ON log WHEN NEW.kind='delivered' BEGIN SELECT RAISE(ABORT,'delivery log failure');END"); err != nil {
		t.Fatal(err)
	}
	err := f.deliver(context.Background(), store.Request{Actor: "pass", Command: "repair"}, id)
	var coded interface{ Code() int }
	// The driver constraint remains discoverable through the bookkeeping wrapper.
	if !errors.As(err, &coded) || coded.Code() != 1811 {
		t.Fatalf("expected SQLITE_CONSTRAINT_TRIGGER: %v", err)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE delivered_at IS NOT NULL"); got != "0" {
		t.Fatal(got)
	}
	if _, err := f.Store.DB.Exec("DROP TRIGGER fail_delivered"); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 2; n++ {
		if err := f.deliver(context.Background(), store.Request{Actor: "pass", Command: "repair"}, id); err != nil {
			t.Fatal(err)
		}
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='delivered' AND actor='worker-1' AND ticket='T-1' AND json_extract(detail,'$.outbox')=?", id); got != "1" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='delivering'"); got != "2" {
		t.Fatal("retry marker count: " + got)
	}
	if got := specValue(t, f.Store.DB, `SELECT count(*) FROM log d WHERE d.kind='delivered' AND json_extract(d.detail,'$.marker')=(SELECT MAX(id) FROM log WHERE kind='delivering') AND json_extract(d.detail,'$.marker')<d.id`); got != "1" {
		t.Fatal("success did not reference latest attempt marker: " + got)
	}
}
func TestCodexIdleNudge(t *testing.T) {
	for _, tc := range []struct {
		state, hook string
		want        int
	}{{"unsupported", "stop", 1}, {"unsupported", "pre_tool", 0}, {"unsupported", "prompt", 0}, {"working", "stop", 0}, {"idle", "pre_tool", 1}} {
		t.Run(fmt.Sprint(tc), func(t *testing.T) {
			f := assignedFixture(t)
			if _, err := f.Store.DB.Exec("UPDATE agent SET last_state=?,last_hook=?,nudged_at=NULL WHERE name='worker-1';DELETE FROM outbox", tc.state, tc.hook); err != nil {
				t.Fatal(err)
			}
			if err := f.passNudges(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE ticket='T-1'"); got != fmt.Sprint(tc.want) {
				t.Fatal(got)
			}
		})
	}
}
