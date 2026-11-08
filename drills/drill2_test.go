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
	if out := h.run(firstTree, 3, "req", "done", "T-1", "--claim", "1", "--sha", first, "--ref", "17"); out != "rejected:not allowed for worker-1" {
		t.Fatalf("replaced owner request=%s", out)
	}
	h.write(filepath.Join(firstTree, "late.txt"), "late old-claim push\n")
	h.git(firstTree, "add", "late.txt")
	late := h.commit(firstTree, "Late replaced owner push")
	h.git(firstTree, "push", "-q", "origin", "HEAD")
	if late == first || h.git(secondTree, "rev-parse", "HEAD") != first {
		t.Fatal("new claim did not stay at the first pushed head")
	}
	h.git(h.repo, "worktree", "remove", secondTree)
	if _, err := os.Stat(secondTree); !os.IsNotExist(err) {
		t.Fatalf("worktree was not removed: %v", err)
	}
	h.pass()
	if got := h.git(secondTree, "rev-parse", "HEAD"); got != first {
		t.Fatalf("repaired head=%s want recorded base %s", got, first)
	}
	h.want(first, "SELECT base_sha FROM assignment WHERE ticket='T-1' AND claim=2")
	if data, err := os.ReadFile(filepath.Join(secondTree, "first.txt")); err != nil || string(data) != "first push\n" {
		t.Fatalf("new claim lost first push: %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(secondTree, "late.txt")); !os.IsNotExist(err) {
		t.Fatalf("late push leaked into new worktree: %v", err)
	}
	h.want("in_progress/worker-2/2", "SELECT status||'/'||owner||'/'||claim FROM ticket WHERE id='T-1'")
	h.done("T-1", 2, 18)
	if out := h.run(h.repo, 3, "ready", "17"); !strings.HasPrefix(out, "FAIL 1 claim and ref current:") {
		t.Fatalf("old PR passed claim check: %s", out)
	}
	out := h.run(h.repo, 3, "ready", "T-1")
	if !strings.HasPrefix(out, "PASS 1 claim and ref current:") || !strings.Contains(out, "PASS 2 head current:") {
		t.Fatalf("current ref not selected: %s", out)
	}
	h.want("1", "SELECT count(*) FROM log WHERE kind='gate' AND ticket='T-1' AND claim=2 AND json_extract(detail,'$.ref')='18'")
	h.want("18", "SELECT done_pr FROM ticket WHERE id='T-1'")
	h.pass()
	h.want("1", "SELECT count(*) FROM agent WHERE name='worker-1' AND stop_for IS NULL")
	h.want("1", "SELECT count(*) FROM log WHERE kind='stop' AND result='applied' AND actor='worker-1' AND json_extract(detail,'$.for')='T-1/c1:lost' AND json_extract(detail,'$.stopped')=0")
	h.want("1", "SELECT count(*) FROM log WHERE kind='request' AND actor='worker-1' AND command='req done' AND claim=1 AND result LIKE 'rejected:%'")

	// Finish the other assignment so worker-1 can own a new claim of T-1.
	h.run(h.worktree("T-2", 1), 0, "req", "start", "T-2", "--claim", "1")
	h.done("T-2", 1, 19)
	h.assign("T-1", "worker-1")
	thirdTree := h.worktree("T-1", 3)
	h.run(thirdTree, 0, "req", "start", "T-1", "--claim", "3")
	h.want("in_progress/worker-1/3", "SELECT status||'/'||owner||'/'||claim FROM ticket WHERE id='T-1'")
	ticketQuery := "SELECT * FROM ticket WHERE id='T-1'"
	assignmentQuery := "SELECT * FROM assignment WHERE ticket='T-1' ORDER BY claim"
	ticketBefore, assignmentsBefore := h.snapshot(ticketQuery), h.snapshot(assignmentQuery)
	if out := h.run(firstTree, 3, "req", "done", "T-1", "--claim", "1", "--sha", late, "--ref", "17"); out != "rejected:not allowed for worker-1" {
		t.Fatalf("same owner stale claim=%s", out)
	}
	if got := h.snapshot(ticketQuery); got != ticketBefore {
		t.Fatalf("stale claim changed ticket: before=%s after=%s", ticketBefore, got)
	}
	if got := h.snapshot(assignmentQuery); got != assignmentsBefore {
		t.Fatalf("stale claim changed assignments: before=%s after=%s", assignmentsBefore, got)
	}
	h.done("T-1", 3, 20)
	h.want("done/worker-1/3/20/claude", "SELECT status||'/'||owner||'/'||claim||'/'||done_pr||'/'||done_family FROM ticket WHERE id='T-1'")
	h.want("20", "SELECT pr FROM assignment WHERE ticket='T-1' AND claim=3")
	h.want("2", "SELECT count(*) FROM log WHERE kind='request' AND actor='worker-1' AND command='req done' AND claim=1 AND result LIKE 'rejected:%'")
}
