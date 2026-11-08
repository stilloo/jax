package drills

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestDrill3NeedsUserRoundTrip(t *testing.T) {
	h := staffedHarness(t)
	head := h.git(h.repo, "rev-parse", "HEAD")
	answer := "Choose blue."
	h.scenario(fmt.Sprintf(`[[agent.worker-1.step]]
on='T-1 assigned'
cd='{worktree T-1 1}'
run=[['jax','req','start','T-1','--claim','1'],['jax','req','needs-user','T-1','--claim','1','Which color?','--option','Blue','--option','Green']]
[[agent.worker-1.step]]
on='answered for T-1: %s'
cd='{worktree T-1 1}'
run=[['jax','req','start','T-1','--claim','1'],['jax','req','done','T-1','--claim','1','--sha','%s','--ref','17']]
`, answer, head))
	h.assign("T-1", "worker-1")
	h.want("needs_user", "SELECT status FROM ticket WHERE id='T-1'")
	n := h.digest()
	if len(n.Items) != 1 || n.Items[0].Kind != "question" || n.Items[0].Ticket != "T-1" || !strings.Contains(n.Items[0].Body, "Which color?\n1. Blue\n2. Green") {
		t.Fatalf("question missing from needs-you: %+v", n.Items)
	}
	id := n.Items[0].ID
	h.pr(17, "T-1", 1)
	h.now = h.now.Add(10 * time.Minute)
	h.run(h.repo, 0, "answer", id, answer, "--why", "Keep the existing palette")
	h.want("done/17/claude", "SELECT status||'/'||done_pr||'/'||done_family FROM ticket WHERE id='T-1'")
	h.want("1", "SELECT count(*) FROM item WHERE id=? AND state='answered' AND answer=? AND answered_by='human/terminal'", id, answer)
	h.want("1", "SELECT count(*) FROM taste WHERE item=? AND fork='Which color?' AND pick=? AND why='Keep the existing palette'", id, answer)
	text := h.value("SELECT text FROM outbox WHERE agent='worker-1' AND text LIKE '%answered for T-1:%' AND delivered_at IS NOT NULL")
	if !strings.Contains(text, answer) {
		t.Fatalf("answer doorbell=%s", text)
	}
	answerID := h.value("SELECT id FROM log WHERE kind='request' AND command='answer' AND actor='human/terminal'")
	resumeID := h.value("SELECT id FROM log WHERE kind='request' AND command='req done' AND actor='worker-1' AND result='applied'")
	h.want("0", "SELECT count(*) FROM log WHERE actor LIKE 'human/%' AND id>? AND id<?", answerID, resumeID)
	h.want("1", "SELECT count(*) FROM log WHERE kind='request' AND command='req start' AND actor='worker-1' AND result='applied' AND id>? AND id<?", answerID, resumeID)
	h.ran("worker-1", h.worktree("T-1", 1), "jax", "req", "done", "T-1", "--claim", "1", "--sha", head, "--ref", "17")
	bell, resumed := -1, -1
	for i, event := range h.events() {
		if event.Op == "doorbell" && strings.Contains(event.Text, "answered for T-1: "+answer) {
			bell = i
		}
		if event.Op == "run" && strings.Join(event.Argv, " ") == "jax req done T-1 --claim 1 --sha "+head+" --ref 17" {
			resumed = i
		}
	}
	if bell < 0 || resumed <= bell {
		t.Fatalf("resume was not triggered by the answer doorbell: bell=%d done=%d", bell, resumed)
	}
	if n := h.digest(); len(n.Items) != 0 {
		t.Fatalf("answered question still listed: %+v", n.Items)
	}
}
