package drills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDrill2ReplacedClaim(t *testing.T) {
	h := staffedHarness(t)
	h.scenario(`[[agent.worker-1.step]]
on='T-1 assigned'
cd='{worktree T-1 1}'
run=[['jax','req','start','T-1','--claim','1']]
[[agent.worker-2.step]]
on='T-1 assigned'
cd='{worktree T-1 2}'
run=[['jax','req','start','T-1','--claim','2']]
`)
	h.assign("T-1", "worker-1")
	firstTree := h.worktree("T-1", 1)
	h.write(filepath.Join(firstTree, "first.txt"), "first push\n")
	h.git(firstTree, "add", "first.txt")
	first := h.commit(firstTree, "First owner push")
	h.pr(17, "T-1", 1)
	h.assign("T-1", "worker-2")
	secondTree := h.worktree("T-1", 2)
	h.want(first, "SELECT base_sha FROM assignment WHERE ticket='T-1' AND claim=2")
	h.want("T-1/c1:lost", "SELECT stop_for FROM agent WHERE name='worker-1'")
	if out := h.run(firstTree, 3, "req", "done", "T-1", "--claim", "1", "--sha", first, "--pr", "17"); out != "rejected:not allowed for worker-1" {
		t.Fatalf("replaced owner request=%s", out)
	}
	h.write(filepath.Join(firstTree, "late.txt"), "late old-claim push\n")
	h.git(firstTree, "add", "late.txt")
	late := h.commit(firstTree, "Late replaced owner push")
	h.git(firstTree, "push", "-q", "origin", "HEAD")
	if late == first || h.git(secondTree, "rev-parse", "HEAD") != first {
		t.Fatal("new claim did not stay at the first pushed head")
	}
	if data, err := os.ReadFile(filepath.Join(secondTree, "first.txt")); err != nil || string(data) != "first push\n" {
		t.Fatalf("new claim lost first push: %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(secondTree, "late.txt")); !os.IsNotExist(err) {
		t.Fatalf("late push leaked into new worktree: %v", err)
	}
	h.want("in_progress/worker-2/2", "SELECT status||'/'||owner||'/'||claim FROM ticket WHERE id='T-1'")
	h.done("T-1", 2, 18)
	if out := h.run(h.repo, 3, "ready", "17"); !strings.HasPrefix(out, "FAIL 1 claim and PR current:") {
		t.Fatalf("old PR passed claim check: %s", out)
	}
	h.want("18", "SELECT done_pr FROM ticket WHERE id='T-1'")
	h.pass()
	h.want("1", "SELECT count(*) FROM agent WHERE name='worker-1' AND stop_for IS NULL")
	h.want("1", "SELECT count(*) FROM log WHERE kind='stop' AND result='applied' AND actor='pass' AND detail='T-1/c1:lost'")
	h.want("1", "SELECT count(*) FROM log WHERE kind='request' AND actor='worker-1' AND command='req done' AND claim=1 AND result LIKE 'rejected:%'")
}
