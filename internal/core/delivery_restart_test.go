package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stilloo/jax/contract"
	"github.com/stilloo/jax/internal/store"
)

func deliveryRestartFixture(t *testing.T) Factory {
	t.Helper()
	f := liveRuntime(t, assignedFixture(t))
	execState(t, f, "UPDATE agent SET handle='frozen',spawned_at='2026-11-05T00:00:00Z',last_hook='prompt',last_hook_at='2026-11-05T00:00:00Z' WHERE name='worker-1'")
	execState(t, f, "UPDATE outbox SET needs_worktree=NULL,attempts=5")
	return f
}

func TestDeliveryGiveUpRestartsAndReplaysInOrder(t *testing.T) {
	f := deliveryRestartFixture(t)
	execState(t, f, "INSERT INTO outbox(agent,text,created_at,attempts) VALUES('worker-1','second','now',3),('worker-2','other agent','now',5)")
	execState(t, f, "INSERT INTO outbox(agent,text,created_at,attempts,delivered_at) VALUES('worker-1','already delivered','now',2,'before')")
	var second int64
	if err := f.Store.DB.QueryRow("SELECT id FROM outbox WHERE text='second'").Scan(&second); err != nil {
		t.Fatal(err)
	}
	if delivered, err := f.deliverThrough(context.Background(), store.Request{Actor: "pass", Command: "repair"}, second); err != nil || delivered || calls(t, "doorbell") != 0 {
		t.Fatalf("later row bypassed give-up: delivered=%v err=%v", delivered, err)
	}
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='restart' AND actor='worker-1' AND json_extract(detail,'$.reason')='delivery'")
	wantState(t, f, "1", "SELECT spawn_gen FROM agent WHERE name='worker-1'")
	wantState(t, f, "1", "SELECT restarts FROM agent WHERE name='worker-1'")
	wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND delivered_at IS NULL")
	wantState(t, f, "0", "SELECT attempts FROM outbox WHERE text='second'")
	wantState(t, f, "0", "SELECT attempts FROM outbox WHERE ticket='T-1'")
	wantState(t, f, "5", "SELECT attempts FROM outbox WHERE agent='worker-2'")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='worker-2' AND delivered_at IS NULL")
	wantState(t, f, "2", "SELECT attempts FROM outbox WHERE text='already delivered'")
	wantState(t, f, "assigned", "SELECT status FROM ticket WHERE id='T-1'")
	if calls(t, "stop") != 1 || calls(t, "spawn") != 1 {
		t.Fatal("missing stop/spawn", calls(t, "stop"), calls(t, "spawn"))
	}
	data, err := os.ReadFile(os.Getenv("JAX_LIVE_CALLS"))
	if err != nil {
		t.Fatal(err)
	}
	var bells []contract.DoorbellReq
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "stop ") && !strings.Contains(line, `"handle":"frozen"`) {
			t.Fatal(line)
		}
		if strings.HasPrefix(line, "doorbell ") {
			var bell contract.DoorbellReq
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "doorbell ")), &bell); err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(bell.Handle, "-g1") {
				t.Fatal("delivered to old session", line)
			}
			bells = append(bells, bell)
		}
	}
	if len(bells) != 3 || !strings.HasPrefix(bells[0].Text, "T-1 assigned") || bells[1].Text != "second" || !strings.HasPrefix(bells[2].Text, "You are worker-1") {
		t.Fatalf("out-of-order replay: %+v", bells)
	}
	for round := 2; round <= 3; round++ {
		execState(t, f, fmt.Sprintf("INSERT INTO outbox(agent,text,created_at,attempts) VALUES('worker-1','give up %d','now',5)", round))
		agentsPass(t, f)
	}
	agentsPass(t, f)
	wantState(t, f, "2", "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='delivery'")
	wantState(t, f, "2", "SELECT spawn_gen FROM agent WHERE name='worker-1'")
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='dead' AND actor='worker-1' AND json_extract(detail,'$.reason')='restart_limit'")
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='dead' AND body='worker-1 restarted 3 times in an hour'")
	wantState(t, f, "5", "SELECT attempts FROM outbox WHERE text='give up 3'")
	if calls(t, "stop") != 2 || calls(t, "spawn") != 2 {
		t.Fatal("delivery restarts bypassed hourly cap")
	}
}

func TestDeliveryGiveUpGuards(t *testing.T) {
	for _, guard := range []string{"wake", "timer", "below-cap", "delivered", "other-agent", "stopped", "no-handle"} {
		t.Run(guard, func(t *testing.T) {
			f := deliveryRestartFixture(t)
			name := "worker-1"
			switch guard {
			case "wake":
				f = withWindow(t, f, 0, 0)
				f.window.Wake = true
			case "timer":
				execState(t, f, "UPDATE agent SET name='timer' WHERE name='worker-1';UPDATE outbox SET agent='timer'")
				name = "timer"
			case "below-cap":
				execState(t, f, "UPDATE outbox SET attempts=4")
			case "delivered":
				execState(t, f, "UPDATE outbox SET delivered_at='before'")
			case "other-agent":
				execState(t, f, "UPDATE outbox SET agent='worker-2'")
			case "stopped":
				execState(t, f, "UPDATE agent SET desired='stopped'")
			case "no-handle":
				execState(t, f, "UPDATE agent SET handle=NULL")
			}
			a, err := readAgent(f.Store.DB, name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.pollAgent(context.Background(), a); err != nil {
				t.Fatal(err)
			}
			wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='restart'")
			wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='stop' AND json_extract(detail,'$.reason')='delivery'")
			if guard != "stopped" && calls(t, "stop") != 0 {
				t.Fatal("guard stopped session")
			}
		})
	}
}

func TestDeliveryGiveUpFailedStopPreservesAttempts(t *testing.T) {
	f := deliveryRestartFixture(t)
	t.Setenv("JAX_LIVE_STOP_FAIL", "1")
	agentsPass(t, f)
	wantState(t, f, "frozen", "SELECT handle FROM agent WHERE name='worker-1'")
	wantState(t, f, "5", "SELECT attempts FROM outbox WHERE ticket='T-1'")
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='restart'")
	t.Setenv("JAX_LIVE_STOP_FAIL", "")
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='delivery'")
	wantState(t, f, "0", "SELECT attempts FROM outbox WHERE ticket='T-1'")
	if calls(t, "stop") != 2 || calls(t, "spawn") != 1 {
		t.Fatal("failed delivery stop was not retried")
	}
}

func TestOtherRestartsDoNotResetDeliveryAttempts(t *testing.T) {
	f := deliveryRestartFixture(t)
	if err := f.Store.Bookkeep(context.Background(), store.Request{Actor: "pass", Command: "test"}, func(tx *store.Tx) error {
		_, err := clearHandle(tx, "worker-1", "frozen", "exit")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "5", "SELECT attempts FROM outbox WHERE ticket='T-1'")
}

func TestDeliveryGiveUpAtOrAboveCap(t *testing.T) {
	for _, attempts := range []int{5, 6} {
		t.Run(fmt.Sprint(attempts), func(t *testing.T) {
			f := deliveryRestartFixture(t)
			execState(t, f, fmt.Sprintf("UPDATE outbox SET attempts=%d", attempts))
			agentsPass(t, f)
			wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='delivery'")
			wantState(t, f, "0", "SELECT attempts FROM outbox WHERE ticket='T-1'")
		})
	}
}
