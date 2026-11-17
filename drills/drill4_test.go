package drills

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/core"
)

func TestDrill4ForcedStall(t *testing.T) {
	for _, kind := range []string{"plateau", "recurrence"} {
		t.Run(kind, func(t *testing.T) {
			h := staffedHarness(t)
			headU := h.git(h.repo, "rev-parse", "HEAD")
			h.scenario(fmt.Sprintf(`[[agent.worker-1.step]]
on='T-2 assigned'
hook='prompt'
cd='{worktree T-2 1}'
run=[['jax','req','start','T-2','--claim','1'],['jax','req','done','T-2','--claim','1','--sha','%s','--ref','18']]
[[agent.worker-1.step]]
on='T-1 assigned'
hook='prompt'
cd='{worktree T-1 1}'
run=[['jax','req','start','T-1','--claim','1']]
`, headU))
			h.assign("T-2", "worker-1")
			h.assign("T-1", "worker-1")
			head := h.done("T-1", 1, 17)
			working, err := core.WorkingIn(h.db, "worker-1")
			if err != nil || !reflect.DeepEqual(working, []string{"T-1"}) {
				t.Fatalf("latest synchronous ticket not consumed: %v %v", working, err)
			}
			open := finding("F-1", "open") + finding("F-2", "open")
			rounds := []string{open, open, open}
			wantCounts := "2,2,2"
			if kind == "recurrence" {
				rounds = []string{finding("F-1", "fixed") + finding("F-2", "open"), finding("F-1", "open") + finding("F-2", "fixed")}
				wantCounts = "1,1"
			}
			for i, findings := range rounds {
				out := h.review(i+1, 1, head, findings, 0)
				if i == len(rounds)-1 {
					if out != "stalled" {
						t.Fatalf("last verdict=%s", out)
					}
				} else if !strings.HasPrefix(out, "continue;") {
					t.Fatalf("premature stall at round %d: %s", i+1, out)
				}
			}
			h.want(wantCounts, "SELECT group_concat(unresolved,',') FROM (SELECT unresolved FROM review_round WHERE ticket='T-1' AND claim=1 ORDER BY round)")
			h.want("blocked/17/"+head, "SELECT status||'/'||done_pr||'/'||done_head_sha FROM ticket WHERE id='T-1'")
			h.want("1", "SELECT count(*) FROM item WHERE kind='stalled' AND ticket='T-1' AND state='open'")
			h.want("1", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text='review of T-1 stalled; stop work on T-1' AND delivered_at IS NOT NULL")
			n := h.digest()
			if len(n.Items) != 1 || n.Items[0].Kind != "stalled" || n.Items[0].Ticket != "T-1" {
				t.Fatalf("stall missing from needs-you: %+v", n.Items)
			}
			if out := h.review(4, 1, head, open, 3); out != "rejected:review requires done ticket and current claim" {
				t.Fatalf("review after block=%s", out)
			}
			h.want("1", "SELECT count(*) FROM review_round WHERE verdict='stalled'")
			h.want("2", "SELECT count(*) FROM log WHERE kind='hook' AND actor='worker-1' AND result='prompt'")
			h.want(filepath.Join(h.agentHome("worker-1"), "repo"), "SELECT last_hook_cwd FROM agent WHERE name='worker-1'")
			h.want("T-1/c1:stall", "SELECT stop_for FROM agent WHERE name='worker-1'")
			h.want("1", "SELECT count(*) FROM outbox WHERE text='review of T-1 stalled; stop work on T-1' AND ticket IS NULL")

		})
	}
}
