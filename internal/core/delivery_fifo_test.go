package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/stilloo/jax/contract"
	"github.com/stilloo/jax/internal/store"
)

func queueDoorbell(t *testing.T, f Factory, agent, text, gate, ticket string) int64 {
	t.Helper()
	runBookkeep(t, f, func(tx *store.Tx) error { return tx.Outbox(agent, text, gate, ticket) })
	var id int64
	if err := f.Store.DB.QueryRow("SELECT MAX(id) FROM outbox").Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func probeDoorbells(t *testing.T, path string) []contract.DoorbellReq {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var bells []contract.DoorbellReq
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var bell contract.DoorbellReq
		if err := json.Unmarshal([]byte(line), &bell); err != nil {
			t.Fatal(err)
		}
		bells = append(bells, bell)
	}
	return bells
}

func TestPendingRolePrecedesHumanAssignmentDelivery(t *testing.T) {
	f := remoteFactory(t)
	log := runtimeProbe(t)
	runBookkeep(t, f, f.EnsureAgents)
	execState(t, f, "UPDATE agent SET handle='h1' WHERE name='worker-1'")
	queueDoorbell(t, f, "worker-1", "You are worker-1 in jax. Read worker.md", "", "")
	r := assignTicket(t, f, "T-1", "worker-1")
	if warnings := f.AfterCommit(context.Background(), store.Request{Actor: "human/terminal", Command: "assign"}, r.Effects); len(warnings) != 0 {
		t.Fatal(warnings)
	}
	bells := probeDoorbells(t, log)
	if len(bells) != 2 || !strings.HasPrefix(bells[0].Text, "You are worker-1") || !strings.HasPrefix(bells[1].Text, "T-1 assigned,") {
		t.Fatal(bells)
	}
}

func TestFailedRoleHoldsReplayUntilRepair(t *testing.T) {
	f := liveRuntime(t, remoteFactory(t))
	agentsPass(t, f)
	r := assignTicket(t, f, "T-1", "worker-1")
	if warnings := f.AfterCommit(context.Background(), store.Request{Actor: "dispatcher", Command: "assign"}, r.Effects); len(warnings) != 0 {
		t.Fatal(warnings)
	}
	before := calls(t, "doorbell")
	t.Setenv("JAX_LIVE_STATE", "exited")
	t.Setenv("JAX_LIVE_DOORBELL_FAIL", "1")
	warnings, err := f.passAgents(context.Background())
	if err != nil || len(warnings) != 1 {
		t.Fatal(warnings, err)
	}
	if calls(t, "doorbell") != before+1 {
		t.Fatal("replay bypassed failed role", calls(t, "doorbell"), before)
	}
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text LIKE 'You are %' AND delivered_at IS NULL AND attempts=1")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text LIKE 'T-1 assigned,%' AND delivered_at IS NULL AND attempts=0")
	t.Setenv("JAX_LIVE_DOORBELL_FAIL", "")
	if err := f.passRepairs(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls(t, "doorbell") != before+3 {
		t.Fatal("repair did not deliver both rows")
	}
	wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE delivered_at IS NULL")
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='delivered' AND ticket='T-1' AND id>(SELECT MAX(id) FROM log WHERE kind='delivered' AND ticket IS NULL)")
}

func TestGatedDoorbellHoldsSendButNotAnotherAgent(t *testing.T) {
	f := remoteFactory(t)
	log := runtimeProbe(t)
	runBookkeep(t, f, f.EnsureAgents)
	execState(t, f, "UPDATE agent SET handle=name")
	queueDoorbell(t, f, "worker-1", "gated", "T-1/c1", "T-1")
	for _, name := range []string{"worker-1", "worker-2"} {
		r := ticketWrite(t, f, "dispatcher", "send", func(tx *store.Tx) (string, error) {
			return f.Send(tx, Actor{"dispatcher", "dispatcher"}, name, "hello", SendArgs{})
		}, 0)
		if warnings := f.AfterCommit(context.Background(), store.Request{Actor: "dispatcher", Command: "send"}, r.Effects); len(warnings) != 0 {
			t.Fatal(warnings)
		}
	}
	bells := probeDoorbells(t, log)
	if len(bells) != 1 || bells[0].Handle != "worker-2" {
		t.Fatal(bells)
	}
	wantState(t, f, "2", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND delivered_at IS NULL AND attempts=0")
	path := f.Worktree("T-1", 1)
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, ".git"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.passRepairs(context.Background()); err != nil {
		t.Fatal(err)
	}
	bells = probeDoorbells(t, log)
	if len(bells) != 3 || bells[1].Text != "gated" || !strings.HasPrefix(bells[2].Text, "M-1 from dispatcher") {
		t.Fatal(bells)
	}
}

func TestLockedPredecessorHoldsLaterDoorbell(t *testing.T) {
	f := ticketFixture(t)
	log := runtimeProbe(t)
	runBookkeep(t, f, f.EnsureAgents)
	execState(t, f, "UPDATE agent SET handle='h1' WHERE name='worker-1'")
	first := queueDoorbell(t, f, "worker-1", "first", "", "")
	last := queueDoorbell(t, f, "worker-1", "last", "", "")
	dir := filepath.Join(filepath.Dir(f.Store.Path), "outbox-locks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(dir, strconv.FormatInt(first, 10)), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if err := f.deliver(context.Background(), store.Request{Actor: "pass", Command: "repair"}, last); err != nil {
		t.Fatal(err)
	}
	if bells := probeDoorbells(t, log); len(bells) != 0 {
		t.Fatal("locked predecessor bypassed", bells)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := f.passRepairs(context.Background()); err != nil {
		t.Fatal(err)
	}
	bells := probeDoorbells(t, log)
	if len(bells) != 2 || bells[0].Text != "first" || bells[1].Text != "last" {
		t.Fatal(bells)
	}
}

func TestRepairStopsAtFirstFailurePerAgent(t *testing.T) {
	f := ticketFixture(t)
	log := runtimeProbe(t)
	runBookkeep(t, f, f.EnsureAgents)
	execState(t, f, "UPDATE agent SET handle=name")
	queueDoorbell(t, f, "worker-1", "first", "", "")
	queueDoorbell(t, f, "worker-1", "last", "", "")
	queueDoorbell(t, f, "worker-2", "independent", "", "")
	t.Setenv("JAX_TEST_RUNTIME_FAIL", "1")
	if err := f.passRepairs(context.Background()); err != nil {
		t.Fatal(err)
	}
	bells := probeDoorbells(t, log)
	if len(bells) != 2 || bells[0].Text != "first" || bells[1].Text != "independent" {
		t.Fatal(bells)
	}
	wantState(t, f, "0", "SELECT attempts FROM outbox WHERE text='last'")
}

func TestExhaustedPredecessorHoldsLaterDoorbellUntilRestart(t *testing.T) {
	f := ticketFixture(t)
	log := runtimeProbe(t)
	runBookkeep(t, f, f.EnsureAgents)
	execState(t, f, "UPDATE agent SET handle='h1' WHERE name='worker-1'")
	queueDoorbell(t, f, "worker-1", "first", "", "")
	queueDoorbell(t, f, "worker-1", "last", "", "")
	execState(t, f, "UPDATE outbox SET attempts=4 WHERE text='first'")
	t.Setenv("JAX_TEST_RUNTIME_FAIL", "1")
	if err := f.passRepairs(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "0", "SELECT attempts FROM outbox WHERE text='last'")
	t.Setenv("JAX_TEST_RUNTIME_FAIL", "")
	if err := f.passRepairs(context.Background()); err != nil {
		t.Fatal(err)
	}
	bells := probeDoorbells(t, log)
	if len(bells) != 1 || bells[0].Text != "first" {
		t.Fatal(bells)
	}
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text='first' AND delivered_at IS NULL AND attempts=5")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text='last' AND delivered_at IS NULL AND attempts=0")
}

func TestDeletedRoleEffectDoesNotBlockCurrentRole(t *testing.T) {
	f := ticketFixture(t)
	log := runtimeProbe(t)
	runBookkeep(t, f, f.EnsureAgents)
	execState(t, f, "UPDATE agent SET handle='h1' WHERE name='worker-1'")
	old := queueDoorbell(t, f, "worker-1", "old role", "", "")
	current := queueDoorbell(t, f, "worker-1", "current role", "", "")
	execState(t, f, "DELETE FROM outbox WHERE id="+strconv.FormatInt(old, 10))
	effects := []store.Effect{{Kind: "outbox", OutboxID: old}, {Kind: "outbox", OutboxID: current}}
	if warnings := f.AfterCommit(context.Background(), store.Request{Actor: "pass"}, effects); len(warnings) != 0 {
		t.Fatal(warnings)
	}
	bells := probeDoorbells(t, log)
	if len(bells) != 1 || bells[0].Text != "current role" {
		t.Fatal(bells)
	}
}

func TestDeliveredRowNeedsNoSecondAttempt(t *testing.T) {
	f := ticketFixture(t)
	log := runtimeProbe(t)
	runBookkeep(t, f, f.EnsureAgents)
	id := queueDoorbell(t, f, "worker-1", "already delivered", "", "")
	execState(t, f, "UPDATE outbox SET delivered_at='old'")
	delivered, err := f.deliverOne(context.Background(), store.Request{Actor: "pass"}, id)
	if err != nil || !delivered || len(probeDoorbells(t, log)) != 0 {
		t.Fatal(delivered, err)
	}
}

func TestSendBeforeSpawnFollowsRoleDoorbell(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	runBookkeep(t, f, f.EnsureAgents)
	r := ticketWrite(t, f, "human/terminal", "send", func(tx *store.Tx) (string, error) {
		return f.Send(tx, Actor{"human/terminal", "human"}, "worker-1", "new idea", SendArgs{})
	}, 0)
	if warnings := f.AfterCommit(context.Background(), store.Request{Actor: "human/terminal", Command: "send"}, r.Effects); len(warnings) != 0 {
		t.Fatal(warnings)
	}
	if calls(t, "doorbell") != 0 {
		t.Fatal("message delivered before spawn")
	}
	agentsPass(t, f)
	if err := f.passRepairs(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(os.Getenv("JAX_LIVE_CALLS"))
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "doorbell ") {
			var bell contract.DoorbellReq
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "doorbell ")), &bell); err != nil {
				t.Fatal(err)
			}
			texts = append(texts, bell.Text)
		}
	}
	if len(texts) != 2 || !strings.HasPrefix(texts[0], "You are worker-1 in jax.") || !strings.HasPrefix(texts[1], "M-1 from human/terminal") {
		t.Fatal(texts)
	}
}

func TestRolePrecedesOlderMessagesThroughDeliveryEntrypoints(t *testing.T) {
	for _, entry := range []string{"repair", "send"} {
		for _, barrier := range []string{"ready", "failed", "held", "exhausted"} {
			t.Run(entry+"/"+barrier, func(t *testing.T) {
				f := ticketFixture(t)
				log := runtimeProbe(t)
				runBookkeep(t, f, f.EnsureAgents)
				execState(t, f, "UPDATE agent SET handle=name")
				queueDoorbell(t, f, "worker-1", "older message", "", "")
				role := queueDoorbell(t, f, "worker-1", "You are worker-1 in jax. Read worker.md", "", "")
				switch barrier {
				case "failed":
					t.Setenv("JAX_TEST_RUNTIME_FAIL", "1")
				case "held":
					execState(t, f, "UPDATE outbox SET needs_worktree='T-1/c1' WHERE id="+strconv.FormatInt(role, 10))
				case "exhausted":
					execState(t, f, "UPDATE outbox SET attempts=5 WHERE id="+strconv.FormatInt(role, 10))
				}
				if entry == "repair" {
					queueDoorbell(t, f, "worker-1", "newer message", "", "")
					if err := f.passRepairs(context.Background()); err != nil {
						t.Fatal(err)
					}
				} else {
					r := ticketWrite(t, f, "human/terminal", "send", func(tx *store.Tx) (string, error) {
						return f.Send(tx, Actor{"human/terminal", "human"}, "worker-1", "context", SendArgs{})
					}, 0)
					warnings := f.AfterCommit(context.Background(), store.Request{Actor: "human/terminal", Command: "send"}, r.Effects)
					want := 0
					if barrier == "failed" {
						want = 1
					}
					if len(warnings) != want {
						t.Fatal(warnings)
					}
				}
				bells := probeDoorbells(t, log)
				if barrier == "ready" {
					if len(bells) != 3 || !strings.HasPrefix(bells[0].Text, "You are worker-1 in jax.") || bells[1].Text != "older message" || (bells[2].Text != "newer message" && !strings.HasPrefix(bells[2].Text, "M-1 from human/terminal")) {
						t.Fatal(bells)
					}
				} else {
					want := 0
					if barrier == "failed" {
						want = 1
					}
					if len(bells) != want || (want == 1 && !strings.HasPrefix(bells[0].Text, "You are worker-1 in jax.")) {
						t.Fatal(bells)
					}
					wantState(t, f, "2", "SELECT count(*) FROM outbox WHERE id<>? AND delivered_at IS NULL AND attempts=0", role)
				}
			})
		}
	}
}

func TestRestartPendingHoldsDeliveryUntilCleared(t *testing.T) {
	for _, entry := range []string{"repair", "send", "one"} {
		t.Run(entry, func(t *testing.T) {
			f := ticketFixture(t)
			log := runtimeProbe(t)
			runBookkeep(t, f, f.EnsureAgents)
			execState(t, f, "UPDATE agent SET handle=name")
			role := queueDoorbell(t, f, "worker-1", "You are worker-1 in jax. Read worker.md", "", "")
			runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "restart_pending:worker-1", "") })
			r := ticketWrite(t, f, "human/terminal", "send", func(tx *store.Tx) (string, error) {
				return f.Send(tx, Actor{"human/terminal", "human"}, "worker-1", "next idea", SendArgs{})
			}, 0)
			execState(t, f, "UPDATE outbox SET attempts=2 WHERE id="+strconv.FormatInt(role, 10))
			for i := 0; i < 2; i++ {
				switch entry {
				case "repair":
					if err := f.passRepairs(context.Background()); err != nil {
						t.Fatal(err)
					}
				case "send":
					if warnings := f.AfterCommit(context.Background(), store.Request{Actor: "human/terminal", Command: "send"}, r.Effects); len(warnings) != 0 {
						t.Fatal(warnings)
					}
				case "one":
					if delivered, err := f.deliverOne(context.Background(), store.Request{Actor: "pass"}, role); err != nil || delivered {
						t.Fatal(delivered, err)
					}
				}
			}
			if bells := probeDoorbells(t, log); len(bells) != 0 {
				t.Fatal("restart hold delivered rows", bells)
			}
			wantState(t, f, "2", "SELECT attempts FROM outbox WHERE id=?", role)
			wantState(t, f, "2", "SELECT count(*) FROM outbox WHERE delivered_at IS NULL")
			wantState(t, f, "0", "SELECT attempts FROM outbox WHERE id<>?", role)
			wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind IN ('delivering','delivered','side_effect')")
			queueDoorbell(t, f, "worker-2", "independent", "", "")
			if err := f.passRepairs(context.Background()); err != nil {
				t.Fatal(err)
			}
			if bells := probeDoorbells(t, log); len(bells) != 1 || bells[0].Handle != "worker-2" {
				t.Fatal(bells)
			}
			execState(t, f, "DELETE FROM kv WHERE key='restart_pending:worker-1'")
			if err := f.passRepairs(context.Background()); err != nil {
				t.Fatal(err)
			}
			bells := probeDoorbells(t, log)
			if len(bells) != 3 || !strings.HasPrefix(bells[1].Text, "You are worker-1 in jax.") || !strings.HasPrefix(bells[2].Text, "M-1 from human/terminal") {
				t.Fatal(bells)
			}
			wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE delivered_at IS NULL")
			wantState(t, f, "2", "SELECT attempts FROM outbox WHERE id=?", role)
		})
	}
}
