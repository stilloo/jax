package drills

import (
	"strings"
	"testing"
)

func poolHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.extraAgents = append(h.extraAgents, "planner")
	h.editConfig(func(config string) string {
		config = strings.ReplaceAll(config, "role='worker'", "role='worker'\npool=true")
		return "schedule_wait='10m'\nmax_claims=3\n" + config + "[[agent]]\nname='planner'\nrole='scheduler'\nfamily='openai'\ncli=['scripted-scheduler']\n"
	})
	h.scenario("")
	h.addTickets()
	h.run(h.repo, 0, "up")
	return h
}

func TestPoolFallbackStartsWorkerDrill(t *testing.T) {
	h := poolHarness(t)
	h.scenario(startWorkers)
	h.want("2", "SELECT count(*) FROM agent WHERE name LIKE 'worker-%' AND desired='stopped' AND handle IS NULL")
	h.want("2", "SELECT count(*) FROM kv WHERE key LIKE 'stopped_by:worker-%' AND value='pool'")
	h.pass()
	if !h.rang("planner", "waiting: T-1, T-2; run jax whoami") {
		t.Fatal("waiting doorbell missing")
	}
	h.editConfig(func(config string) string {
		before, _, ok := strings.Cut(config, "[[agent]]\nname='planner'")
		if !ok {
			t.Fatal("scheduler config missing")
		}
		return before
	})
	h.pass()
	h.want("2", "SELECT count(*) FROM assignment")
	h.want("2", "SELECT count(*) FROM agent WHERE name LIKE 'worker-%' AND desired='running' AND handle IS NULL")
	h.want("0", "SELECT count(*) FROM kv WHERE key LIKE 'stopped_by:worker-%'")
	h.want("stopped", "SELECT desired FROM agent WHERE name='planner'")
	h.want("1", "SELECT count(*) FROM item WHERE kind='scheduler'")
	body := h.value("SELECT body FROM item WHERE kind='scheduler'")
	for _, text := range []string{"assigned T-1 to worker-1 (started from the pool): scheduler not live", "assigned T-2 to worker-2 (started from the pool): scheduler not live"} {
		if !strings.Contains(body, text) {
			t.Fatal(body)
		}
	}
	h.pass()
	h.want("2", "SELECT count(*) FROM agent WHERE name LIKE 'worker-%' AND handle IS NOT NULL")
	h.want("2", "SELECT count(*) FROM ticket WHERE status='in_progress'")
}

func TestSchedulerStartsPoolWorkerDrill(t *testing.T) {
	h := poolHarness(t)
	h.scenario(`[[agent.planner.step]]
on='waiting:'
run=[['jax','start','worker-1'],['jax','assign','T-1','worker-1']]
[[agent.planner.step]]
on='M-'
run=[['jax','stop','worker-1'],['jax','stop','worker-2']]
exit=[3,0]
`)
	h.pass()
	h.want("worker-1:1", "SELECT owner||':'||claim FROM ticket WHERE id='T-1'")
	h.want("0", "SELECT count(*) FROM agent WHERE name='worker-1' AND handle IS NOT NULL")
	h.run(h.repo, 0, "send", "planner", "settle idle workers")
	h.pass()
	h.want("1", "SELECT count(*) FROM log WHERE actor='planner' AND command='stop' AND result='rejected:worker-1 owns T-1; reassign it first'")
	h.want("scheduler", "SELECT value FROM kv WHERE key='stopped_by:worker-2'")
	h.want("worker-1:1", "SELECT owner||':'||claim FROM ticket WHERE id='T-1'")
	h.want("1", "SELECT count(*) FROM agent WHERE name='worker-1' AND handle IS NOT NULL")
}
