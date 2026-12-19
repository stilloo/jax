package drills

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func schedulerHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.extraAgents = append(h.extraAgents, "planner")
	h.editConfig(func(config string) string {
		return "schedule_wait='10m'\nmax_claims=3\n" + config + "[[agent]]\nname='planner'\nrole='scheduler'\nfamily='openai'\ncli=['scripted-scheduler']\n"
	})
	h.scenario("")
	h.run(h.repo, 0, "up")
	return h
}

func TestSchedulerFallbackDrill(t *testing.T) {
	h := schedulerHarness(t)
	h.addTickets()
	h.pass()
	h.want("agent", "SELECT value FROM kv WHERE key='schedule_mode'")
	h.want("0", "SELECT count(*) FROM assignment")
	if !h.rang("planner", "waiting: T-1, T-2; run jax whoami") {
		t.Fatal("scheduler did not learn of waiting work")
	}
	for _, seconds := range []int{299, 300, 599} {
		h.now = time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC).Add(time.Duration(seconds) * time.Second)
		h.pass()
		h.want("0", "SELECT count(*) FROM assignment")
	}
	if !h.rang("planner", "T-1 has waited 5m with worker-1 idle; it will be assigned at 10m") {
		t.Fatal("half-wait doorbell missing")
	}
	h.now = time.Date(2026, 11, 5, 0, 10, 0, 0, time.UTC)
	h.pass()
	h.want("2", "SELECT count(*) FROM assignment")
	h.want("1", "SELECT count(*) FROM item WHERE kind='scheduler'")
	for _, text := range []string{"assigned T-1 to worker-1: waited 10m", "assigned T-2 to worker-2: waited 10m"} {
		if !strings.Contains(h.value("SELECT body FROM item WHERE kind='scheduler'"), text) {
			t.Fatal("fallback item missing", text)
		}
	}
	h.want("1", "SELECT count(*) FROM item WHERE kind='scheduler' AND seen_at IS NOT NULL")
	for _, event := range h.bells("dispatcher") {
		if strings.Contains(event.Text, "new: N-1") {
			t.Fatal("dispatcher rung for scheduler item", event)
		}
	}
	out := h.run(h.agentHome("planner"), 0, "whoami")
	if !strings.Contains(out, "schedule: agent\nscheduler: planner") {
		t.Fatal(out)
	}
	if data := h.read(filepath.Join(h.home, "stores", h.key, "roles", "scheduler.md")); !strings.Contains(data, "Assign waiting work within `schedule_wait`") {
		t.Fatal(data)
	}
}

func TestSchedulerChurnDrill(t *testing.T) {
	h := schedulerHarness(t)
	h.scenario(`[[agent.planner.step]]
on='waiting:'
run=[['jax','assign','T-1','worker-1']]
[[agent.planner.step]]
on='M-'
run=[['jax','assign','T-1','worker-2'],['jax','assign','T-1','worker-2','--reassign']]
exit=[3,0]
[[agent.planner.step]]
on='M-'
run=[['jax','assign','T-1','worker-1','--reassign']]
[[agent.planner.step]]
on='M-'
run=[['jax','assign','T-1','worker-2','--reassign']]
exit=[3]
`)
	h.addTickets()
	h.pass()
	h.want("worker-1:1", "SELECT owner||':'||claim FROM ticket WHERE id='T-1'")
	h.run(h.repo, 0, "send", "planner", "move again 1")
	h.pass()
	h.want("worker-2:2", "SELECT owner||':'||claim FROM ticket WHERE id='T-1'")
	h.run(h.repo, 0, "send", "planner", "move again 2")
	h.pass()
	h.want("worker-1:3", "SELECT owner||':'||claim FROM ticket WHERE id='T-1'")
	before := h.snapshot("SELECT * FROM assignment WHERE ticket='T-1' ORDER BY claim")
	h.run(h.repo, 0, "send", "planner", "move again 3")
	for i := 0; i < 3; i++ {
		h.pass()
	}
	if after := h.snapshot("SELECT * FROM assignment WHERE ticket='T-1' ORDER BY claim"); after != before {
		t.Fatal("refused reassign changed claims")
	}
	h.want("1", "SELECT count(*) FROM item WHERE kind='scheduler' AND ticket='T-1'")
	if text := h.value("SELECT body FROM item WHERE kind='scheduler'"); !strings.Contains(text, "jax assign T-1 <worker>") {
		t.Fatal(text)
	}
	h.want("1", "SELECT count(*) FROM log WHERE actor='planner' AND command='assign' AND result='rejected:T-1 has had 3 claims without a done; the human decides'")
	h.want("1", "SELECT count(*) FROM log WHERE actor='planner' AND command='assign' AND result='rejected:T-1 is assigned; use --reassign'")
}

func TestFallbackNoticeAnsweredDuringAssignment(t *testing.T) {
	h := schedulerHarness(t)
	h.scenario(fmt.Sprintf(`[[agent.worker-1.step]]
on='T-1 assigned'
cd='%s'
run=[['jax','answer','N-1','acknowledged']]
`, h.repo))
	h.addTickets()
	h.pass()
	h.now = h.now.Add(5 * time.Minute)
	h.pass()
	h.now = h.now.Add(5 * time.Minute)
	h.pass()
	h.want("2", "SELECT count(*) FROM assignment")
	h.want("closed:acknowledged", "SELECT state||':'||answer FROM item WHERE id='N-1'")
	h.want("1", "SELECT count(*) FROM item WHERE kind='scheduler' AND state='open' AND body LIKE '%assigned T-2%'")
	out := h.run(h.repo, 0, "needs-you")
	if !strings.Contains(out, "assigned T-2") || strings.Contains(out, "assigned T-1") {
		t.Fatal(out)
	}
}
