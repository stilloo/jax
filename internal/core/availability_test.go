package core

import (
	"context"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func TestExitedWorkerCannotReceiveAssignment(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		t.Run(map[bool]string{false: "assign", true: "pass"}[automatic], func(t *testing.T) {
			f := remoteFactory(t)
			runBookkeep(t, f, f.EnsureAgents)
			if _, err := f.Store.DB.Exec("UPDATE agent SET last_state='exited' WHERE name='worker-1';UPDATE agent SET desired='stopped' WHERE name='worker-2'"); err != nil {
				t.Fatal(err)
			}
			if automatic {
				if err := f.passAssign(context.Background()); err != nil {
					t.Fatal(err)
				}
			} else {
				ticket, err := ReadTicket(f.Store.DB, "T-1")
				if err != nil {
					t.Fatal(err)
				}
				base := AssignmentBase{Claim: ticket.Claim, Rev: ticket.Rev, SHA: gitSpec(t, f.Store.RepoPath, "rev-parse", "HEAD")}
				r, err := f.Store.Write(context.Background(), store.Request{Actor: "human", Command: "assign"}, func(tx *store.Tx) (string, error) { return f.Assign(tx, "T-1", "worker-1", base) })
				if err != nil {
					t.Fatal(err)
				}
				if r.Code != 3 {
					t.Fatal("assigned exited worker")
				}
			}
			if got := specValue(t, f.Store.DB, "SELECT status FROM ticket WHERE id='T-1'"); got != "open" {
				t.Fatal(got)
			}
		})
	}
}
