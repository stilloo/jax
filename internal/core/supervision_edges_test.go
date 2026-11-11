package core

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stilloo/jax/internal/store"
	"github.com/stilloo/jax/internal/trust"
)

func execState(t *testing.T, f Factory, query string, args ...any) {
	t.Helper()
	if _, err := f.Store.DB.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}
func wantState(t *testing.T, f Factory, want, query string, args ...any) {
	t.Helper()
	if got := specValue(t, f.Store.DB, query, args...); got != want {
		t.Fatalf("%s: got %s, want %s", query, got, want)
	}
}
func TestHumanCyclesDoNotCountAsRestarts(t *testing.T) {
	for _, whole := range []bool{false, true} {
		t.Run(fmt.Sprint(whole), func(t *testing.T) {
			f := liveRuntime(t, ticketFixture(t))
			human := Actor{"human", "human"}
			agentsPass(t, f)
			for i := 0; i < 4; i++ {
				stop, start, name := "stop", "start", "worker-1"
				if whole {
					stop, start, name = "down", "up", ""
				}
				control(t, f, human, stop, name, "")
				wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='restart'")
				control(t, f, human, start, name, "")
				agentsPass(t, f)
			}
			wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='dead'")
			wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='restart'")
			if calls(t, "spawn") < 5 {
				t.Fatal("human cycles suppressed a spawn")
			}
		})
	}
}
func TestReplacementDoesNotUsePriorSessionHook(t *testing.T) {
	f := liveRuntime(t, inProgressFixture(t))
	setNow(t, 2)
	execState(t, f, "UPDATE agent SET last_hook='pre_tool',last_hook_at='2026-11-05T00:01:00Z',stop_for='T-1/c1:lost' WHERE name='worker-1'")
	t.Setenv("JAX_LIVE_STATE", "exited")
	agentsPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM agent WHERE name='worker-1' AND (last_hook IS NOT NULL OR last_hook_at IS NOT NULL)")
	if err := f.passStops(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls(t, "stop") != 0 {
		t.Fatal("stopped the fresh session")
	}
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='restart'")
	wantState(t, f, "0", "SELECT json_extract(detail,'$.stopped') FROM log WHERE kind='stop'")
}
func TestHookActivityRequiresCurrentSessionTimestamp(t *testing.T) {
	for _, hook := range []string{"post_tool", "pre_tool"} {
		t.Run(hook, func(t *testing.T) {
			f := liveRuntime(t, inProgressFixture(t))
			setNow(t, 10)
			state := "idle"
			if hook == "pre_tool" {
				state = "unsupported"
			}
			execState(t, f, "UPDATE agent SET last_state=?,spawned_at='2026-11-05T00:10:00Z',last_hook=?,last_hook_at='2026-11-05T00:10:00Z',stop_for='T-1/c1:lost' WHERE name='worker-1'", state, hook)
			if err := f.passStops(context.Background()); err != nil {
				t.Fatal(err)
			}
			if calls(t, "stop") != 0 {
				t.Fatal("equal timestamp treated as current-session hook")
			}
		})
	}
}
func TestHooklessReplacementReportsDeadAtOrdinaryLimit(t *testing.T) {
	f := liveRuntime(t, inProgressFixture(t))
	execState(t, f, "UPDATE agent SET last_hook='pre_tool' WHERE name='worker-1'")
	t.Setenv("JAX_LIVE_STATE", "exited")
	setNow(t, 120)
	agentsPass(t, f)
	t.Setenv("JAX_LIVE_STATE", "working")
	setNow(t, 135)
	agentsPass(t, f)
	if calls(t, "spawn") != 1 {
		t.Fatal("hung at exact boundary")
	}
	setNow(t, 136)
	agentsPass(t, f)
	if calls(t, "spawn") != 1 {
		t.Fatal("hookless replacement restarted")
	}
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE body='worker-1 silent since spawn'")
}
func TestSilentRestartClockBeginsAtReplacementSpawn(t *testing.T) {
	f := liveRuntime(t, inProgressFixture(t))
	setNow(t, 16)
	t.Setenv("JAX_LIVE_SPAWN_FAIL", "1")
	agentsPass(t, f)
	t.Setenv("JAX_LIVE_SPAWN_FAIL", "")
	setNow(t, 32)
	agentsPass(t, f)
	t.Setenv("JAX_LIVE_STATE", "working")
	for _, minute := range []int{33, 47} {
		setNow(t, minute)
		agentsPass(t, f)
		wantState(t, f, "0", "SELECT count(*) FROM item WHERE body='worker-1 silent since spawn'")
	}
	setNow(t, 48)
	agentsPass(t, f)
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE body='worker-1 silent since spawn'")
}
func TestBudgetUsesConsecutivePassStarts(t *testing.T) {
	f := inProgressFixture(t)
	runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "last_pass_at", "2026-11-05T00:00:00Z") })
	for _, tc := range []struct{ start, finish int }{{2, 3}, {5, 5}} {
		setNow(t, tc.start)
		w, err := f.beginPass(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		f.window = &w
		setNow(t, tc.finish)
		if err := f.passBudgets(context.Background()); err != nil {
			t.Fatal(err)
		}
		runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "last_pass_at", tx.At()) })
		f.window = nil
	}
	wantState(t, f, "300", "SELECT active_s FROM ticket WHERE id='T-1'")
	wantState(t, f, "2026-11-05T00:05:00Z", "SELECT value FROM kv WHERE key='last_active_at'")
}
func TestWakeRestartsNudgeCooldown(t *testing.T) {
	f := liveRuntime(t, assignedFixture(t))
	execState(t, f, "UPDATE agent SET last_state='idle',nudged_at='2026-11-05T00:00:00Z'")
	runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "last_wake_at", "2026-11-05T01:00:00Z") })
	for _, minute := range []int{62, 74, 76} {
		setNow(t, minute)
		if err := f.passNudges(context.Background()); err != nil {
			t.Fatal(err)
		}
		want := "1"
		if minute == 76 {
			want = "2"
		}
		wantState(t, f, want, "SELECT count(*) FROM outbox WHERE text LIKE 'T-1 assigned,%'")
	}
}
func aliveProgress(t *testing.T, f Factory, minute int) {
	t.Helper()
	setNow(t, minute)
	execState(t, f, "UPDATE agent SET last_hook_at=? WHERE name='worker-1'", time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC).Add(time.Duration(minute)*time.Minute).Format(time.RFC3339))
	if err := f.passProgress(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func TestProgressHeadReuseStartsNewPushPeriod(t *testing.T) {
	f := inProgressFixture(t)
	for i, head := range []string{"A", "B", "A"} {
		minute := i * 62
		at := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC).Add(time.Duration(minute) * time.Minute).Format(time.RFC3339)
		execState(t, f, "UPDATE assignment SET last_push_sha=?,last_push_at=? WHERE ticket='T-1'", head, at)
		aliveProgress(t, f, minute+61)
	}
	wantState(t, f, "3", "SELECT count(*) FROM log WHERE kind='progress_asked'")
}
func TestLateRequestDoesNotCancelDueProgressEscalation(t *testing.T) {
	for _, minute := range []int{120, 122} {
		t.Run(fmt.Sprint(minute), func(t *testing.T) {
			f := inProgressFixture(t)
			aliveProgress(t, f, 61)
			setNow(t, minute)
			_, err := f.Store.Write(context.Background(), store.Request{Actor: "worker-1", Command: "req start", Ticket: "T-1", Claim: 1}, func(tx *store.Tx) (string, error) {
				return f.Request(tx, Actor{"worker-1", "worker"}, "start", "T-1", RequestArgs{Claim: 1})
			})
			if err != nil {
				t.Fatal(err)
			}
			aliveProgress(t, f, 123)
			want := "0"
			if minute == 122 {
				want = "1"
			}
			wantState(t, f, want, "SELECT count(*) FROM item WHERE body='T-1: no progress for 2 h'")
		})
	}
}
func heldTrust(t *testing.T, f Factory) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := trust.Ensure("codex", []string{f.Worktree("T-1", 1)}, f.Store.Key, map[string]string{"CODEX_HOME": filepath.Dir(p)}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(p)
	if err != nil || !strings.Contains(string(data), "trust_level") {
		t.Fatal("fixture did not hold trust", err)
	}
	return p
}
func TestDownTrustReleaseSurvivesDiscardedEffectsAndReplay(t *testing.T) {
	for _, replay := range []bool{false, true} {
		t.Run(fmt.Sprint(replay), func(t *testing.T) {
			f := liveRuntime(t, ticketFixture(t))
			agentsPass(t, f)
			p := heldTrust(t, f)
			req := store.Request{Actor: "human", Command: "down", RID: "down-crash"}
			apply := func(tx *store.Tx) (string, error) { return f.Control(tx, Actor{"human", "human"}, "down", "") }
			r, err := f.Store.Write(context.Background(), req, apply)
			if err != nil {
				t.Fatal(err)
			}
			_ = r
			if replay {
				r, err = f.Store.Write(context.Background(), req, apply)
				if err != nil || !r.Replayed {
					t.Fatal(err)
				}
				f.AfterCommit(context.Background(), req, r.Effects)
			} else {
				agentsPass(t, f)
			}
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), "trust_level") {
				t.Fatal("trust release lost after commit")
			}
			wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='trust_release'")
		})
	}
}
func TestTrustReleaseWaitsForAllAgentsStopped(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	agentsPass(t, f)
	p := heldTrust(t, f)
	execState(t, f, "UPDATE agent SET desired='stopped';INSERT INTO agent(name,desired) VALUES('worker-2','running')")
	runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "trust_release", f.Store.Key) })
	if err := f.releaseTrust(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(p)
	if !strings.Contains(string(data), "trust_level") {
		t.Fatal("released running agent trust")
	}
	wantState(t, f, "1", "SELECT count(*) FROM kv WHERE key='trust_release'")
	execState(t, f, "UPDATE agent SET desired='stopped'")
	agentsPass(t, f)
	data, _ = os.ReadFile(p)
	if strings.Contains(string(data), "trust_level") {
		t.Fatal("pending release not retried")
	}
}
func TestStaleHumanStopEffectAfterStartIsIgnored(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	agentsPass(t, f)
	req := store.Request{Actor: "human", Command: "stop"}
	r, err := f.Store.Write(context.Background(), req, func(tx *store.Tx) (string, error) { return f.Control(tx, Actor{"human", "human"}, "stop", "worker-1") })
	if err != nil {
		t.Fatal(err)
	}
	control(t, f, Actor{"human", "human"}, "start", "worker-1", "")
	f.AfterCommit(context.Background(), req, r.Effects)
	if calls(t, "stop") != 0 {
		t.Fatal("stale stop effect executed")
	}
	wantState(t, f, "1", "SELECT count(*) FROM agent WHERE handle IS NOT NULL")
}
func TestStopForWithoutHandleDoesNotCallRuntime(t *testing.T) {
	f := liveRuntime(t, assignedFixture(t))
	execState(t, f, "UPDATE agent SET stop_for='T-1/c1:lost',last_state='working',handle=NULL WHERE name='worker-1'")
	if err := f.passStops(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls(t, "stop") != 0 {
		t.Fatal("empty handle stopped")
	}
	wantState(t, f, "0", "SELECT count(*) FROM agent WHERE stop_for IS NOT NULL")
}
func TestHookOlderThanTwoMinutesIsInactive(t *testing.T) {
	f := liveRuntime(t, inProgressFixture(t))
	setNow(t, 10)
	execState(t, f, "UPDATE agent SET last_state='idle',last_hook_at='2026-11-05T00:07:59Z',stop_for='T-1/c1:lost' WHERE name='worker-1'")
	if err := f.passStops(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls(t, "stop") != 0 {
		t.Fatal("old hook active")
	}
}
func TestAssignedTicketIsNotHungEligible(t *testing.T) {
	f := liveRuntime(t, assignedFixture(t))
	execState(t, f, "UPDATE agent SET handle='live',spawned_at='2026-11-05T00:00:00Z',last_hook_at='2026-11-05T00:00:00Z',last_hook='stop' WHERE name='worker-1'")
	setNow(t, 200)
	agentsPass(t, f)
	if calls(t, "stop") != 0 || calls(t, "spawn") != 0 {
		t.Fatal("assigned work treated as hung")
	}
}
func TestExactMessageDeadlineDoesNotExpire(t *testing.T) {
	f := ticketFixture(t)
	runBookkeep(t, f, f.EnsureAgents)
	execState(t, f, "INSERT INTO message(id,at,sender,recipient,body,expect_by) VALUES('M-1','old','worker-1','worker-2','question','2026-11-05T00:00:00Z')")
	if err := f.passMessages(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "0", "SELECT count(*) FROM outbox")
}
func TestDispatcherWithNoUnseenItemsDoesNotRing(t *testing.T) {
	f := ticketFixture(t)
	runBookkeep(t, f, f.EnsureAgents)
	if err := f.passDispatcher(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "0", "SELECT count(*) FROM outbox")
}

func TestHumanStopCompletionDoesNotBecomeAutomaticRestart(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	agentsPass(t, f)
	var handle string
	if err := f.Store.DB.QueryRow("SELECT handle FROM agent WHERE name='worker-1'").Scan(&handle); err != nil {
		t.Fatal(err)
	}
	runBookkeep(t, f, func(tx *store.Tx) error { _, err := clearHandle(tx, "worker-1", handle, "human"); return err })
	agentsPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='restart'")
}

func TestStoppedAgentConfirmedExitDoesNotReserveRestart(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	agentsPass(t, f)
	execState(t, f, "UPDATE agent SET desired='stopped' WHERE name='worker-1'")
	t.Setenv("JAX_LIVE_STATE", "exited")
	agentsPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='restart'")
	control(t, f, Actor{"human", "human"}, "start", "worker-1", "")
	agentsPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='restart'")
}
