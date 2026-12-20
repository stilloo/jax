package core

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stilloo/jax/internal/store"
)

var poolHuman = Actor{"human", "human"}
var poolScheduler = Actor{"planner", "scheduler"}

func poolFixture(t *testing.T) Factory {
	t.Helper()
	f := schedulerFixture(t)
	f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "worker-3", Role: "worker", CLI: []string{"scripted-agent"}, Pool: true})
	for i := range f.Config.Agents {
		if f.Config.Agents[i].Name == "worker-2" {
			f.Config.Agents[i].Pool = true
		}
	}
	runBookkeep(t, f, f.EnsureAgents)
	control(t, f, poolHuman, "up", "", "")
	return f
}

func poolControl(t *testing.T, f Factory, actor Actor, command, name, want string) store.Result {
	t.Helper()
	r := control(t, f, actor, command, name, "")
	if r.Result != want {
		t.Fatalf("%s %s as %s: %+v; want %s", command, name, actor.Name, r, want)
	}
	return r
}

func TestPoolConfig(t *testing.T) {
	t.Setenv("JAX_HOME", t.TempDir())
	for _, role := range []string{"worker", "dispatcher", "reviewer", "architect", "scheduler"} {
		text := fmt.Sprintf("[[agent]]\nname='test'\nrole='%s'\npool=true\n", role)
		writeFile(t, filepath.Join(os.Getenv("JAX_HOME"), "config.toml"), []byte(text))
		c, err := LoadConfig()
		if role == "worker" {
			if err != nil || !c.Agents[0].Pool {
				t.Fatalf("config=%+v err=%v", c, err)
			}
		} else if err == nil || err.Error() != "pool is for workers only: test" {
			t.Fatalf("role=%s err=%v", role, err)
		}
	}
	writeFile(t, filepath.Join(os.Getenv("JAX_HOME"), "config.toml"), []byte("[[agent]]\nname='pool'\nrole='scheduler'\n"))
	if _, err := LoadConfig(); err != nil {
		t.Fatal(err)
	}
	f := schedulerFixture(t)
	_, before := configBlock(f.Config.Agents[0])
	f.Config.Agents[0].Pool = true
	_, after := configBlock(f.Config.Agents[0])
	if before != after {
		t.Fatal("pool changed config hash")
	}
	if err := f.passConfigs(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='org_change'")
	// No pool configuration must require no store reads.
	f.Config.Agents[0].Pool = false
	if workers, err := f.poolWorkers(nil); err != nil || len(workers) != 0 {
		t.Fatalf("workers=%v err=%v", workers, err)
	}
}

func TestPoolPermissions(t *testing.T) {
	f := schedulerFixture(t)
	for _, mode := range []string{"agent", "pass"} {
		reviewExec(t, f, "UPDATE kv SET value=? WHERE key='schedule_mode'", mode)
		for _, actor := range []Actor{poolScheduler, {"other", "scheduler"}, poolHuman, {"dispatcher", "dispatcher"}, {"worker-1", "worker"}} {
			for _, pool := range []bool{false, true} {
				for _, command := range []string{"start", "stop"} {
					ok, violation, err := f.Allowed(f.Store.DB, actor, command, PermissionArgs{Pool: pool})
					want := actor.Role == "human" || actor == poolScheduler && mode == "agent" && pool
					if err != nil || ok != want || violation != (actor.Role == "human") {
						t.Fatalf("%s %v mode=%s pool=%t: %t %t %v", command, actor, mode, pool, ok, violation, err)
					}
				}
			}
		}
	}
}

func TestUpAppliesPoolRule(t *testing.T) {
	for _, status := range []string{"assigned", "in_progress", "done", "merged", "cancelled", "open"} {
		t.Run(status, func(t *testing.T) {
			f := poolFixture(t)
			poolControl(t, f, poolHuman, "start", "worker-2", "applied")
			assignTicket(t, f, "T-1", "worker-2")
			reviewExec(t, f, "UPDATE ticket SET status=? WHERE id='T-1'", status)
			reviewExec(t, f, "INSERT INTO kv(key,value) VALUES('stopped_by:worker-2','scheduler')")
			control(t, f, poolHuman, "up", "", "")
			wantState(t, f, "running", "SELECT desired FROM agent WHERE name='worker-1'")
			wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='worker-3'")
			wantState(t, f, "pool", "SELECT value FROM kv WHERE key='stopped_by:worker-3'")
			if slices.Contains([]string{"open", "merged", "cancelled"}, status) {
				wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='worker-2'")
				wantState(t, f, "pool", "SELECT value FROM kv WHERE key='stopped_by:worker-2'")
			} else {
				wantState(t, f, "running", "SELECT desired FROM agent WHERE name='worker-2'")
				wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='stopped_by:worker-2'")
			}
		})
	}
	t.Run("idle handle and human stop", func(t *testing.T) {
		f := poolFixture(t)
		poolControl(t, f, poolScheduler, "start", "worker-3", "applied")
		agentsPass(t, f)
		handle := specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name='worker-3'")
		before := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE actor='worker-3' AND kind='stop'")
		control(t, f, poolHuman, "up", "", "")
		wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='worker-3'")
		wantState(t, f, "1", "SELECT count(*) FROM log WHERE actor='worker-3' AND kind='stop' AND result='applied'")
		if before != "0" {
			t.Fatal("worker already stopped")
		}
		runtimeLog, err := os.ReadFile(filepath.Join(os.Getenv("JAX_FAKE_DIR"), "log.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(runtimeLog), `"op":"stop","name":"`+handle+`"`) != 1 {
			t.Fatalf("worker stop calls: %s", runtimeLog)
		}
		wantState(t, f, "0", "SELECT count(*) FROM agent WHERE name='worker-3' AND handle IS NOT NULL")
		poolControl(t, f, poolHuman, "stop", "worker-3", "applied")
		control(t, f, poolHuman, "up", "", "")
		wantState(t, f, "human", "SELECT value FROM kv WHERE key='stopped_by:worker-3'")
		wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='worker-3'")
	})
	t.Run("pass mode clears markers", func(t *testing.T) {
		f := poolFixture(t)
		f.Config.Agents = slices.DeleteFunc(f.Config.Agents, func(a AgentConfig) bool { return a.Role == "scheduler" })
		control(t, f, poolHuman, "up", "", "")
		wantState(t, f, "5", "SELECT count(*) FROM agent WHERE desired='running'")
		wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'stopped_by:%'")
	})
}

func TestPoolStoppedWorkerNotRespawned(t *testing.T) {
	f := poolFixture(t)
	for i := 0; i < 3; i++ {
		agentsPass(t, f)
	}
	wantState(t, f, "stopped:", "SELECT desired||':'||COALESCE(handle,'') FROM agent WHERE name='worker-3'")
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE actor='worker-3' AND kind='spawn'")
	wantState(t, f, "1", "SELECT count(*) FROM agent WHERE name='worker-1' AND handle IS NOT NULL")
	wantState(t, f, "1", "SELECT count(*) FROM agent WHERE name='planner' AND handle IS NOT NULL")
	runtimeLog, err := os.ReadFile(filepath.Join(os.Getenv("JAX_FAKE_DIR"), "log.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(runtimeLog), "-worker-3-") {
		t.Fatalf("stopped worker runtime call: %s", runtimeLog)
	}
}

func TestSchedulerStartsAndStopsPool(t *testing.T) {
	f := poolFixture(t)
	poolControl(t, f, poolScheduler, "start", "worker-3", "applied")
	wantState(t, f, "running", "SELECT desired FROM agent WHERE name='worker-3'")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='stopped_by:worker-3'")
	agentsPass(t, f)
	r := poolControl(t, f, poolScheduler, "stop", "worker-3", "applied")
	if !slices.ContainsFunc(r.Effects, func(e store.Effect) bool { return e.Kind == "runtime-stop" && e.Agent == "worker-3" }) {
		t.Fatal(r.Effects)
	}
	wantState(t, f, "scheduler", "SELECT value FROM kv WHERE key='stopped_by:worker-3'")
	for _, command := range []string{"start", "stop"} {
		poolControl(t, f, poolScheduler, command, "worker-1", "rejected:not allowed for planner")
		poolControl(t, f, poolScheduler, command, "timer", "rejected:not allowed for planner")
	}
	poolControl(t, f, poolScheduler, "start", "worker-2", "applied")
	assignTicket(t, f, "T-1", "worker-2")
	before := specValue(t, f.Store.DB, "SELECT json_group_array(json_array(name,desired,handle,last_state)) FROM agent")
	kv := specValue(t, f.Store.DB, "SELECT json_group_array(json_array(key,value)) FROM kv")
	poolControl(t, f, poolScheduler, "stop", "worker-2", "rejected:worker-2 owns T-1; reassign it first")
	wantState(t, f, before, "SELECT json_group_array(json_array(name,desired,handle,last_state)) FROM agent")
	wantState(t, f, kv, "SELECT json_group_array(json_array(key,value)) FROM kv")
	poolControl(t, f, poolHuman, "stop", "worker-2", "applied")
	wantState(t, f, "human", "SELECT value FROM kv WHERE key='stopped_by:worker-2'")
	poolControl(t, f, poolHuman, "stop", "worker-3", "applied")
	for _, command := range []string{"start", "stop"} {
		poolControl(t, f, poolScheduler, command, "worker-3", "rejected:worker-3 was stopped by the human; only the human starts it")
	}
	poolControl(t, f, poolHuman, "start", "worker-3", "applied")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='stopped_by:worker-3'")
	reviewExec(t, f, "UPDATE kv SET value='pass' WHERE key='schedule_mode'")
	poolControl(t, f, poolScheduler, "start", "worker-3", "rejected:not allowed for planner")
}

func TestStartablePoolWorkers(t *testing.T) {
	for _, name := range []string{"pool", "scheduler", "running", "dead after spawn", "dead before spawn", "live ticket", "stop for", "pending applied role", "pending configured role", "human", "missing", "old scheduler name", "not pool", "excluded owner", "exited without handle"} {
		t.Run(name, func(t *testing.T) {
			f := poolFixture(t)
			exclude := ""
			want := true
			switch name {
			case "scheduler":
				reviewExec(t, f, "UPDATE kv SET value='scheduler' WHERE key='stopped_by:worker-3'")
			case "running":
				reviewExec(t, f, "UPDATE agent SET desired='running' WHERE name='worker-3'")
				want = false
			case "dead after spawn":
				agentLog(t, f, "worker-3", "dead", "applied", "", "{}")
				want = false
			case "dead before spawn":
				agentLog(t, f, "worker-3", "dead", "applied", "", "{}")
				reviewExec(t, f, "UPDATE agent SET spawned_at='2026-11-05T00:00:01Z' WHERE name='worker-3'")
			case "live ticket":
				reviewExec(t, f, "UPDATE ticket SET owner='worker-3',status='done' WHERE id='T-1'")
				want = false
			case "stop for":
				reviewExec(t, f, "UPDATE agent SET stop_for='T-1' WHERE name='worker-3'")
				want = false
			case "pending applied role":
				reviewExec(t, f, `INSERT INTO kv(key,value) VALUES('agent_config:worker-3','{"name":"worker-3","role":"reviewer"}')`)
				want = false
			case "pending configured role":
				raw, _ := configBlock(f.Config.Agents[len(f.Config.Agents)-1])
				reviewExec(t, f, "INSERT INTO kv(key,value) VALUES('agent_config:worker-3',?)", raw)
				f.Config.Agents[len(f.Config.Agents)-1].Role = "reviewer"
				want = false
			case "human":
				reviewExec(t, f, "UPDATE kv SET value='human' WHERE key='stopped_by:worker-3'")
				want = false
			case "missing":
				reviewExec(t, f, "DELETE FROM kv WHERE key='stopped_by:worker-3'")
				want = false
			case "old scheduler name":
				reviewExec(t, f, "UPDATE kv SET value='planner' WHERE key='stopped_by:worker-3'")
				want = false
			case "not pool":
				f.Config.Agents[len(f.Config.Agents)-1].Pool = false
				want = false
			case "excluded owner":
				exclude = "worker-3"
				want = false
			case "exited without handle":
				reviewExec(t, f, "UPDATE agent SET last_state='exited',handle=NULL WHERE name='worker-3'")
			}
			got, err := f.startablePoolWorkers(f.Store.DB, exclude)
			if err != nil || slices.Contains(got, "worker-3") != want || !slices.Contains(got, "worker-2") {
				t.Fatalf("workers=%v want worker-3=%t err=%v", got, want, err)
			}
		})
	}
}

func TestPoolWaitingClock(t *testing.T) {
	for _, marker := range []string{"pool", "human", "missing"} {
		t.Run(marker, func(t *testing.T) {
			f := poolFixture(t)
			assignTicket(t, f, "T-1", "worker-1")
			if marker == "missing" {
				reviewExec(t, f, "DELETE FROM kv WHERE key LIKE 'stopped_by:%'")
			} else {
				reviewExec(t, f, "UPDATE kv SET value=? WHERE key LIKE 'stopped_by:%'", marker)
			}
			schedulerPass(t, f)
			if marker != "pool" {
				wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'sched_waiting_since:%'")
				wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE text LIKE 'waiting:%'")
				return
			}
			wantState(t, f, "1", "SELECT count(*) FROM kv WHERE key='sched_waiting_since:T-2'")
			wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text='waiting: T-2; run jax whoami'")
			schedulerAt(t, 299)
			schedulerPass(t, f)
			wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='sched_rung:T-2'")
			schedulerAt(t, 300)
			schedulerPass(t, f)
			schedulerPass(t, f)
			wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text='T-2 has waited 5m; worker-2 can be started from the pool; it will be assigned at 10m'")
		})
	}
}

func TestPoolFallbackStartsWorker(t *testing.T) {
	for _, setup := range []string{"one ticket", "two tickets", "available worker", "mixed workers"} {
		t.Run(setup, func(t *testing.T) {
			f := poolFixture(t)
			if setup == "one ticket" {
				assignTicket(t, f, "T-1", "worker-1")
			}
			if setup == "available worker" {
				reviewExec(t, f, "UPDATE ticket SET status='cancelled' WHERE id='T-2'")
			}
			if setup == "two tickets" {
				poolControl(t, f, poolHuman, "stop", "worker-1", "applied")
			}
			schedulerPass(t, f)
			schedulerAt(t, 599)
			schedulerPass(t, f)
			wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='worker-2'")
			schedulerAt(t, 600)
			schedulerPass(t, f)
			wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='scheduler'")
			switch setup {
			case "one ticket":
				wantState(t, f, "worker-2:1", "SELECT owner||':'||claim FROM ticket WHERE id='T-2'")
				wantState(t, f, "assigned T-2 to worker-2 (started from the pool): waited 10m", "SELECT body FROM item WHERE kind='scheduler'")
				wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='worker-3'")
			case "two tickets":
				wantState(t, f, "2", "SELECT count(*) FROM assignment WHERE owner IN ('worker-2','worker-3')")
				body := specValue(t, f.Store.DB, "SELECT body FROM item WHERE kind='scheduler'")
				for _, text := range []string{"assigned T-1 to worker-2 (started from the pool): waited 10m", "assigned T-2 to worker-3 (started from the pool): waited 10m"} {
					if !strings.Contains(body, text) {
						t.Fatal(body)
					}
				}
			case "available worker":
				wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='worker-2'")
				wantState(t, f, "worker-1", "SELECT owner FROM ticket WHERE id='T-1'")
			case "mixed workers":
				body := specValue(t, f.Store.DB, "SELECT body FROM item WHERE kind='scheduler'")
				for _, text := range []string{"assigned T-1 to worker-1: waited 10m", "assigned T-2 to worker-2 (started from the pool): waited 10m"} {
					if !strings.Contains(body, text) {
						t.Fatal(body)
					}
				}
			}
			wantState(t, f, "0", "SELECT count(*) FROM kv JOIN agent ON key='stopped_by:'||name WHERE desired='running'")
		})
	}
}

func TestPoolFallbackSchedulerNotLive(t *testing.T) {
	for _, cause := range []string{"stopped", "removed after stop"} {
		t.Run(cause, func(t *testing.T) {
			f := poolFixture(t)
			assignTicket(t, f, "T-1", "worker-1")
			if cause == "removed after stop" {
				poolControl(t, f, poolScheduler, "stop", "worker-2", "applied")
				f.Config.Agents = slices.DeleteFunc(f.Config.Agents, func(a AgentConfig) bool { return a.Role == "scheduler" })
			} else {
				reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='planner'")
			}
			schedulerPass(t, f)
			wantState(t, f, "assigned T-2 to worker-2 (started from the pool): scheduler not live", "SELECT body FROM item WHERE kind='scheduler'")
		})
	}
}

func TestPoolNeverStartsHumanStopped(t *testing.T) {
	f := poolFixture(t)
	assignTicket(t, f, "T-1", "worker-1")
	for _, worker := range []string{"worker-2", "worker-3"} {
		poolControl(t, f, poolHuman, "stop", worker, "applied")
	}
	for _, second := range []int{0, 600, 1200} {
		schedulerAt(t, second)
		schedulerPass(t, f)
	}
	reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='planner'")
	schedulerPass(t, f)
	wantState(t, f, "open:0", "SELECT status||':'||claim FROM ticket WHERE id='T-2'")
	wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='scheduler'")
	wantState(t, f, "2", "SELECT count(*) FROM agent WHERE name IN ('worker-2','worker-3') AND desired='stopped'")
}

func TestPoolToggleKeepsHumanStop(t *testing.T) {
	f := poolFixture(t)
	assignTicket(t, f, "T-1", "worker-1")
	for i := range f.Config.Agents {
		if f.Config.Agents[i].Name == "worker-2" {
			f.Config.Agents[i].Pool = false
		}
	}
	poolControl(t, f, poolHuman, "stop", "worker-2", "applied")
	for i := range f.Config.Agents {
		if f.Config.Agents[i].Name == "worker-2" {
			f.Config.Agents[i].Pool = true
		}
	}
	poolControl(t, f, poolHuman, "stop", "worker-3", "applied")
	schedulerPass(t, f)
	schedulerAt(t, 600)
	schedulerPass(t, f)
	reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='planner'")
	schedulerPass(t, f)
	wantState(t, f, "human", "SELECT value FROM kv WHERE key='stopped_by:worker-2'")
	wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='worker-2'")
	wantState(t, f, "open:0", "SELECT status||':'||claim FROM ticket WHERE id='T-2'")
}

func TestPoolStartRollsBackWithAssign(t *testing.T) {
	f := poolFixture(t)
	assignTicket(t, f, "T-1", "worker-1")
	reviewExec(t, f, "INSERT INTO kv(key,value) VALUES('branch:X-1/c1','jax/T-2-c1')")
	schedulerPass(t, f)
	schedulerAt(t, 600)
	schedulerPass(t, f)
	wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='worker-2'")
	wantState(t, f, "pool", "SELECT value FROM kv WHERE key='stopped_by:worker-2'")
	wantState(t, f, "open:0", "SELECT status||':'||claim FROM ticket WHERE id='T-2'")
	wantState(t, f, "0", "SELECT count(*) FROM assignment WHERE ticket='T-2'")
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE actor='pass' AND command='assign' AND ticket='T-2' AND result='rejected:branch jax/T-2-c1 is already recorded for claim X-1/c1'")
	wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='scheduler'")
}

func TestPoolNoStartWhileDown(t *testing.T) {
	f := poolFixture(t)
	assignTicket(t, f, "T-1", "worker-1")
	schedulerPass(t, f)
	control(t, f, poolHuman, "down", "", "")
	before := specValue(t, f.Store.DB, "SELECT json_group_array(json_array(key,value)) FROM kv WHERE key LIKE 'stopped_by:%'")
	for _, second := range []int{600, 1200} {
		schedulerAt(t, second)
		schedulerPass(t, f)
	}
	wantState(t, f, before, "SELECT json_group_array(json_array(key,value)) FROM kv WHERE key LIKE 'stopped_by:%'")
	wantState(t, f, "0", "SELECT count(*) FROM agent WHERE desired='running'")
	wantState(t, f, "0", "SELECT count(*) FROM assignment WHERE ticket='T-2'")
	wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='scheduler'")
}

func TestPoolIgnoredInPassMode(t *testing.T) {
	f := poolFixture(t)
	f.Config.Agents = slices.DeleteFunc(f.Config.Agents, func(a AgentConfig) bool { return a.Role == "scheduler" })
	control(t, f, poolHuman, "up", "", "")
	poolControl(t, f, poolHuman, "stop", "worker-3", "applied")
	for _, second := range []int{0, 600, 1200} {
		schedulerAt(t, second)
		schedulerPass(t, f)
	}
	wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='worker-3'")
	wantState(t, f, "human", "SELECT value FROM kv WHERE key='stopped_by:worker-3'")
	wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='scheduler'")
}

func TestDeadOwnerStartsPoolWorker(t *testing.T) {
	for _, replacement := range []string{"pool", "human", "self only"} {
		t.Run(replacement, func(t *testing.T) {
			f := poolFixture(t)
			assignTicket(t, f, "T-1", "worker-1")
			poolControl(t, f, poolHuman, "stop", "worker-1", "applied")
			poolControl(t, f, poolHuman, "stop", "worker-2", "applied")
			reviewExec(t, f, "UPDATE ticket SET status='cancelled' WHERE id='T-2'")
			if replacement == "human" {
				poolControl(t, f, poolHuman, "stop", "worker-3", "applied")
			}
			if replacement == "self only" {
				poolControl(t, f, poolHuman, "stop", "worker-3", "applied")
				f.Config.Agents[0].Pool = true
				reviewExec(t, f, "UPDATE kv SET value='pool' WHERE key='stopped_by:worker-1'")
			}
			schedulerPass(t, f)
			schedulerAt(t, 600)
			schedulerPass(t, f)
			if replacement == "pool" {
				wantState(t, f, "worker-3:2", "SELECT owner||':'||claim FROM ticket WHERE id='T-1'")
				wantState(t, f, "assigned T-1 to worker-3 (started from the pool): owner worker-1 dead or stopped for 10m", "SELECT body FROM item WHERE kind='scheduler'")
				wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE text LIKE '%no worker is free%'")
				wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key IN ('sched_owner_since:T-1','sched_dispatch_rung:T-1')")
			} else {
				wantState(t, f, "worker-1:1", "SELECT owner||':'||claim FROM ticket WHERE id='T-1'")
				wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='dispatcher' AND text LIKE '%no worker is free%'")
			}
		})
	}
}

func TestStoreWithoutPoolUnchanged(t *testing.T) {
	f := schedulerFixture(t)
	control(t, f, poolHuman, "up", "", "")
	poolControl(t, f, poolHuman, "stop", "worker-2", "applied")
	wantState(t, f, "human", "SELECT value FROM kv WHERE key='stopped_by:worker-2'")
	poolControl(t, f, poolHuman, "start", "worker-2", "applied")
	schedulerPass(t, f)
	schedulerAt(t, 600)
	schedulerPass(t, f)
	poolControl(t, f, poolHuman, "stop", "worker-1", "applied")
	schedulerPass(t, f)
	schedulerAt(t, 1200)
	schedulerPass(t, f)
	wantState(t, f, "human", "SELECT value FROM kv WHERE key='stopped_by:worker-1'")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'stopped_by:%' AND value<>'human'")
	var out bytes.Buffer
	if err := f.scheduleBriefing(poolScheduler, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "(pool)") || strings.Contains(out.String(), "stopped pool worker:") {
		t.Fatal(out.String())
	}
}

func TestWhoamiPool(t *testing.T) {
	f := poolFixture(t)
	assignTicket(t, f, "T-1", "worker-1")
	for _, by := range []string{"pool", "scheduler", "human", ""} {
		reviewExec(t, f, "DELETE FROM kv WHERE key LIKE 'stopped_by:%'")
		if by != "" {
			reviewExec(t, f, "INSERT INTO kv(key,value) VALUES('stopped_by:worker-3',?)", by)
		}
		var out bytes.Buffer
		if err := f.scheduleBriefing(poolScheduler, &out); err != nil {
			t.Fatal(err)
		}
		want := by
		if want == "" {
			want = "nobody recorded"
		}
		text := out.String()
		marker := "stopped pool worker: worker-3 (by " + want + ")"
		if !strings.Contains(text, marker) || strings.Index(text, marker) > strings.Index(text, "added:") {
			t.Fatal(text)
		}
		ready := "ready, no worker: T-2"
		if by == "pool" || by == "scheduler" {
			ready = "waiting: T-2"
		}
		if !strings.Contains(text, ready) {
			t.Fatal(text)
		}
	}
	poolControl(t, f, poolHuman, "start", "worker-3", "applied")
	var out bytes.Buffer
	if err := f.scheduleBriefing(poolScheduler, &out); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	if !strings.Contains(text, "available: worker-3 (pool)") || strings.Index(text, "available:") > strings.Index(text, "stopped pool worker:") {
		t.Fatal(text)
	}
}

func TestPoolStartAfterCleanExit(t *testing.T) {
	t.Run("human start", func(t *testing.T) {
		f := poolFixture(t)
		reviewExec(t, f, "UPDATE agent SET desired='stopped',handle=NULL,last_state='exited' WHERE name='worker-2'")
		poolControl(t, f, poolHuman, "start", "worker-2", "applied")
		wantState(t, f, "", "SELECT COALESCE(last_state,'') FROM agent WHERE name='worker-2'")
		schedulerAssign(t, f, poolScheduler, "T-2", "worker-2", false, 0)
	})
	t.Run("live handle preserves state", func(t *testing.T) {
		f := poolFixture(t)
		reviewExec(t, f, "UPDATE agent SET desired='stopped',handle='live',last_state='exited' WHERE name='worker-3'")
		poolControl(t, f, poolHuman, "start", "worker-3", "applied")
		wantState(t, f, "live:exited", "SELECT handle||':'||last_state FROM agent WHERE name='worker-3'")
	})
	t.Run("fallback after crash during stop", func(t *testing.T) {
		f := poolFixture(t)
		assignTicket(t, f, "T-1", "worker-1")
		poolControl(t, f, poolScheduler, "start", "worker-3", "applied")
		agentsPass(t, f)
		// Commit the stop but simulate a crash before its runtime effect runs.
		ticketWrite(t, f, "planner", "stop", func(tx *store.Tx) (string, error) { return f.Control(tx, poolScheduler, "stop", "worker-3") }, 0)
		fakeReviewerState(t, f, os.Getenv("JAX_FAKE_DIR"), "worker-3", "exited")
		agentsPass(t, f)
		wantState(t, f, "exited:", "SELECT last_state||':'||COALESCE(handle,'') FROM agent WHERE name='worker-3'")
		poolControl(t, f, poolHuman, "stop", "worker-2", "applied")
		schedulerPass(t, f)
		schedulerAt(t, 600)
		schedulerPass(t, f)
		wantState(t, f, "worker-3:1", "SELECT owner||':'||claim FROM ticket WHERE id='T-2'")
		wantState(t, f, "running:", "SELECT desired||':'||COALESCE(last_state,'') FROM agent WHERE name='worker-3'")
	})
}

// Block the first remote lookup, after candidate selection but before the
// assignment transaction, without adding timing hooks to production code.
func poolPrepareBarrier(t *testing.T) func() {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, name := range []string{"selected", "resume"} {
		if err := syscall.Mkfifo(filepath.Join(dir, name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	script := fmt.Sprintf(`#!/bin/sh
if [ "$2" = ls-remote ] && mkdir "$JAX_POOL_BARRIER/once" 2>/dev/null; then
 printf 'selected' > "$JAX_POOL_BARRIER/selected"
 read -r resume < "$JAX_POOL_BARRIER/resume"
fi
exec '%s' "$@"
`, git)
	writeFile(t, filepath.Join(dir, "git"), []byte(script))
	if err := os.Chmod(filepath.Join(dir, "git"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JAX_POOL_BARRIER", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() {
		t.Helper()
		signal := make(chan error, 1)
		go func() { _, err := os.ReadFile(filepath.Join(dir, "selected")); signal <- err }()
		select {
		case err := <-signal:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("candidate selection barrier timed out")
		}
	}
}

func TestPoolStartRaces(t *testing.T) {
	for _, race := range []string{"human stop", "scheduler assigns first", "worker becomes available", "scheduler recovers", "later queued ticket assigned"} {
		t.Run(race, func(t *testing.T) {
			f := poolFixture(t)
			poolControl(t, f, poolHuman, "stop", "worker-1", "applied")
			// Both tickets are due immediately; the fallback must move to the next
			// ticket when the scheduler claims the first while preparation is blocked.
			reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='planner'")
			if race == "later queued ticket assigned" {
				f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "worker-4", Role: "worker", CLI: []string{"scripted-agent"}, Pool: true})
				runBookkeep(t, f, f.EnsureAgents)
				poolControl(t, f, poolScheduler, "stop", "worker-4", "applied")
			}
			wait := poolPrepareBarrier(t)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- f.passAssign(ctx) }()
			wait()
			switch race {
			case "human stop":
				poolControl(t, f, poolHuman, "stop", "worker-2", "applied")
			case "scheduler assigns first":
				poolControl(t, f, poolScheduler, "start", "worker-2", "applied")
				schedulerAssign(t, f, poolScheduler, "T-1", "worker-2", false, 0)
			case "worker becomes available":
				poolControl(t, f, poolHuman, "start", "worker-1", "applied")
			case "scheduler recovers":
				poolControl(t, f, poolHuman, "start", "planner", "applied")
			case "later queued ticket assigned":
				poolControl(t, f, poolScheduler, "start", "worker-3", "applied")
				schedulerAssign(t, f, poolScheduler, "T-2", "worker-3", false, 0)
			}
			if err := os.WriteFile(filepath.Join(os.Getenv("JAX_POOL_BARRIER"), "resume"), []byte("resume\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			switch race {
			case "human stop":
				wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='worker-2'")
				wantState(t, f, "human", "SELECT value FROM kv WHERE key='stopped_by:worker-2'")
				wantState(t, f, "0", "SELECT count(*) FROM assignment WHERE owner='worker-2'")
			case "scheduler assigns first":
				wantState(t, f, "worker-2:1", "SELECT owner||':'||claim FROM ticket WHERE id='T-1'")
				wantState(t, f, "worker-3:1", "SELECT owner||':'||claim FROM ticket WHERE id='T-2'")
				wantState(t, f, "2", "SELECT count(*) FROM assignment")
			case "worker becomes available", "scheduler recovers":
				wantState(t, f, "0", "SELECT count(*) FROM assignment")
				wantState(t, f, "2", "SELECT count(*) FROM agent WHERE name IN ('worker-2','worker-3') AND desired='stopped'")
				wantState(t, f, "2", "SELECT count(*) FROM kv WHERE key IN ('stopped_by:worker-2','stopped_by:worker-3') AND value='pool'")
				wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='scheduler'")
			case "later queued ticket assigned":
				wantState(t, f, "worker-2:1", "SELECT owner||':'||claim FROM ticket WHERE id='T-1'")
				wantState(t, f, "worker-3:1", "SELECT owner||':'||claim FROM ticket WHERE id='T-2'")
				wantState(t, f, "2", "SELECT count(*) FROM assignment")
				wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='worker-4'")
				wantState(t, f, "scheduler", "SELECT value FROM kv WHERE key='stopped_by:worker-4'")
				wantState(t, f, "1", "SELECT count(*) FROM log WHERE actor='pass' AND command='assign' AND ticket='T-2' AND result='rejected:ticket is not open'")
			}
		})
	}
}

func TestStopMarkersOnlyForWorkers(t *testing.T) {
	f := schedulerFixture(t)
	poolControl(t, f, poolHuman, "stop", "dispatcher", "applied")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='stopped_by:dispatcher'")
	poolControl(t, f, poolHuman, "stop", "worker-1", "applied")
	wantState(t, f, "human", "SELECT value FROM kv WHERE key='stopped_by:worker-1'")
	poolControl(t, f, poolHuman, "start", "worker-1", "applied")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='stopped_by:worker-1'")
}

func TestPoolAssignmentRequiresAgentMode(t *testing.T) {
	f := poolFixture(t)
	poolControl(t, f, poolHuman, "stop", "worker-1", "applied")
	// Persisted pool markers cannot authorize a start after the mode changes.
	reviewExec(t, f, "UPDATE kv SET value='pass' WHERE key='schedule_mode'")
	reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='planner'")
	if err := f.passPoolAssign(context.Background(), false, "", ""); err != nil {
		t.Fatal(err)
	}
	schedulerPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM assignment")
	wantState(t, f, "2", "SELECT count(*) FROM agent WHERE name IN ('worker-2','worker-3') AND desired='stopped'")
	wantState(t, f, "2", "SELECT count(*) FROM kv WHERE key IN ('stopped_by:worker-2','stopped_by:worker-3') AND value='pool'")
}

func TestSchedulerStartRequiresFactoryUpAndStopMarker(t *testing.T) {
	for _, cause := range []string{"down with pool marker", "down without marker", "legacy stop", "foreign marker", "running without marker", "pool stop", "scheduler stop"} {
		t.Run(cause, func(t *testing.T) {
			f := poolFixture(t)
			switch cause {
			case "down with pool marker", "down without marker":
				poolControl(t, f, poolHuman, "down", "", "applied")
				poolControl(t, f, poolHuman, "start", "planner", "applied")
				if cause == "down without marker" {
					reviewExec(t, f, "DELETE FROM kv WHERE key='stopped_by:worker-3'")
				}
			case "legacy stop":
				reviewExec(t, f, "DELETE FROM kv WHERE key='stopped_by:worker-3'")
			case "foreign marker":
				reviewExec(t, f, "UPDATE kv SET value='other' WHERE key='stopped_by:worker-3'")
			case "running without marker":
				poolControl(t, f, poolHuman, "start", "worker-3", "applied")
			case "scheduler stop":
				poolControl(t, f, poolScheduler, "stop", "worker-3", "applied")
			}
			agents := specValue(t, f.Store.DB, "SELECT json_group_array(json_array(name,desired,handle,last_state,spawn_gen,stop_for)) FROM agent")
			kv := specValue(t, f.Store.DB, "SELECT json_group_array(json_array(key,value)) FROM kv")
			if cause == "running without marker" || cause == "pool stop" || cause == "scheduler stop" {
				poolControl(t, f, poolScheduler, "start", "worker-3", "applied")
				wantState(t, f, "running", "SELECT desired FROM agent WHERE name='worker-3'")
				wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='stopped_by:worker-3'")
			} else {
				poolControl(t, f, poolScheduler, "start", "worker-3", "rejected:not allowed for planner")
				wantState(t, f, agents, "SELECT json_group_array(json_array(name,desired,handle,last_state,spawn_gen,stop_for)) FROM agent")
				wantState(t, f, kv, "SELECT json_group_array(json_array(key,value)) FROM kv")
			}
		})
	}
}

func TestDeadOwnerPoolStartRollsBackWithAssign(t *testing.T) {
	f := poolFixture(t)
	assignTicket(t, f, "T-1", "worker-1")
	poolControl(t, f, poolHuman, "stop", "worker-1", "applied")
	poolControl(t, f, poolHuman, "stop", "worker-2", "applied")
	reviewExec(t, f, "UPDATE ticket SET status='cancelled' WHERE id='T-2'")
	reviewExec(t, f, "INSERT INTO kv(key,value) VALUES('branch:X-1/c1','jax/T-1-c2')")
	schedulerPass(t, f)
	schedulerAt(t, 600)
	schedulerPass(t, f)
	wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='worker-3'")
	wantState(t, f, "pool", "SELECT value FROM kv WHERE key='stopped_by:worker-3'")
	wantState(t, f, "worker-1:1", "SELECT owner||':'||claim FROM ticket WHERE id='T-1'")
	wantState(t, f, "1", "SELECT count(*) FROM assignment WHERE ticket='T-1'")
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE actor='pass' AND command='assign' AND ticket='T-1' AND result='rejected:branch jax/T-1-c2 is already recorded for claim X-1/c1'")
	wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='scheduler'")
}

func TestSchedulerCannotStopLivePoolOwner(t *testing.T) {
	for _, status := range []string{"assigned", "in_progress", "needs_user", "blocked", "done"} {
		t.Run(status, func(t *testing.T) {
			f := poolFixture(t)
			poolControl(t, f, poolScheduler, "start", "worker-2", "applied")
			assignTicket(t, f, "T-1", "worker-2")
			reviewExec(t, f, "UPDATE ticket SET status=? WHERE id='T-1'", status)
			agents := specValue(t, f.Store.DB, "SELECT json_group_array(json_array(name,desired,handle,last_state,spawn_gen,stop_for)) FROM agent")
			kv := specValue(t, f.Store.DB, "SELECT json_group_array(json_array(key,value)) FROM kv")
			poolControl(t, f, poolScheduler, "stop", "worker-2", "rejected:worker-2 owns T-1; reassign it first")
			wantState(t, f, agents, "SELECT json_group_array(json_array(name,desired,handle,last_state,spawn_gen,stop_for)) FROM agent")
			wantState(t, f, kv, "SELECT json_group_array(json_array(key,value)) FROM kv")
		})
	}
}
