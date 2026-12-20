package core

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stilloo/jax/internal/store"
)

func schedulerFixture(t *testing.T) Factory {
	t.Helper()
	f, _ := fakeFreezeRuntime(t, remoteFactory(t))
	for i := range f.Config.Agents {
		f.Config.Agents[i].CLI = []string{"scripted-agent"}
	}
	f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "planner", Role: "scheduler", CLI: []string{"scripted-scheduler"}})
	f.Config.ScheduleWait = "10m"
	f.Config.MaxClaims = 3
	runBookkeep(t, f, f.EnsureAgents)
	runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "schedule_mode", "agent") })
	agentsPass(t, f)
	return f
}
func schedulerAt(t *testing.T, seconds int) {
	t.Helper()
	t.Setenv("JAX_TEST_NOW", time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC).Add(time.Duration(seconds)*time.Second).Format(time.RFC3339))
}
func schedulerPass(t *testing.T, f Factory) {
	t.Helper()
	if err := f.passAssign(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.passScheduler(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func schedulerAssign(t *testing.T, f Factory, actor Actor, id, target string, reassign bool, code int) store.Result {
	t.Helper()
	base, err := f.PrepareAssign(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.Store.Write(context.Background(), store.Request{Actor: actor.Name, Command: "assign", Ticket: id}, func(tx *store.Tx) (string, error) { return f.AssignAs(tx, actor, id, target, base, reassign) })
	if err != nil || result.Code != code {
		t.Fatalf("assign %s to %s: %+v, %v; want code %d", id, target, result, err, code)
	}
	return result
}

func TestSchedulerConfig(t *testing.T) {
	t.Setenv("JAX_HOME", t.TempDir())
	scheduler := "[[agent]]\nname='planner'\nrole='scheduler'\n"
	for _, tc := range []struct{ name, config, want string }{
		{"defaults", scheduler, ""},
		{"minimums", "schedule_wait='1m'\nmax_claims=1\n" + scheduler, ""},
		{"human scheduler", "[[agent]]\nname='human'\nrole='scheduler'\n", `scheduler name "human" is reserved for ticket attribution`},
		{"dispatcher scheduler", "[[agent]]\nname='dispatcher'\nrole='scheduler'\n", `scheduler name "dispatcher" is reserved for ticket attribution`},
		{"human worker", "[[agent]]\nname='human'\nrole='worker'\n", ""},
		{"dispatcher agent", "[[agent]]\nname='dispatcher'\nrole='dispatcher'\n", ""},
		{"two", scheduler + "[[agent]]\nname='other'\nrole='scheduler'\n", "only one scheduler"},
		{"short", "schedule_wait='59s'\n" + scheduler, "schedule_wait"},
		{"invalid duration", "schedule_wait='soon'\n" + scheduler, "schedule_wait"},
		{"zero", "max_claims=0\n" + scheduler, "max_claims"},
		{"negative", "max_claims=-1\n" + scheduler, "max_claims"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFile(t, filepath.Join(os.Getenv("JAX_HOME"), "config.toml"), []byte(tc.config))
			c, err := LoadConfig()
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("config=%+v err=%v want %s", c, err, tc.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "defaults" && (c.ScheduleWait != "10m" || c.MaxClaims != 3) {
				t.Fatalf("defaults=%+v", c)
			}
			if tc.name == "minimums" && (c.ScheduleWait != "1m" || c.MaxClaims != 1) {
				t.Fatalf("minimums=%+v", c)
			}
		})
	}
}

func TestSchedulerPermissions(t *testing.T) {
	f := schedulerFixture(t)
	active := Actor{"planner", "scheduler"}
	for _, tc := range []struct {
		cmd  string
		args PermissionArgs
		want bool
	}{
		{"assign", PermissionArgs{}, true}, {"send", PermissionArgs{}, true}, {"inbox", PermissionArgs{}, true},
		{"review show", PermissionArgs{}, true}, {"peek", PermissionArgs{}, true},
		{"whoami", PermissionArgs{}, true}, {"list", PermissionArgs{}, true}, {"needs-you", PermissionArgs{}, true},
		{"spec propose", PermissionArgs{}, false}, {"spec accept", PermissionArgs{Clarification: true}, false}, {"spec reject", PermissionArgs{}, false},
		{"req start", PermissionArgs{Owner: "planner", Claim: 1, CurrentClaim: 1}, false},
		{"req done", PermissionArgs{Owner: "planner", Claim: 1, CurrentClaim: 1}, false},
		{"req needs-user", PermissionArgs{Owner: "planner", Claim: 1, CurrentClaim: 1}, false},
		{"req reread", PermissionArgs{Owner: "planner", Claim: 1, CurrentClaim: 1}, false},
		{"req blocked", PermissionArgs{Owner: "planner", Claim: 1, CurrentClaim: 1}, false},
		{"answer", PermissionArgs{ItemKind: "scheduler"}, false}, {"ticket add", PermissionArgs{}, true},
		{"review post", PermissionArgs{}, false}, {"spec freeze", PermissionArgs{}, false}, {"start", PermissionArgs{}, false}, {"stop", PermissionArgs{}, false},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			ok, v, err := f.Allowed(f.Store.DB, active, tc.cmd, tc.args)
			if err != nil || ok != tc.want || v {
				t.Fatalf("allowed=%t violation=%t err=%v", ok, v, err)
			}
		})
	}
	for _, mode := range []string{"agent", "pass", "missing"} {
		reviewExec(t, f, "DELETE FROM kv WHERE key='schedule_mode'")
		if mode != "missing" {
			reviewExec(t, f, "INSERT INTO kv(key,value) VALUES('schedule_mode',?)", mode)
		}
		for _, actor := range []Actor{active, {"other", "scheduler"}} {
			want := mode == "agent" && actor == active
			for _, cmd := range []string{"send", "inbox", "peek", "assign", "whoami", "list", "needs-you", "review show"} {
				ok, _, err := f.Allowed(f.Store.DB, actor, cmd, PermissionArgs{})
				if err != nil || ok != want {
					t.Fatalf("mode=%s actor=%+v cmd=%s allowed=%t err=%v", mode, actor, cmd, ok, err)
				}
			}
			if !want {
				for _, op := range []string{"send", "inbox", "inbox all"} {
					ticketWrite(t, f, actor.Name, op, func(tx *store.Tx) (string, error) {
						switch op {
						case "send":
							return f.Send(tx, actor, "worker-1", "hello", SendArgs{})
						case "inbox":
							return f.Inbox(tx, actor)
						default:
							return f.InboxAll(tx, actor)
						}
					}, 3)
				}
				if err := f.Peek(context.Background(), actor, "worker-1", 10, io.Discard); store.ExitCode(err) != 3 {
					t.Fatalf("peek err=%v", err)
				}
				for _, cmd := range []string{"whoami", "list", "needs-you"} {
					if err := f.Read(context.Background(), actor, cmd, "", false, io.Discard); store.ExitCode(err) != 3 {
						t.Fatalf("%s err=%v", cmd, err)
					}
				}
				schedulerAssign(t, f, actor, "T-1", "worker-1", false, 3)
			}
		}
	}
	for _, role := range []string{"human", "dispatcher", "worker", "reviewer", "architect", "timer", "pass"} {
		for _, cmd := range []string{"whoami", "list", "needs-you"} {
			if ok, _ := Allowed(Actor{"someone", role}, cmd, PermissionArgs{}); !ok {
				t.Fatalf("%s refused %s", role, cmd)
			}
		}
	}
	if ok, _ := Allowed(Actor{"dispatcher", "dispatcher"}, "answer", PermissionArgs{ItemKind: "scheduler"}); ok {
		t.Fatal("dispatcher can answer scheduler")
	}
	if ok, _ := Allowed(Actor{"human", "human"}, "answer", PermissionArgs{ItemKind: "scheduler"}); !ok {
		t.Fatal("human cannot answer scheduler")
	}
}

func TestSchedulerAssignRules(t *testing.T) {
	f := schedulerFixture(t)
	scheduler := Actor{"planner", "scheduler"}
	schedulerAssign(t, f, scheduler, "T-1", "worker-1", false, 0)
	before := specValue(t, f.Store.DB, "SELECT count(*) FROM assignment")
	r := schedulerAssign(t, f, scheduler, "T-1", "worker-2", false, 3)
	if !strings.Contains(r.Result, "T-1 is assigned; use --reassign") {
		t.Fatal(r.Result)
	}
	wantState(t, f, before, "SELECT count(*) FROM assignment")
	schedulerAssign(t, f, scheduler, "T-1", "worker-2", true, 0)
	reviewExec(t, f, "UPDATE agent SET stop_for=NULL WHERE name='worker-1'")
	schedulerAssign(t, f, scheduler, "T-1", "worker-1", true, 0)
	counts := func() string {
		return specValue(t, f.Store.DB, `SELECT (SELECT group_concat(id||owner||claim||status||rev) FROM ticket)||'/'||(SELECT count(*) FROM assignment)||'/'||(SELECT count(*) FROM outbox)||'/'||(SELECT count(*) FROM kv)||'/'||(SELECT count(*) FROM item)`)
	}
	snapshot := counts()
	r = schedulerAssign(t, f, scheduler, "T-1", "worker-2", true, 3)
	if !strings.Contains(r.Result, "T-1 has had 3 claims without a done; the human decides") {
		t.Fatal(r.Result)
	}
	if counts() != snapshot {
		t.Fatal("refusal wrote state")
	}
	reviewExec(t, f, "UPDATE agent SET stop_for=NULL")
	schedulerAssign(t, f, Actor{"human", "human"}, "T-1", "worker-2", false, 0)
	reviewExec(t, f, "UPDATE agent SET stop_for=NULL")
	r = schedulerAssign(t, f, Actor{"dispatcher", "dispatcher"}, "T-1", "worker-1", false, 3)
	if !strings.Contains(r.Result, "the scheduler owns this reassignment until the pass rings you") {
		t.Fatal(r.Result)
	}
	reviewExec(t, f, "INSERT INTO kv(key,value) VALUES('sched_dispatch_rung:T-1','now')")
	schedulerAssign(t, f, Actor{"dispatcher", "dispatcher"}, "T-1", "worker-1", false, 0)
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='sched_dispatch_rung:T-1'")
	// An applied completion from any earlier claim lifts the churn limit.
	reviewExec(t, f, "INSERT INTO log(at,actor,command,ticket,claim,kind,result,detail) VALUES('now','worker-1','req done','T-1',1,'request','rejected:no','')")
	reviewExec(t, f, "UPDATE agent SET stop_for=NULL")
	r = schedulerAssign(t, f, scheduler, "T-1", "worker-2", true, 3)
	if !strings.Contains(r.Result, "claims without a done; the human decides") {
		t.Fatal(r.Result)
	}
	reviewExec(t, f, "INSERT INTO log(at,actor,command,ticket,claim,kind,result,detail) VALUES('now','worker-2','req done','T-2',1,'request','applied','')")
	r = schedulerAssign(t, f, scheduler, "T-1", "worker-2", true, 3)
	if !strings.Contains(r.Result, "claims without a done; the human decides") {
		t.Fatal(r.Result)
	}
	reviewExec(t, f, "UPDATE log SET result='applied' WHERE command='req done'")
	reviewExec(t, f, "UPDATE agent SET stop_for=NULL")
	schedulerAssign(t, f, scheduler, "T-1", "worker-2", true, 0)
	reviewExec(t, f, "UPDATE agent SET stop_for=NULL")
	schedulerAssign(t, f, Actor{"dispatcher", "dispatcher"}, "T-2", "worker-1", false, 0)
	f.Config.Agents = f.Config.Agents[:len(f.Config.Agents)-1]
	schedulerAssign(t, f, scheduler, "T-2", "worker-1", false, 3)
}

func TestSchedulerModeSwitch(t *testing.T) {
	f := schedulerFixture(t)
	human := Actor{"human", "human"}
	up := func(code int) {
		t.Helper()
		ticketWrite(t, f, "human", "up", func(tx *store.Tx) (string, error) { return f.Control(tx, human, "up", "") }, code)
	}
	reviewExec(t, f, "DELETE FROM kv WHERE key='schedule_mode'")
	reviewExec(t, f, "INSERT INTO kv(key,value) VALUES('sched_old','clear')")
	up(0)
	wantState(t, f, "agent", "SELECT value FROM kv WHERE key='schedule_mode'")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE substr(key,1,6)='sched_'")
	reviewExec(t, f, "INSERT INTO kv(key,value) VALUES('sched_example','keep')")
	up(0)
	wantState(t, f, "keep", "SELECT value FROM kv WHERE key='sched_example'")
	ticketWrite(t, f, "human", "down", func(tx *store.Tx) (string, error) { return f.Control(tx, human, "down", "") }, 0)
	up(0)
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE substr(key,1,6)='sched_'")
	reviewExec(t, f, "INSERT INTO kv(key,value) VALUES('sched_example','clear')")
	ticketWrite(t, f, "pass", "item", func(tx *store.Tx) (string, error) { return addItem(tx, "scheduler", "T-1", "symptom", false) }, 0)
	f.Config.Agents = f.Config.Agents[:len(f.Config.Agents)-1]
	up(0)
	wantState(t, f, "pass", "SELECT value FROM kv WHERE key='schedule_mode'")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE substr(key,1,6)='sched_'")
	wantState(t, f, "closed:mode switched to pass", "SELECT state||':'||answer FROM item WHERE kind='scheduler'")
	f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "worker-1", Role: "scheduler"})
	f.Config.Agents = f.Config.Agents[1:]
	r := ticketWrite(t, f, "human", "up", func(tx *store.Tx) (string, error) { return f.Control(tx, human, "up", "") }, 3)
	if !strings.Contains(r.Result, "worker-1 role change worker to scheduler is pending") {
		t.Fatal(r.Result)
	}
	wantState(t, f, "pass", "SELECT value FROM kv WHERE key='schedule_mode'")
}

func TestSchedulerWaitingClock(t *testing.T) {
	f := schedulerFixture(t)
	schedulerPass(t, f)
	wantState(t, f, "2", "SELECT count(*) FROM kv WHERE key LIKE 'sched_waiting_since:%'")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='planner' AND text='waiting: T-1, T-2; run jax whoami'")
	schedulerAt(t, 299)
	schedulerPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'sched_rung:%'")
	schedulerAt(t, 300)
	schedulerPass(t, f)
	schedulerPass(t, f)
	wantState(t, f, "2", "SELECT count(*) FROM kv WHERE key LIKE 'sched_rung:%'")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text='T-1 has waited 5m with worker-1 idle; it will be assigned at 10m'")
	schedulerAt(t, 599)
	schedulerPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM assignment")
	schedulerAt(t, 600)
	schedulerPass(t, f)
	wantState(t, f, "2", "SELECT count(*) FROM assignment")
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='scheduler'")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'sched_waiting_since:%' OR key LIKE 'sched_rung:%'")
	body := specValue(t, f.Store.DB, "SELECT body FROM item WHERE kind='scheduler'")
	for _, text := range []string{"assigned T-1 to worker-1: waited 10m", "assigned T-2 to worker-2: waited 10m"} {
		if !strings.Contains(body, text) {
			t.Fatal(body)
		}
	}
	t.Run("resets", func(t *testing.T) {
		f := schedulerFixture(t)
		schedulerPass(t, f)
		reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name LIKE 'worker-%'")
		schedulerAt(t, 120)
		schedulerPass(t, f)
		wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'sched_waiting_since:%'")
		reviewExec(t, f, "UPDATE agent SET desired='running' WHERE name LIKE 'worker-%'")
		schedulerAt(t, 180)
		schedulerPass(t, f)
		wantState(t, f, "2026-11-05T00:03:00Z", "SELECT value FROM kv WHERE key='sched_waiting_since:T-1'")
		reviewExec(t, f, "UPDATE ticket SET deps='[\"T-2\"]' WHERE id='T-1'")
		schedulerPass(t, f)
		wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='sched_waiting_since:T-1'")
	})
}

func TestSchedulerLiveness(t *testing.T) {
	for _, cause := range []string{"removed", "stopped", "dead", "missing handle"} {
		t.Run(cause, func(t *testing.T) {
			f := schedulerFixture(t)
			switch cause {
			case "removed":
				f.Config.Agents = f.Config.Agents[:len(f.Config.Agents)-1]
			case "stopped":
				reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='planner'")
			case "dead":
				agentLog(t, f, "planner", "dead", "applied", "", "{}")
			case "missing handle":
				reviewExec(t, f, "UPDATE agent SET handle=NULL WHERE name='planner'")
				schedulerPass(t, f)
				schedulerAt(t, 241)
			}
			schedulerPass(t, f)
			wantState(t, f, "2", "SELECT count(*) FROM assignment")
			wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='scheduler'")
			if !strings.Contains(specValue(t, f.Store.DB, "SELECT body FROM item WHERE kind='scheduler'"), "scheduler not live") {
				t.Fatal("missing liveness reason")
			}
		})
	}
	t.Run("handle grace", func(t *testing.T) {
		f := schedulerFixture(t)
		reviewExec(t, f, "UPDATE agent SET handle=NULL WHERE name='planner'")
		for _, s := range []int{0, 1, 2, 3, 30, 100, 239, 240} {
			schedulerAt(t, s)
			schedulerPass(t, f)
			wantState(t, f, "0", "SELECT count(*) FROM assignment")
		}
		wantState(t, f, "2026-11-05T00:00:00Z", "SELECT value FROM kv WHERE key='sched_nohandle_at'")
		reviewExec(t, f, "UPDATE agent SET handle='replacement',spawned_at='2026-11-05T00:04:00Z' WHERE name='planner'")
		schedulerPass(t, f)
		wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='sched_nohandle_at'")
		// A dead event from an older spawn does not condemn the replacement.
		reviewExec(t, f, "INSERT INTO log(at,actor,command,kind,result,detail) VALUES('2026-11-05T00:00:00Z','planner','pass','dead','applied','{}')")
		schedulerAt(t, 241)
		schedulerPass(t, f)
		wantState(t, f, "0", "SELECT count(*) FROM assignment")
	})
}

func TestSchedulerDownNoFallback(t *testing.T) {
	f := schedulerFixture(t)
	for _, worker := range []string{"worker-1", "worker-2", "worker-1"} {
		reviewExec(t, f, "UPDATE agent SET stop_for=NULL")
		assignTicket(t, f, "T-1", worker)
	}
	schedulerPass(t, f)
	ticketWrite(t, f, "human", "down", func(tx *store.Tx) (string, error) { return f.Control(tx, Actor{"human", "human"}, "down", "") }, 0)
	before := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox")
	items := specValue(t, f.Store.DB, "SELECT count(*) FROM item")
	reviewExec(t, f, "DELETE FROM kv WHERE substr(key,1,6)='sched_'")
	for _, s := range []int{300, 600, 1200} {
		schedulerAt(t, s)
		schedulerPass(t, f)
	}
	wantState(t, f, before, "SELECT count(*) FROM outbox")
	wantState(t, f, "3", "SELECT count(*) FROM assignment")
	wantState(t, f, items, "SELECT count(*) FROM item")
	reviewExec(t, f, "DELETE FROM kv WHERE substr(key,1,6)='sched_'")
	schedulerPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE substr(key,1,6)='sched_'")
}

func TestDeadOwnerRecovery(t *testing.T) {
	for _, cause := range []string{"stopped", "dead"} {
		t.Run(cause, func(t *testing.T) {
			f := schedulerFixture(t)
			assignTicket(t, f, "T-1", "worker-1")
			if cause == "stopped" {
				reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='worker-1'")
			} else {
				agentLog(t, f, "worker-1", "dead", "applied", "", "{}")
			}
			if err := f.passScheduler(context.Background()); err != nil {
				t.Fatal(err)
			}
			wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text=\"T-1's owner worker-1 is dead; reassign it\"")
			schedulerAt(t, 599)
			if err := f.passScheduler(context.Background()); err != nil {
				t.Fatal(err)
			}
			wantState(t, f, "worker-1:1", "SELECT owner||':'||claim FROM ticket WHERE id='T-1'")
			schedulerAt(t, 600)
			if err := f.passScheduler(context.Background()); err != nil {
				t.Fatal(err)
			}
			wantState(t, f, "worker-2:2", "SELECT owner||':'||claim FROM ticket WHERE id='T-1'")
			wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='scheduler' AND body LIKE 'assigned T-1 to worker-2:%'")
			wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key IN('sched_owner_since:T-1','sched_dispatch_rung:T-1','sched_human_rung:T-1')")
		})
	}
	t.Run("no worker", func(t *testing.T) {
		f := schedulerFixture(t)
		assignTicket(t, f, "T-1", "worker-1")
		assignTicket(t, f, "T-2", "worker-2")
		reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='worker-1'")
		if err := f.passScheduler(context.Background()); err != nil {
			t.Fatal(err)
		}
		schedulerAt(t, 599)
		if err := f.passScheduler(context.Background()); err != nil {
			t.Fatal(err)
		}
		wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='sched_dispatch_rung:T-1'")
		schedulerAt(t, 600)
		for i := 0; i < 2; i++ {
			if err := f.passScheduler(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='dispatcher' AND text=\"T-1's owner worker-1 is dead and no worker is free; reassign it\"")
		wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='dispatcher' AND text=\"T-1's owner worker-1 is dead and no worker is free; reassign it\" AND delivered_at IS NOT NULL")
		reviewExec(t, f, "UPDATE ticket SET status='done' WHERE id='T-2'")
		schedulerAssign(t, f, Actor{"dispatcher", "dispatcher"}, "T-1", "worker-2", false, 0)
		wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key IN('sched_owner_since:T-1','sched_dispatch_rung:T-1','sched_human_rung:T-1')")
	})
	t.Run("recovered", func(t *testing.T) {
		f := schedulerFixture(t)
		assignTicket(t, f, "T-1", "worker-1")
		agentLog(t, f, "worker-1", "dead", "applied", "", "{}")
		if err := f.passScheduler(context.Background()); err != nil {
			t.Fatal(err)
		}
		reviewExec(t, f, "INSERT INTO kv(key,value) VALUES('sched_dispatch_rung:T-1','now'),('sched_human_rung:T-1','now')")
		reviewExec(t, f, "UPDATE agent SET desired='running',handle='recovered',spawned_at='2026-11-05T00:01:00Z' WHERE name='worker-1'")
		schedulerAt(t, 600)
		if err := f.passScheduler(context.Background()); err != nil {
			t.Fatal(err)
		}
		wantState(t, f, "worker-1:1", "SELECT owner||':'||claim FROM ticket WHERE id='T-1'")
		wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key IN('sched_owner_since:T-1','sched_dispatch_rung:T-1','sched_human_rung:T-1')")
	})
	t.Run("ended", func(t *testing.T) {
		f := schedulerFixture(t)
		assignTicket(t, f, "T-1", "worker-1")
		reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='worker-1'")
		if err := f.passScheduler(context.Background()); err != nil {
			t.Fatal(err)
		}
		reviewExec(t, f, "UPDATE ticket SET status='cancelled' WHERE id='T-1'")
		if err := f.passScheduler(context.Background()); err != nil {
			t.Fatal(err)
		}
		wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='sched_owner_since:T-1'")
	})
}

func TestChurnItemOnce(t *testing.T) {
	f := schedulerFixture(t)
	for _, worker := range []string{"worker-1", "worker-2", "worker-1"} {
		reviewExec(t, f, "UPDATE agent SET stop_for=NULL")
		assignTicket(t, f, "T-1", worker)
	}
	for i := 0; i < 3; i++ {
		if err := f.passScheduler(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='scheduler' AND ticket='T-1'")
	body := specValue(t, f.Store.DB, "SELECT body FROM item WHERE kind='scheduler'")
	if !strings.Contains(body, "jax assign T-1 <worker>") {
		t.Fatal(body)
	}
	reviewExec(t, f, "UPDATE agent SET stop_for=NULL")
	assignTicket(t, f, "T-1", "worker-2")
	if err := f.passScheduler(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "2", "SELECT count(*) FROM item WHERE kind='scheduler' AND ticket='T-1'")
	// Execute a real completion and confirm the command/result used by the guard.
	ticketWrite(t, f, "worker-2", "req start", func(tx *store.Tx) (string, error) {
		return f.Request(tx, Actor{"worker-2", "worker"}, "start", "T-1", RequestArgs{Claim: 4})
	}, 0)
	result, err := f.Store.Write(context.Background(), store.Request{Actor: "worker-2", Command: "req done", Ticket: "T-1", Claim: 4}, func(tx *store.Tx) (string, error) {
		return f.Request(tx, Actor{"worker-2", "worker"}, "done", "T-1", RequestArgs{Claim: 4, Ref: "branch", SHA: "head"})
	})
	if err != nil || result.Code != 0 {
		t.Fatalf("done=%+v err=%v", result, err)
	}
	wantState(t, f, "applied", "SELECT result FROM log WHERE command='req done' AND ticket='T-1'")
	reviewExec(t, f, "UPDATE agent SET stop_for=NULL")
	schedulerAssign(t, f, Actor{"planner", "scheduler"}, "T-1", "worker-1", true, 0)
	if err := f.passScheduler(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "2", "SELECT count(*) FROM item WHERE kind='scheduler' AND ticket='T-1'")
}

func TestPassDeadOwnerPermission(t *testing.T) {
	for _, status := range []string{"open", "assigned", "in_progress", "done", "blocked", "needs_user"} {
		for _, due := range []bool{false, true} {
			ok, _ := Allowed(Actor{"pass", "pass"}, "assign", PermissionArgs{TicketStatus: status, DeadOwnerDue: due})
			if ok != (status == "open" || due) {
				t.Fatalf("status=%s due=%t allowed=%t", status, due, ok)
			}
		}
	}
}

func TestDispatcherNotRungForSchedulerItems(t *testing.T) {
	f := schedulerFixture(t)
	ticketWrite(t, f, "pass", "item", func(tx *store.Tx) (string, error) { return addItem(tx, "scheduler", "T-1", "symptom", false) }, 0)
	for i := 0; i < 2; i++ {
		if err := f.passDispatcher(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE agent='dispatcher' AND text LIKE 'new:%'")
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='scheduler' AND seen_at IS NOT NULL")
	ticketWrite(t, f, "pass", "item", func(tx *store.Tx) (string, error) { return addItem(tx, "dead", "", "worker died", false) }, 0)
	if err := f.passDispatcher(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='dispatcher' AND text='new: N-2; run jax needs-you'")
}

func TestSchedulerItemAnswer(t *testing.T) {
	f := schedulerFixture(t)
	id := ticketWrite(t, f, "pass", "item", func(tx *store.Tx) (string, error) { return addItem(tx, "scheduler", "T-1", "symptom", false) }, 0).Result
	answerItem(t, f, Actor{"dispatcher", "dispatcher"}, id, "no", "", "", 3)
	wantState(t, f, "open", "SELECT state FROM item WHERE id=?", id)
	answerItem(t, f, Actor{"human", "human"}, id, "use worker-2", "", "", 0)
	wantState(t, f, "closed:use worker-2", "SELECT state||':'||answer FROM item WHERE id=?", id)
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='planner' AND text=?", id+" answered: use worker-2")
	answerItem(t, f, Actor{"human", "human"}, id, "use worker-2", "", "", 0)
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='planner' AND text=?", id+" answered: use worker-2")
}

func TestPassAssignItem(t *testing.T) {
	f := schedulerFixture(t)
	reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='planner'")
	schedulerPass(t, f)
	body := specValue(t, f.Store.DB, "SELECT body FROM item WHERE kind='scheduler'")
	for _, text := range []string{"assigned T-1 to worker-1: scheduler not live", "assigned T-2 to worker-2: scheduler not live"} {
		if !strings.Contains(body, text) {
			t.Fatal(body)
		}
	}
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='scheduler'")
	schedulerPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='scheduler'")
}

func TestPassModeUnchangedWithoutScheduler(t *testing.T) {
	f, _ := fakeFreezeRuntime(t, remoteFactory(t))
	for i := range f.Config.Agents {
		f.Config.Agents[i].CLI = []string{"scripted-agent"}
	}
	for i := 0; i < 3; i++ {
		if err := f.Pass(context.Background(), "", io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	wantState(t, f, "2", "SELECT count(*) FROM assignment")
	// Pass mode also ignores churn symptoms after repeated human moves.
	reviewExec(t, f, "UPDATE ticket SET status='done' WHERE id='T-2'")
	assignTicket(t, f, "T-1", "worker-2")
	if err := f.passStops(context.Background()); err != nil {
		t.Fatal(err)
	}
	assignTicket(t, f, "T-1", "worker-1")
	if err := f.Pass(context.Background(), "", io.Discard); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE substr(key,1,6)='sched_'")
	wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='scheduler'")
}

func TestWhoamiSchedule(t *testing.T) {
	f := schedulerFixture(t)
	schedulerPass(t, f)
	schedulerAt(t, 240)
	id := ticketWrite(t, f, "pass", "item", func(tx *store.Tx) (string, error) {
		return addItem(tx, "scheduler", "T-1", strings.Repeat("x", 90), false)
	}, 0).Result
	for _, role := range []string{"worker", "dispatcher", "architect", "reviewer", "scheduler"} {
		actor := Actor{"worker-1", role}
		if role == "scheduler" {
			actor.Name = "planner"
		}
		var out bytes.Buffer
		if err := f.Read(context.Background(), actor, "whoami", "", false, &out); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "reviews: subprocess\nschedule: agent\nscheduler: planner\n") {
			t.Fatal(out.String())
		}
		if role == "scheduler" {
			last := -1
			for _, text := range []string{"waiting: T-1 waited 4m", "waiting: T-2 waited 4m", "available: worker-1", "available: worker-2", id + " " + strings.Repeat("x", 80)} {
				idx := strings.Index(out.String(), text)
				if idx < 0 || idx <= last {
					t.Fatalf("missing or out of order %s: %s", text, out.String())
				}
				last = idx
			}
			if strings.Contains(out.String(), strings.Repeat("x", 81)) {
				t.Fatal("item exceeds 80 characters")
			}
		}
	}
	reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name LIKE 'worker-%'")
	schedulerPass(t, f)
	var out bytes.Buffer
	if err := f.Read(context.Background(), Actor{"planner", "scheduler"}, "whoami", "", false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "ready, no worker: T-1") {
		t.Fatal(out.String())
	}
	reviewExec(t, f, "UPDATE kv SET value='pass' WHERE key='schedule_mode'")
	out.Reset()
	if err := f.Read(context.Background(), Actor{"worker-1", "worker"}, "whoami", "", false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "schedule: pass\n") || strings.Contains(out.String(), "scheduler:") {
		t.Fatal(out.String())
	}
}

func TestSchedulerHangRestart(t *testing.T) {
	f := schedulerFixture(t)
	original := specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name='planner'")
	agentLog(t, f, "planner", "hook", "prompt", "", "{}")
	reviewExec(t, f, "UPDATE agent SET last_hook='pre_tool',last_hook_at='2026-11-05T00:00:00Z' WHERE name='planner'")
	schedulerAt(t, 7200)
	agentsPass(t, f)
	wantState(t, f, original, "SELECT handle FROM agent WHERE name='planner'")
	schedulerAt(t, 7201)
	agentsPass(t, f)
	if specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name='planner'") == original {
		t.Fatal("hung scheduler not restarted")
	}
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE actor='planner' AND kind='restart'")
	// A quiet scheduler at a stop hook is waiting, even after the hang timeout.
	agentLog(t, f, "planner", "hook", "prompt", "", "{}")
	reviewExec(t, f, "UPDATE agent SET last_hook='stop',last_hook_at='2026-11-05T00:00:00Z' WHERE name='planner'")
	schedulerAt(t, 14402)
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE actor='planner' AND kind='restart'")
}

func TestSchedulerRetired(t *testing.T) {
	for _, resident := range []bool{false, true} {
		for _, via := range []string{"up", "pass"} {
			t.Run(fmt.Sprintf("resident=%t/%s", resident, via), func(t *testing.T) {
				f := schedulerFixture(t)
				original := specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name='planner'")
				f.Config.Agents = f.Config.Agents[:len(f.Config.Agents)-1]
				if resident {
					f.Config.Reviews = "resident"
				}
				if via == "up" {
					r := control(t, f, Actor{"human", "human"}, "up", "", "")
					if r.Code != 0 {
						t.Fatal(r)
					}
				} else {
					agentsPass(t, f)
				}
				wantState(t, f, "stopped:", "SELECT desired||':'||COALESCE(handle,'') FROM agent WHERE name='planner'")
				log, err := os.ReadFile(filepath.Join(os.Getenv("JAX_FAKE_DIR"), "log.jsonl"))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(log), `"op":"stop","name":"`+original+`"`) {
					t.Fatalf("scheduler not stopped: %s", log)
				}
			})
		}
	}
}

func TestSchedulerRetirementPreservesReviewerLifecycle(t *testing.T) {
	for _, resident := range []bool{false, true} {
		t.Run(fmt.Sprint(resident), func(t *testing.T) {
			f := schedulerFixture(t)
			f.Config.Reviews = "subprocess"
			if resident {
				f.Config.Reviews = "resident"
			}
			runBookkeep(t, f, func(tx *store.Tx) error {
				if _, err := tx.Exec("INSERT INTO agent(name,desired) VALUES('old-reviewer','running')"); err != nil {
					return err
				}
				return setKV(tx, "agent_config:old-reviewer", `{"name":"old-reviewer","role":"reviewer"}`)
			})
			ticketWrite(t, f, "human", "up", func(tx *store.Tx) (string, error) { return f.Control(tx, Actor{"human", "human"}, "up", "") }, 0)
			want := "stopped"
			if resident {
				want = "running"
			}
			wantState(t, f, want, "SELECT desired FROM agent WHERE name='old-reviewer'")
			agentsPass(t, f)
			wantState(t, f, "stopped", "SELECT desired FROM agent WHERE name='old-reviewer'")
		})
	}
}

func TestChurnItemsSurviveLifecycleChanges(t *testing.T) {
	f := schedulerFixture(t)
	f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "worker-3", Role: "worker"}, AgentConfig{Name: "worker-4", Role: "worker"})
	runBookkeep(t, f, f.EnsureAgents)
	for i, id := range []string{"T-1", "T-2"} {
		workers := []string{"worker-1", "worker-2", "worker-1"}
		if i == 1 {
			workers = []string{"worker-3", "worker-4", "worker-3"}
		}
		for _, worker := range workers {
			reviewExec(t, f, "UPDATE agent SET stop_for=NULL")
			assignTicket(t, f, id, worker)
		}
	}
	reviewExec(t, f, "UPDATE ticket SET status=CASE id WHEN 'T-1' THEN 'cancelled' ELSE 'merged' END")
	if err := f.passScheduler(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='scheduler'")
	reviewExec(t, f, "UPDATE ticket SET status='assigned'")
	if err := f.passScheduler(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"T-1", "T-2"} {
		wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='scheduler' AND ticket=?", id)
	}
	for _, id := range []string{"T-1", "T-2"} {
		wantState(t, f, "1", "SELECT count(*) FROM kv JOIN item ON item.id=kv.value WHERE kv.key=? AND item.ticket=?", "churn:"+id+":3", id)
	}
	// Notice wording is independent of its persistent identity.
	reviewExec(t, f, "UPDATE item SET body='Repeated claims need human attention' WHERE kind='scheduler' AND ticket='T-1'")
	lifecycle := func(command string) {
		t.Helper()
		ticketWrite(t, f, "human", command, func(tx *store.Tx) (string, error) { return f.Control(tx, Actor{"human", "human"}, command, "") }, 0)
	}
	lifecycle("down")
	lifecycle("up")
	if err := f.passScheduler(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "2", "SELECT count(*) FROM item WHERE kind='scheduler'")
	acknowledged := specValue(t, f.Store.DB, "SELECT id FROM item WHERE kind='scheduler' AND ticket='T-2'")
	answerItem(t, f, Actor{"human", "human"}, acknowledged, "acknowledged", "", "", 0)
	planner, _ := f.Config.Agent("planner")
	for cycle := 0; cycle < 2; cycle++ {
		var agents []AgentConfig
		for _, a := range f.Config.Agents {
			if a.Name != "planner" {
				agents = append(agents, a)
			}
		}
		f.Config.Agents = agents
		lifecycle("up")
		wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='scheduler' AND state='open'")
		wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='churn:T-1:3'")
		wantState(t, f, acknowledged, "SELECT value FROM kv WHERE key='churn:T-2:3'")
		f.Config.Agents = append(f.Config.Agents, planner)
		lifecycle("up")
		if err := f.passScheduler(context.Background()); err != nil {
			t.Fatal(err)
		}
		wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='scheduler' AND state='open'")
		wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='scheduler' AND ticket='T-1' AND state='open'")
		wantState(t, f, fmt.Sprint(3+cycle), "SELECT count(*) FROM item WHERE kind='scheduler'")
		lifecycle("down")
		lifecycle("up")
		if err := f.passScheduler(context.Background()); err != nil {
			t.Fatal(err)
		}
		wantState(t, f, fmt.Sprint(3+cycle), "SELECT count(*) FROM item WHERE kind='scheduler'")
		wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='scheduler' AND state='open'")
	}
}

func TestDeadOwnerWithoutDispatcherNotifiesHuman(t *testing.T) {
	f := schedulerFixture(t)
	var agents []AgentConfig
	for _, a := range f.Config.Agents {
		if a.Role != "dispatcher" {
			agents = append(agents, a)
		}
	}
	f.Config.Agents = agents
	ticketWrite(t, f, "human", "up", func(tx *store.Tx) (string, error) { return f.Control(tx, Actor{"human", "human"}, "up", "") }, 0)
	assignTicket(t, f, "T-1", "worker-1")
	assignTicket(t, f, "T-2", "worker-2")
	reviewExec(t, f, "UPDATE agent SET desired='stopped' WHERE name='worker-1'")
	agentLog(t, f, "worker-1", "dead", "applied", "", "{}")
	if err := f.passScheduler(context.Background()); err != nil {
		t.Fatal(err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	calls := filepath.Join(bin, "remote-calls")
	t.Setenv("JAX_TEST_REAL_GIT", realGit)
	t.Setenv("JAX_TEST_REMOTE_CALLS", calls)
	writeFile(t, filepath.Join(bin, "git"), []byte("#!/bin/sh\nfor arg do\n if [ \"$arg\" = ls-remote ]; then printf 'ls-remote\\n' >> \"$JAX_TEST_REMOTE_CALLS\"; fi\ndone\nexec \"$JAX_TEST_REAL_GIT\" \"$@\"\n"))
	if err := os.Chmod(filepath.Join(bin, "git"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	schedulerAt(t, 600)
	for i := 0; i < 3; i++ {
		if err := f.passScheduler(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='scheduler' AND ticket='T-1'")
	wantState(t, f, "T-1's owner worker-1 is dead and no worker is free; reassign it: jax assign T-1 <worker>", "SELECT body FROM item WHERE kind='scheduler'")
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE actor='pass' AND command='assign'")
	if data, err := os.ReadFile(calls); !os.IsNotExist(err) {
		t.Fatalf("unexpected Git remote calls: %s, %v", data, err)
	}
	wantState(t, f, "1", "SELECT count(*) FROM kv WHERE key='sched_human_rung:T-1'")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='sched_dispatch_rung:T-1'")
	since := specValue(t, f.Store.DB, "SELECT value FROM kv WHERE key='sched_owner_since:T-1'")
	f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "late-dispatcher", Role: "dispatcher", CLI: []string{"scripted-dispatcher"}})
	ticketWrite(t, f, "human", "up", func(tx *store.Tx) (string, error) { return f.Control(tx, Actor{"human", "human"}, "up", "") }, 0)
	agentsPass(t, f)
	wantState(t, f, since, "SELECT value FROM kv WHERE key='sched_owner_since:T-1'")
	wantState(t, f, "1", "SELECT count(*) FROM kv WHERE key='sched_human_rung:T-1'")
	r := schedulerAssign(t, f, Actor{"late-dispatcher", "dispatcher"}, "T-1", "worker-2", false, 3)
	if !strings.Contains(r.Result, "the scheduler owns this reassignment until the pass rings you") {
		t.Fatal(r.Result)
	}
	for i := 0; i < 3; i++ {
		if err := f.passScheduler(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='late-dispatcher' AND text=\"T-1's owner worker-1 is dead and no worker is free; reassign it\" AND delivered_at IS NOT NULL")
	wantState(t, f, "1", "SELECT count(*) FROM kv WHERE key='sched_dispatch_rung:T-1'")
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='scheduler' AND ticket='T-1'")
	reviewExec(t, f, "UPDATE ticket SET status='done' WHERE id='T-2'")
	schedulerAssign(t, f, Actor{"human", "human"}, "T-1", "worker-2", false, 0)
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key IN ('sched_owner_since:T-1','sched_dispatch_rung:T-1','sched_human_rung:T-1')")
}

func TestPendingSchedulerRoleCannotReceiveWork(t *testing.T) {
	f := schedulerFixture(t)
	assignTicket(t, f, "T-1", "worker-1")
	f.Config.Agents = f.Config.Agents[:3]
	f.Config.Agents[0].Role = "scheduler"
	boundary := specValue(t, f.Store.DB, "SELECT COALESCE(MAX(id),0) FROM outbox")
	// The watch and an answer must both respect the role still in force.
	if err := f.passScheduler(context.Background()); err != nil {
		t.Fatal(err)
	}
	id := ticketWrite(t, f, "pass", "item", func(tx *store.Tx) (string, error) { return addItem(tx, "scheduler", "T-2", "symptom", false) }, 0).Result
	answerItem(t, f, Actor{"human", "human"}, id, "continue", "", "", 0)
	if err := f.passAssign(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "worker-2", "SELECT owner FROM ticket WHERE id='T-2'")
	wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND id>?", boundary)
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='scheduler' AND body LIKE '%scheduler not live%'")
}

func TestSchedulerCanChangeRole(t *testing.T) {
	for _, role := range []string{"worker", "dispatcher"} {
		t.Run(role, func(t *testing.T) {
			f := schedulerFixture(t)
			for i := range f.Config.Agents {
				if f.Config.Agents[i].Name == "planner" {
					f.Config.Agents[i].Role = role
				}
			}
			for i := 0; i < 2; i++ {
				ticketWrite(t, f, "human", "up", func(tx *store.Tx) (string, error) { return f.Control(tx, Actor{"human", "human"}, "up", "") }, 0)
				agentsPass(t, f)
				wantState(t, f, "running", "SELECT desired FROM agent WHERE name='planner'")
				if i == 0 {
					fakeReviewerState(t, f, os.Getenv("JAX_FAKE_DIR"), "planner", "exited")
				}
			}
			wantState(t, f, "running", "SELECT desired FROM agent WHERE name='planner'")
			wantState(t, f, role, "SELECT json_extract(value,'$.role') FROM kv WHERE key='agent_config:planner'")
			wantState(t, f, "1", "SELECT count(*) FROM agent WHERE name='planner' AND handle IS NOT NULL")
		})
	}
}

func TestSchedulerNondefaultLimits(t *testing.T) {
	f := schedulerFixture(t)
	f.Config.ScheduleWait = "4m"
	f.Config.MaxClaims = 2
	f.Config.PassEvery = "7s"
	schedulerPass(t, f)
	schedulerAt(t, 119)
	schedulerPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'sched_rung:%'")
	schedulerAt(t, 120)
	schedulerPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text='T-1 has waited 2m with worker-1 idle; it will be assigned at 4m'")
	schedulerAt(t, 239)
	schedulerPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM assignment")
	schedulerAt(t, 240)
	schedulerPass(t, f)
	wantState(t, f, "2", "SELECT count(*) FROM assignment")
	reviewExec(t, f, "UPDATE ticket SET status='done' WHERE id='T-2'")
	schedulerAssign(t, f, Actor{"planner", "scheduler"}, "T-1", "worker-2", true, 0)
	reviewExec(t, f, "UPDATE agent SET stop_for=NULL")
	r := schedulerAssign(t, f, Actor{"planner", "scheduler"}, "T-1", "worker-1", true, 3)
	if !strings.Contains(r.Result, "T-1 has had 2 claims without a done; the human decides") {
		t.Fatal(r.Result)
	}
	ticketWrite(t, f, "human", "ticket add", func(tx *store.Tx) (string, error) { return f.AddTickets(tx, []byte("[[ticket]]\nid='T-3'\nowns=[]\n")) }, 0)
	reviewExec(t, f, "UPDATE agent SET handle=NULL WHERE name='planner'")
	schedulerPass(t, f)
	for _, seconds := range []int{253, 254} {
		schedulerAt(t, seconds)
		schedulerPass(t, f)
		wantState(t, f, "0", "SELECT count(*) FROM assignment WHERE ticket='T-3'")
	}
	schedulerAt(t, 255)
	schedulerPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM assignment WHERE ticket='T-3'")
}
