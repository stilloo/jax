package drills

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUnattendedPass(t *testing.T) {
	h := newHarness(t)
	h.addTickets(`[[ticket]]
id='T-3'
title='Queued'
body='Wait for an available worker'
owns=[]
`)
	h.scenario(`[[agent.worker-1.step]]
on='T-1 assigned'
cd='{worktree T-1 1}'
run=[['git','rev-parse','HEAD'],['jax','req','start','T-1','--claim','1']]
[[agent.worker-2.step]]
on='T-2 assigned'
cd='{worktree T-2 1}'
run=[['jax','req','start','T-2','--claim','1']]
`)
	h.want("0", "SELECT count(*) FROM agent WHERE handle IS NOT NULL")
	h.want("3", "SELECT count(*) FROM ticket WHERE status='open'")
	h.pass()
	h.want("3", "SELECT count(*) FROM agent WHERE handle IS NOT NULL AND spawned_at IS NOT NULL AND spawn_gen=0")
	h.want("in_progress/worker-1/1", "SELECT status||'/'||owner||'/'||claim FROM ticket WHERE id='T-1'")
	h.want("in_progress/worker-2/1", "SELECT status||'/'||owner||'/'||claim FROM ticket WHERE id='T-2'")
	h.want("2", "SELECT count(*) FROM assignment")
	h.ran("worker-1", h.worktree("T-1", 1), "git", "rev-parse", "HEAD")
	h.ran("worker-1", h.worktree("T-1", 1), "jax", "req", "start", "T-1", "--claim", "1")
	h.want("1", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND needs_worktree='T-1/c1' AND delivered_at IS NOT NULL")
	h.ran("worker-2", h.worktree("T-2", 1), "jax", "req", "start", "T-2", "--claim", "1")

	for _, ticket := range []string{"T-1", "T-2"} {
		if _, err := os.Stat(filepath.Join(h.worktree(ticket, 1), ".git")); err != nil {
			t.Fatal(err)
		}
	}
	h.want("T-1,T-2", "SELECT group_concat(ticket,',') FROM (SELECT ticket FROM assignment ORDER BY rowid)")
	h.want("1", "SELECT count(*) FROM outbox WHERE agent='worker-2' AND needs_worktree='T-2/c1' AND delivered_at IS NOT NULL")
	h.want("1", "SELECT count(*) FROM log WHERE kind='request' AND command='pass' AND actor='pass'")
	h.want("0", "SELECT count(*) FROM log WHERE actor LIKE 'human/%' AND command<>'spec freeze'")

	h.want("open", "SELECT status FROM ticket WHERE id='T-3'")
	h.pass()
	h.want("open", "SELECT status FROM ticket WHERE id='T-3'")
	h.want("2", "SELECT count(*) FROM assignment")
	h.want("0", "SELECT count(*) FROM assignment WHERE ticket='T-3'")
	h.want("2", "SELECT count(*) FROM ticket WHERE id IN ('T-1','T-2') AND status='in_progress' AND claim=1")
	h.want("2", "SELECT count(*) FROM log WHERE kind='request' AND command='pass' AND actor='pass'")
	h.want("0", "SELECT count(*) FROM log WHERE actor LIKE 'human/%' AND command<>'spec freeze'")
}
