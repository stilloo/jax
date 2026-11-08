package drills

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestLifecycleFreshUpAssignsAndDownStopsAll(t *testing.T) {
	h := newHarness(t)
	h.scenario(startWorkers)
	h.addTickets()
	h.run(h.repo, 0, "up")
	h.want("1", "SELECT count(*) FROM agent WHERE handle IS NOT NULL")
	h.want("0", "SELECT count(*) FROM log WHERE kind='violation'")
	h.pass()
	h.want("worker-1/in_progress", "SELECT owner||'/'||status FROM ticket WHERE id='T-1'")
	h.want("worker-2/in_progress", "SELECT owner||'/'||status FROM ticket WHERE id='T-2'")
	for _, id := range []string{"T-1", "T-2"} {
		if _, err := os.Stat(filepath.Join(h.worktree(id, 1), ".git")); err != nil {
			t.Fatal(err)
		}
	}
	h.run(h.repo, 0, "down")
	h.expectedViolations = "1"
	h.want("0", "SELECT count(*) FROM agent WHERE handle IS NOT NULL OR desired<>'stopped'")
	h.want("1", "SELECT count(*) FROM log WHERE kind='violation' AND command='down'")
	data, err := os.ReadFile(filepath.Join(h.fake, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]struct{ State string }
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	if len(state) != 4 {
		t.Fatalf("spawned %d handles", len(state))
	}
	for name, agent := range state {
		if agent.State != "exited" {
			t.Errorf("%s still %s", name, agent.State)
		}
	}
}
