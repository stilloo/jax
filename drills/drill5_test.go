package drills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDrill5SpecAmendment(t *testing.T) {
	h := staffedHarness(t)
	h.scenario(startWorkers)
	h.assign("T-1", "worker-1")
	h.assign("T-2", "worker-2")
	head := h.done("T-1", 1, 17)
	if out := h.review(1, 1, head, "", 0); out != "accepted" {
		t.Fatalf("initial review=%s", out)
	}
	h.ready(17, head)
	patch := h.write(filepath.Join(h.root, "amendment.patch"), "--- a/spec.md\n+++ b/spec.md\n@@ -1,2 +1,2 @@\n-[S-1] First requirement\n+[S-1] Amended first requirement\n [S-2] Second requirement\n")
	owner := h.worktree("T-1", 1)
	proposal := h.run(owner, 0, "spec", "propose", "--patch", patch, "--tickets", "T-1", "Amend the first requirement")
	h.want("worker-1", "SELECT created_by FROM item WHERE id=? AND kind='proposal'", proposal)
	h.run(h.repo, 0, "spec", "accept", proposal)
	h.want("2", "SELECT MAX(version) FROM spec")
	h.want("[\"T-1\"]", "SELECT affects FROM spec WHERE version=2")
	if out := h.run(owner, 0, "whoami"); !strings.Contains(out, "T-1 claim=1 status=assigned") || !strings.Contains(out, "stale=true by=v2") {
		t.Fatalf("affected owner not stale: %s", out)
	}
	if out := h.run(h.worktree("T-2", 1), 0, "whoami"); !strings.Contains(out, "T-2 claim=1 status=in_progress") || !strings.Contains(out, "stale=false by=v0") {
		t.Fatalf("unlisted owner became stale: %s", out)
	}
	for _, args := range [][]string{
		{"req", "start", "T-1", "--claim", "1"},
		{"req", "done", "T-1", "--claim", "1", "--sha", head, "--pr", "17"},
	} {
		if out := h.run(owner, 3, args...); out != "rejected:ticket is stale" {
			t.Fatalf("request ignored unread amendment: %s", out)
		}
	}
	h.run(owner, 0, "req", "reread", "T-1", "--claim", "1", "--version", "2")
	h.run(owner, 0, "req", "start", "T-1", "--claim", "1")
	h.run(owner, 0, "req", "done", "T-1", "--claim", "1", "--sha", head, "--pr", "17")
	h.want("2", "SELECT done_spec_version FROM ticket WHERE id='T-1'")
	out := h.run(h.repo, 3, "ready", "17")
	if strings.Count(out, "FAIL ") != 1 || !strings.Contains(out, "FAIL 4 review accepted: review spec is obsolete") {
		t.Fatalf("old review did not fail check 4 alone: %s", out)
	}
	h.want("1", "SELECT count(*) FROM review_round WHERE ticket='T-1' AND round=1 AND spec_version=1 AND verdict='accepted'")
	if out := h.review(2, 2, head, "", 0); out != "accepted" {
		t.Fatalf("new-version review=%s", out)
	}
	h.ready(17, head)
	h.merge(17)
	h.pass()
	h.want("merged", "SELECT status FROM ticket WHERE id='T-1'")
	h.want("1", "SELECT pr_merged_seen FROM assignment WHERE ticket='T-1' AND claim=1")
	h.want("0", "SELECT count(*) FROM log WHERE kind='violation' AND result='merged_ungated'")
	if _, err := os.Stat(owner); !os.IsNotExist(err) {
		t.Fatalf("merged worktree retained: %v", err)
	}
}
