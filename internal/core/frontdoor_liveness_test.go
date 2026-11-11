package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stilloo/jax/internal/store"
)

func idleSessionFixture(t *testing.T, role string) Factory {
	t.Helper()
	f := liveRuntime(t, ticketFixture(t))
	f.Config.Agents[0].Role = role
	agentsPass(t, f)
	agentLog(t, f, "worker-1", "hook", "prompt", "", "{}")
	execState(t, f, "UPDATE agent SET last_hook='stop',last_hook_at='2026-11-05T00:00:00Z' WHERE name='worker-1'")
	return f
}

func deliverSessionMessage(t *testing.T, f Factory, text string) int64 {
	t.Helper()
	id := queueDoorbell(t, f, "worker-1", text, "", "")
	if delivered, err := f.deliverThrough(context.Background(), store.Request{Actor: "pass"}, id); err != nil || !delivered {
		t.Fatal(delivered, err)
	}
	value := specValue(t, f.Store.DB, "SELECT MAX(id) FROM log WHERE kind='delivered' AND actor='worker-1'")
	delivery, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return delivery
}

func pendingCut(t *testing.T, f Factory) {
	t.Helper()
	runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "restart_pending:worker-1", "cut") })
}

func TestCutRestartRequiresCurrentIdleState(t *testing.T) {
	for _, tc := range []struct {
		state, hook string
		want        string
	}{
		{"idle", "pre_tool", "1"}, {"unsupported", "stop", "1"},
		{"working", "stop", "0"}, {"unsupported", "pre_tool", "0"},
		{"blocked", "stop", "0"}, {"unknown", "stop", "0"},
	} {
		t.Run(tc.state+"/"+tc.hook, func(t *testing.T) {
			f := idleSessionFixture(t, "architect")
			pendingCut(t, f)
			execState(t, f, "UPDATE agent SET last_state='working',last_hook='"+tc.hook+"'")
			t.Setenv("JAX_LIVE_STATE", tc.state)
			agentsPass(t, f)
			wantState(t, f, tc.want, "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='cut'")
			wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='dead'")
			remaining := "1"
			if tc.want == "1" {
				remaining = "0"
			}
			wantState(t, f, remaining, "SELECT count(*) FROM kv WHERE key='restart_pending:worker-1'")
		})
	}
}

func TestCutRestartsDoNotConsumeOrObeyAutomaticCap(t *testing.T) {
	f := idleSessionFixture(t, "architect")
	t.Setenv("JAX_LIVE_STATE", "exited")
	agentsPass(t, f)
	t.Setenv("JAX_LIVE_STATE", "idle")
	pendingCut(t, f)
	agentsPass(t, f)
	t.Setenv("JAX_LIVE_STATE", "exited")
	agentsPass(t, f)
	wantState(t, f, "2", "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='exit'")
	wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='dead'")
	a, err := readAgent(f.Store.DB, "worker-1")
	if err != nil {
		t.Fatal(err)
	}
	if allowed, err := f.restartDecision(context.Background(), a.Name, a.Gen+1, "hung", false); err != nil || allowed {
		t.Fatal("third automatic restart allowed", allowed, err)
	}
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='dead'")
	t.Setenv("JAX_LIVE_STATE", "idle")
	pendingCut(t, f)
	agentsPass(t, f)
	wantState(t, f, "2", "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='cut'")
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='dead'")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='restart_pending:worker-1'")
	if calls(t, "spawn") != 5 {
		t.Fatal("cut blocked or counted toward cap", calls(t, "spawn"))
	}
}

func TestCutFlagSurvivesSpawnFailureAndAdoptionRollback(t *testing.T) {
	for _, failure := range []string{"spawn", "adoption"} {
		t.Run(failure, func(t *testing.T) {
			f := idleSessionFixture(t, "architect")
			pendingCut(t, f)
			if failure == "spawn" {
				t.Setenv("JAX_LIVE_SPAWN_FAIL", "1")
			} else {
				execState(t, f, "CREATE TRIGGER fail_adoption BEFORE INSERT ON log WHEN NEW.kind='spawn' BEGIN SELECT RAISE(ABORT,'adoption failure');END")
			}
			warnings, err := f.passAgents(context.Background())
			if failure == "adoption" {
				var coded interface{ Code() int }
				if !errors.As(err, &coded) || coded.Code() != 1811 {
					t.Fatalf("expected SQLITE_CONSTRAINT_TRIGGER: %v", err)
				}
			} else if err != nil || len(warnings) != 1 {
				t.Fatal(warnings, err)
			}
			wantState(t, f, "1", "SELECT count(*) FROM kv WHERE key='restart_pending:worker-1'")
			wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='cut'")
			t.Setenv("JAX_LIVE_SPAWN_FAIL", "")
			if failure == "adoption" {
				execState(t, f, "DROP TRIGGER fail_adoption")
			}
			execState(t, f, "CREATE TRIGGER require_cleared_cut BEFORE UPDATE OF config_sha ON agent WHEN EXISTS(SELECT 1 FROM kv WHERE key='restart_pending:'||NEW.name) BEGIN SELECT RAISE(ABORT,'config saw pending cut');END")
			agentsPass(t, f)
			wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='restart_pending:worker-1'")
			wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='cut'")
		})
	}
}

func TestCutFlagSurvivesRejectedAdoptionCAS(t *testing.T) {
	for _, mutation := range []string{"handle='winner'", "spawn_gen=1", "desired='stopped'"} {
		t.Run(mutation, func(t *testing.T) {
			f := liveRuntime(t, ticketFixture(t))
			runBookkeep(t, f, f.EnsureAgents)
			pendingCut(t, f)
			dir := t.TempDir()
			started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
			t.Setenv("JAX_SPAWN_STARTED", started)
			t.Setenv("JAX_SPAWN_RELEASE", release)
			defer os.WriteFile(release, nil, 0600)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- f.spawnAgent(ctx, f.Config.Agents[0]) }()
			deadline := time.Now().Add(3 * time.Second)
			for {
				if _, err := os.Stat(started); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("spawn did not reach barrier")
				}
				time.Sleep(5 * time.Millisecond)
			}
			execState(t, f, "UPDATE agent SET "+mutation+" WHERE name='worker-1'")
			if err := os.WriteFile(release, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			wantState(t, f, "1", "SELECT count(*) FROM kv WHERE key='restart_pending:worker-1'")
			wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='spawn'")
			if calls(t, "stop") != 1 {
				t.Fatal("unadopted session was not stopped")
			}
		})
	}
}

func TestUnconsumedRestartUsesIdleThreshold(t *testing.T) {
	for _, tc := range []struct {
		state, hook string
		minute      int
		want        string
	}{
		{"idle", "stop", 14, "0"}, {"idle", "stop", 15, "1"},
		{"unsupported", "stop", 15, "1"}, {"unsupported", "pre_tool", 15, "0"},
		{"working", "pre_tool", 30, "0"}, {"blocked", "stop", 15, "0"},
	} {
		t.Run(fmt.Sprintf("%s/%s/%d", tc.state, tc.hook, tc.minute), func(t *testing.T) {
			f := idleSessionFixture(t, "worker")
			delivery := deliverSessionMessage(t, f, "please read")
			execState(t, f, "UPDATE agent SET last_hook='"+tc.hook+"'")
			t.Setenv("JAX_LIVE_STATE", tc.state)
			setNow(t, tc.minute)
			agentsPass(t, f)
			wantState(t, f, tc.want, "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='unconsumed' AND json_extract(detail,'$.delivery')=?", delivery)
		})
	}
}

func TestUnconsumedClockUsesHooksAndWakeFloor(t *testing.T) {
	for _, floor := range []string{"hook", "wake"} {
		t.Run(floor, func(t *testing.T) {
			f := idleSessionFixture(t, "worker")
			deliverSessionMessage(t, f, "read when idle")
			if floor == "hook" {
				execState(t, f, "UPDATE agent SET last_hook='pre_tool',last_hook_at='2026-11-05T00:10:00Z'")
				t.Setenv("JAX_LIVE_STATE", "working")
				setNow(t, 20)
				agentsPass(t, f)
				t.Setenv("JAX_LIVE_STATE", "idle")
			} else {
				runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "last_wake_at", "2026-11-05T00:10:00Z") })
			}
			setNow(t, 24)
			agentsPass(t, f)
			wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='restart'")
			setNow(t, 25)
			agentsPass(t, f)
			wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='unconsumed'")
		})
	}
}

func TestUnconsumedSkipsWakeConsumedAndPreviousSpawn(t *testing.T) {
	for _, guard := range []string{"wake", "prompt-after", "prompt-between", "previous-spawn", "already-restarted"} {
		t.Run(guard, func(t *testing.T) {
			f := idleSessionFixture(t, "architect")
			var delivery int64
			if guard == "prompt-between" {
				marker := agentLog(t, f, "worker-1", "delivering", "applied", "", "{}")
				agentLog(t, f, "worker-1", "hook", "prompt", "", "{}")
				delivery = agentLog(t, f, "worker-1", "delivered", "applied", "", fmt.Sprintf(`{"marker":%d}`, marker))
			} else {
				delivery = deliverSessionMessage(t, f, "pending message")
			}
			switch guard {
			case "wake":
				f = withWindow(t, f, 20, 0)
				f.window.Wake = true
			case "prompt-after":
				agentLog(t, f, "worker-1", "hook", "prompt", "", "{}")
			case "previous-spawn":
				agentLog(t, f, "worker-1", "spawn", "applied", "", "new")
			case "already-restarted":
				agentLog(t, f, "worker-1", "restart", "applied", "", fmt.Sprintf(`{"generation":1,"reason":"unconsumed","delivery":%d}`, delivery))
			}
			setNow(t, 20)
			agentsPass(t, f)
			if calls(t, "stop") != 0 || calls(t, "spawn") != 1 {
				t.Fatal("guard allowed restart", calls(t, "stop"), calls(t, "spawn"))
			}
		})
	}
}

func TestUnconsumedOlderDeliveryWinsAndStopRetryRetainsCause(t *testing.T) {
	for _, stopFails := range []bool{false, true} {
		t.Run(fmt.Sprint(stopFails), func(t *testing.T) {
			f := idleSessionFixture(t, "architect")
			older := deliverSessionMessage(t, f, "old message")
			setNow(t, 14)
			deliverSessionMessage(t, f, "fresh message")
			setNow(t, 15)
			if stopFails {
				t.Setenv("JAX_LIVE_STOP_FAIL", "1")
				agentsPass(t, f)
				wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='restart'")
				t.Setenv("JAX_LIVE_STOP_FAIL", "")
				// A stopped session may be observed exited before the retry RPC.
				t.Setenv("JAX_LIVE_STATE", "exited")
			}
			agentsPass(t, f)
			wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='unconsumed' AND json_extract(detail,'$.delivery')=?", older)
			t.Setenv("JAX_LIVE_STATE", "idle")
			agentsPass(t, f)
			wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='restart'")
		})
	}
}

func TestUnconsumedRestartsCountTowardCap(t *testing.T) {
	f := idleSessionFixture(t, "architect")
	deliverSessionMessage(t, f, "unread")
	for _, minute := range []int{15, 30, 45} {
		setNow(t, minute)
		agentsPass(t, f)
	}
	wantState(t, f, "2", "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='unconsumed'")
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='dead' AND body='worker-1 restarted 3 times in an hour'")
	if calls(t, "spawn") != 3 {
		t.Fatal("unconsumed restart bypassed cap", calls(t, "spawn"))
	}
}

func TestArchitectHungUsesAppliedRoleAndLongThreshold(t *testing.T) {
	for _, tc := range []struct {
		hook   string
		minute int
		want   string
	}{{"stop", 16, "0"}, {"stop", 121, "0"}, {"pre_tool", 120, "0"}, {"pre_tool", 121, "1"}} {
		t.Run(fmt.Sprintf("%s/%d", tc.hook, tc.minute), func(t *testing.T) {
			f := idleSessionFixture(t, "architect")
			f.Config.Agents[0].Role = "worker"
			execState(t, f, "UPDATE agent SET last_hook='"+tc.hook+"'")
			setNow(t, tc.minute)
			a, err := readAgent(f.Store.DB, "worker-1")
			if err != nil {
				t.Fatal(err)
			}
			if hung, err := f.hung(context.Background(), a); err != nil || hung != (tc.want == "1") {
				t.Fatal(hung, err)
			}
			agentsPass(t, f)
			wantState(t, f, tc.want, "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='hung'")
		})
	}
}

func TestArchitectHasNoTicketProgressNudgesOrBudget(t *testing.T) {
	f := idleSessionFixture(t, "architect")
	f = withWindow(t, f, 200, 30000)
	before := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox")
	for _, step := range []func(context.Context) error{f.passProgress, f.passNudges, f.passBudgets} {
		if err := step(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind IN ('progress_asked','over_time')")
	wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='over_time'")
	wantState(t, f, "0", "SELECT count(*) FROM agent WHERE nudged_at IS NOT NULL")
	wantState(t, f, before, "SELECT count(*) FROM outbox")
}

func TestArchitectRetainsSilentAndDeliveryRecovery(t *testing.T) {
	for _, reason := range []string{"silent", "delivery"} {
		t.Run(reason, func(t *testing.T) {
			f := liveRuntime(t, ticketFixture(t))
			f.Config.Agents[0].Role = "architect"
			agentsPass(t, f)
			if reason == "silent" {
				t.Setenv("JAX_LIVE_STATE", "working")
				setNow(t, 16)
			} else {
				id := queueDoorbell(t, f, "worker-1", "failed delivery", "", "")
				execState(t, f, "UPDATE outbox SET attempts=5 WHERE id="+strconv.FormatInt(id, 10))
			}
			agentsPass(t, f)
			if reason == "silent" {
				wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='dead' AND body='worker-1 silent since spawn'")
				wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='restart'")
			} else {
				wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='delivery'")
			}
		})
	}
}

func TestUnconsumedRequiresPromptFromRecipient(t *testing.T) {
	f := idleSessionFixture(t, "worker")
	delivery := deliverSessionMessage(t, f, "unread message")
	agentLog(t, f, "worker-1", "hook", "pre_tool", "", "{}")
	agentLog(t, f, "worker-2", "hook", "prompt", "", "{}")
	setNow(t, 15)
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='unconsumed' AND json_extract(detail,'$.delivery')=?", delivery)
}

func TestUnconsumedRecoveryAlsoAppliesToTimer(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	execState(t, f, "INSERT INTO agent(name,desired,handle,spawned_at) VALUES('timer','running','timer-handle','2026-11-05T00:00:00Z')")
	agentLog(t, f, "timer", "spawn", "applied", "", "timer-handle")
	delivery := agentLog(t, f, "timer", "delivered", "applied", "", "{}")
	setNow(t, 15)
	a, err := readAgent(f.Store.DB, "timer")
	if err != nil {
		t.Fatal(err)
	}
	if ready, err := f.pollAgent(context.Background(), a); err != nil || !ready {
		t.Fatal(ready, err)
	}
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE actor='timer' AND kind='restart' AND json_extract(detail,'$.reason')='unconsumed' AND json_extract(detail,'$.delivery')=?", delivery)
}

func TestUnconsumedRefreshesStateAfterStatusRPC(t *testing.T) {
	for _, mutation := range []string{"last_hook='pre_tool',last_hook_at='2026-11-05T00:15:00Z'", "handle='replacement',spawn_gen=1"} {
		t.Run(mutation, func(t *testing.T) {
			f := idleSessionFixture(t, "worker")
			deliverSessionMessage(t, f, "pending message")
			setNow(t, 15)
			dir := t.TempDir()
			started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
			t.Setenv("JAX_STATUS_STARTED", started)
			t.Setenv("JAX_STATUS_RELEASE", release)
			script := `#!/bin/sh
cat >/dev/null
if [ "$1" = status ];then
 : > "$JAX_STATUS_STARTED"
 while [ ! -e "$JAX_STATUS_RELEASE" ];do sleep .01;done
 printf '{"state":"idle"}'
else
 printf '{}'
fi
`
			if err := os.WriteFile(filepath.Join(dir, "jax-runtime-live"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			defer os.WriteFile(release, nil, 0600)
			a, err := readAgent(f.Store.DB, "worker-1")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			type result struct {
				ready bool
				err   error
			}
			done := make(chan result, 1)
			go func() {
				ready, err := f.pollAgent(ctx, a)
				done <- result{ready, err}
			}()
			deadline := time.Now().Add(3 * time.Second)
			for {
				if _, err := os.Stat(started); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("status did not reach barrier")
				}
				time.Sleep(5 * time.Millisecond)
			}
			execState(t, f, "UPDATE agent SET "+mutation+" WHERE name='worker-1'")
			if err := os.WriteFile(release, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if got := <-done; got.err != nil || got.ready {
				t.Fatal(got)
			}
			wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='restart'")
		})
	}
}
