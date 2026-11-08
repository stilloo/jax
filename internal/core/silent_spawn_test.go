package core

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func silentSpawnFixture(t *testing.T) Factory {
	t.Helper()
	f := liveRuntime(t, ticketFixture(t))
	t.Setenv("JAX_LIVE_STATE", "unsupported")
	agentsPass(t, f)
	return f
}
func silentCount(t *testing.T, f Factory, want string) {
	t.Helper()
	wantState(t, f, want, "SELECT count(*) FROM item WHERE kind='dead' AND body='worker-1 silent since spawn'")
	wantState(t, f, want, "SELECT count(*) FROM log WHERE kind='dead' AND actor='worker-1' AND json_extract(detail,'$.reason')='silent_spawn'")
}
func TestSilentSpawnThresholdAndDedupe(t *testing.T) {
	for _, ownership := range []string{"none", "assigned", "in_progress"} {
		t.Run(ownership, func(t *testing.T) {
			f := silentSpawnFixture(t)
			if ownership != "none" {
				addTickets(t, f)
				assignTicket(t, f, "T-1", "worker-1")
				if ownership == "in_progress" {
					request(t, f, "start", RequestArgs{Claim: 1}, 0)
				}
			}
			setNow(t, 15)
			agentsPass(t, f)
			silentCount(t, f, "0")
			setNow(t, 16)
			agentsPass(t, f)
			agentsPass(t, f)
			silentCount(t, f, "1")
			setNow(t, 120)
			agentsPass(t, f)
			silentCount(t, f, "1")
			wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='restart'")
			wantState(t, f, "unsupported", "SELECT last_state FROM agent WHERE name='worker-1'")
			if calls(t, "spawn") != 1 || calls(t, "stop") != 0 {
				t.Fatal("silent spawn was restarted")
			}
		})
	}
}
func TestSilentSpawnGuards(t *testing.T) {
	for _, guard := range []string{"hook", "stopped", "handle", "spawn time", "timer", "unconfigured", "wake", "floor", "hook arrived"} {
		t.Run(guard, func(t *testing.T) {
			f := silentSpawnFixture(t)
			f = withWindow(t, f, 16, 0)
			name := "worker-1"
			var stale agentRow
			switch guard {
			case "hook":
				execState(t, f, "UPDATE agent SET last_hook='pre_tool',last_hook_at='2026-11-05T00:00:00Z'")
			case "stopped":
				execState(t, f, "UPDATE agent SET desired='stopped'")
			case "handle":
				execState(t, f, "UPDATE agent SET handle=NULL")
			case "spawn time":
				execState(t, f, "UPDATE agent SET spawned_at=NULL")
			case "timer":
				execState(t, f, "UPDATE agent SET name='timer'")
				name = "timer"
			case "unconfigured":
				f.Config.Agents = nil
			case "wake":
				f.window.Wake = true
			case "floor":
				f.window.Floor = parsed("2026-11-05T00:15:00Z")
			case "hook arrived":
				var err error
				stale, err = readAgent(f.Store.DB, name)
				if err != nil {
					t.Fatal(err)
				}
				execState(t, f, "UPDATE agent SET last_hook='prompt',last_hook_at='2026-11-05T00:16:00Z'")
			}
			if guard == "unconfigured" {
				agentsPass(t, f)
			} else {
				a, err := readAgent(f.Store.DB, name)
				if err != nil {
					t.Fatal(err)
				}
				if guard == "hook arrived" {
					a = stale
				}
				restart, err := f.hung(context.Background(), a)
				if err != nil || restart {
					t.Fatalf("hung=%v %v", restart, err)
				}
			}
			wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='dead'")
		})
	}
}
func TestSilentSpawnRestartResetsClockAndDedupe(t *testing.T) {
	f := silentSpawnFixture(t)
	setNow(t, 16)
	agentsPass(t, f)
	silentCount(t, f, "1")
	t.Setenv("JAX_LIVE_STATE", "exited")
	setNow(t, 20)
	agentsPass(t, f)
	t.Setenv("JAX_LIVE_STATE", "unsupported")
	setNow(t, 35)
	agentsPass(t, f)
	silentCount(t, f, "1")
	setNow(t, 36)
	agentsPass(t, f)
	agentsPass(t, f)
	silentCount(t, f, "2")
	wantState(t, f, "2", "SELECT count(DISTINCT json_extract(detail,'$.generation')) FROM log WHERE kind='dead' AND json_extract(detail,'$.reason')='silent_spawn'")
	if calls(t, "spawn") != 2 || calls(t, "stop") != 0 {
		t.Fatal("unexpected restart")
	}
}
func TestSilentSpawnWakeFloorPersists(t *testing.T) {
	f := silentSpawnFixture(t)
	runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "last_pass_at", tx.At()) })
	setNow(t, 60)
	w, err := f.beginPass(context.Background())
	if err != nil || !w.Wake {
		t.Fatalf("wake=%v %v", w, err)
	}
	f.window = &w
	agentsPass(t, f)
	silentCount(t, f, "0")
	f.window = nil
	setNow(t, 75)
	agentsPass(t, f)
	silentCount(t, f, "0")
	setNow(t, 76)
	agentsPass(t, f)
	silentCount(t, f, "1")
}
func TestSilentSpawnItemAndDedupeAreAtomic(t *testing.T) {
	for _, table := range []string{"item", "log"} {
		t.Run(table, func(t *testing.T) {
			f := silentSpawnFixture(t)
			setNow(t, 16)
			condition := "NEW.kind='dead'"
			execState(t, f, "CREATE TRIGGER fail_silent BEFORE INSERT ON "+table+" WHEN "+condition+" BEGIN SELECT RAISE(ABORT,'silent failure');END")
			a, err := readAgent(f.Store.DB, "worker-1")
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.hung(context.Background(), a)
			var coded interface{ Code() int }
			if !errors.As(err, &coded) || coded.Code() != 1811 {
				t.Fatalf("expected SQLITE_CONSTRAINT_TRIGGER: %v", err)
			}
			silentCount(t, f, "0")
			execState(t, f, "DROP TRIGGER fail_silent")
			agentsPass(t, f)
			silentCount(t, f, "1")
		})
	}
}
func TestSilentSpawnReadFailures(t *testing.T) {
	for _, table := range []string{"kv", "agent", "log"} {
		t.Run(table, func(t *testing.T) {
			f := silentSpawnFixture(t)
			setNow(t, 16)
			a, err := readAgent(f.Store.DB, "worker-1")
			if err != nil {
				t.Fatal(err)
			}
			execState(t, f, "ALTER TABLE "+table+" RENAME TO hidden_table")
			_, err = f.hung(context.Background(), a)
			var coded interface{ Code() int }
			if !errors.As(err, &coded) || coded.Code() != 1 {
				t.Fatalf("expected SQLITE_ERROR: %v", err)
			}
		})
	}
}

func TestSilentSpawnDedupeIsPerAgent(t *testing.T) {
	f := silentSpawnFixture(t)
	f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "dispatcher", Role: "dispatcher", CLI: []string{"agent"}})
	agentsPass(t, f)
	setNow(t, 16)
	agentsPass(t, f)
	agentsPass(t, f)
	silentCount(t, f, "1")
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='dead' AND body='dispatcher silent since spawn'")
	wantState(t, f, "2", "SELECT count(*) FROM log WHERE kind='dead' AND json_extract(detail,'$.reason')='silent_spawn'")
}

func TestSilentSpawnDedupeQueryErrorReachesPass(t *testing.T) {
	f := silentSpawnFixture(t)
	setNow(t, 16)
	agentLog(t, f, "worker-1", "dead", "applied", "", "invalid JSON")
	_, err := f.passAgents(context.Background())
	var coded interface{ Code() int }
	if !errors.As(err, &coded) || coded.Code() != 1 || !strings.Contains(err.Error(), "malformed JSON") {
		t.Fatalf("expected malformed JSON dedupe query failure: %v", err)
	}
	wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='dead'")
	if calls(t, "spawn") != 1 || calls(t, "stop") != 0 {
		t.Fatal("query failure restarted agent")
	}
}
