package core

import (
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

const splitTickets = `[[ticket]]
id='T-2'
owns=['S-1']
[[ticket]]
id='T-3'
owns=['S-2']
`

func splitFixture(t *testing.T) Factory {
	t.Helper()
	f := ticketFixture(t)
	ticketWrite(t, f, "dispatcher", "ticket add", func(tx *store.Tx) (string, error) {
		return f.AddTickets(tx, []byte("[[ticket]]\nid='T-1'\nowns=['S-1','S-2']\n[[ticket]]\nid='T-after'\nowns=[]\ndeps=['T-1']\n"))
	}, 0)
	assignTicket(t, f, "T-1", "worker-1")
	request(t, f, "start", RequestArgs{Claim: 1}, 0)
	return f
}
func TestReplacementTicketsRewriteCoverageDependenciesAndStops(t *testing.T) {
	f := splitFixture(t)
	execState(t, f, "UPDATE ticket SET status='done',done_ref='ref',done_head_sha='head',done_spec_version=1,done_family='openai' WHERE id='T-1'")
	runBookkeep(t, f, func(tx *store.Tx) error { _, err := addItem(tx, "question", "T-1", "old", false); return err })
	ticketWrite(t, f, "dispatcher", "ticket add", func(tx *store.Tx) (string, error) { return f.AddTickets(tx, []byte(splitTickets), "T-1") }, 0)
	wantState(t, f, "cancelled//ref", "SELECT status||'/'||COALESCE(owner,'')||'/'||done_ref FROM ticket WHERE id='T-1'")
	wantState(t, f, "[\"T-2\",\"T-3\"]", "SELECT deps FROM ticket WHERE id='T-after'")
	wantState(t, f, "2", "SELECT count(*) FROM ticket WHERE id IN('T-2','T-3') AND epoch=1 AND status='open'")
	wantState(t, f, "closed/replaced by T-2,T-3", "SELECT state||'/'||answer FROM item WHERE id='N-1'")
	wantState(t, f, "T-1/c1:lost", "SELECT stop_for FROM agent WHERE name='worker-1'")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text='T-1 replaced, stop' AND ticket IS NULL")
}
func TestReplacementValidationAndRollback(t *testing.T) {
	for _, tc := range []struct{ name, text, setup, want string }{
		{"missing", strings.Replace(splitTickets, "owns=['S-2']", "owns=[]", 1), "", "S-2"},
		{"extra", strings.Replace(splitTickets, "owns=['S-2']", "owns=['S-2','S-3']", 1), "", "S-3"},
		{"cancelled", splitTickets, "UPDATE ticket SET status='cancelled' WHERE id='T-1'", "cancelled"},
		{"terminal", splitTickets, "UPDATE ticket SET status='merged' WHERE id='T-1'", "merged"},
		{"old epoch", splitTickets, "UPDATE ticket SET epoch=0 WHERE id='T-1'", "epoch"},
		{"cycle", splitTickets + "deps=['T-after']\n", "", "cycle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := splitFixture(t)
			if tc.setup != "" {
				execState(t, f, tc.setup)
			}
			before := domainSnapshot(t, f.Store)
			r := ticketWrite(t, f, "dispatcher", "ticket add", func(tx *store.Tx) (string, error) { return f.AddTickets(tx, []byte(tc.text), "T-1") }, 3)
			if !strings.Contains(r.Result, tc.want) || (tc.name == "missing" || tc.name == "extra") && !strings.Contains(r.Result, "replacement owns differ") {
				t.Fatal(r)
			}
			if before != domainSnapshot(t, f.Store) {
				t.Fatal("failed replacement changed state")
			}
		})
	}
}

func TestReplacementPreservesUnrelatedDepsAndAnsweredItems(t *testing.T) {
	f := splitFixture(t)
	execState(t, f, `INSERT INTO ticket(id,title,body,epoch,owns,deps,status,spec_read,updated_at) VALUES('T-other','','',1,'[]','["T-after"]','open',1,'old');UPDATE ticket SET deps='["T-1","T-2"]' WHERE id='T-after'`)
	runBookkeep(t, f, func(tx *store.Tx) error { _, err := addItem(tx, "question", "T-1", "answered", false); return err })
	execState(t, f, "UPDATE item SET state='answered',answer='keep' WHERE id='N-1'")
	ticketWrite(t, f, "dispatcher", "ticket add", func(tx *store.Tx) (string, error) { return f.AddTickets(tx, []byte(splitTickets), "T-1") }, 0)
	wantState(t, f, `["T-2","T-3"]`, "SELECT deps FROM ticket WHERE id='T-after'")
	wantState(t, f, `["T-after"]/0`, "SELECT deps||'/'||rev FROM ticket WHERE id='T-other'")
	wantState(t, f, "answered/keep", "SELECT state||'/'||answer FROM item WHERE id='N-1'")
}

func TestReplacementStopsOnlyWorkingOwner(t *testing.T) {
	for _, tc := range []struct{ status, thread string }{{"assigned", "T-else"}, {"assigned", "T-1"}, {"in_progress", "T-else"}} {
		t.Run(tc.status+"/"+tc.thread, func(t *testing.T) {
			f := splitFixture(t)
			execState(t, f, "UPDATE ticket SET status='"+tc.status+"' WHERE id='T-1'")
			// A consumed doorbell for another thread removes the assigned claim from WorkingIn.
			execState(t, f, `INSERT INTO log(at,actor,command,kind,result,ticket,detail) VALUES('old','worker-1','deliver','delivered','ok','`+tc.thread+`','{"marker":0}'),('old','worker-1','hook','hook','prompt',NULL,'{}')`)
			ticketWrite(t, f, "dispatcher", "ticket add", func(tx *store.Tx) (string, error) { return f.AddTickets(tx, []byte(splitTickets), "T-1") }, 0)
			stop := ""
			bells := "0"
			if tc.status == "in_progress" || tc.thread == "T-1" {
				stop = "T-1/c1:lost"
				bells = "1"
			}
			wantState(t, f, stop, "SELECT COALESCE(stop_for,'') FROM agent WHERE name='worker-1'")
			wantState(t, f, bells, "SELECT count(*) FROM outbox WHERE text='T-1 replaced, stop'")
		})
	}
}
