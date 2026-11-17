package drills

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompletionDoorbellWakesDispatcher(t *testing.T) {
	h := staffedHarness(t)
	head := h.git(h.repo, "rev-parse", "HEAD")
	h.scenario(fmt.Sprintf(`[[agent.worker-1.step]]
on='T-1 assigned'
cd='{worktree T-1 1}'
run=[['jax','req','start','T-1','--claim','1'],['jax','req','done','T-1','--claim','1','--sha','%s','--ref','17']]
[[agent.dispatcher.step]]
on='T-1 done at %s (17); review it'
run=[['jax','list']]
`, head, head))
	h.assign("T-1", "worker-1")
	h.ran("dispatcher", filepath.Join(h.agentHome("dispatcher"), "repo"), "jax", "list")
	for _, e := range h.events() {
		if e.Op == "run" && strings.Join(e.Argv, " ") == "jax list" && !strings.Contains(e.Output, "T-1 status=done owner=worker-1") {
			t.Fatal("dispatcher read uncommitted completion", e)
		}
	}
	h.want("1", "SELECT count(*) FROM outbox WHERE agent='dispatcher' AND text=? AND ticket='T-1' AND needs_worktree IS NULL AND delivered_at IS NOT NULL", "T-1 done at "+head+" (17); review it")
	h.run(h.worktree("T-1", 1), 0, "req", "done", "T-1", "--claim", "1", "--sha", head, "--ref", "17")
	h.want("1", "SELECT count(*) FROM outbox WHERE agent='dispatcher' AND text LIKE 'T-1 done at %'")
}
