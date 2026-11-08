package core

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func TestDoneRingsDispatcherForEachChangedCompletion(t *testing.T) {
	f := inProgressFixture(t)
	execState(t, f, "UPDATE agent SET family='claude' WHERE name='worker-1'")
	for i, tc := range []struct{ sha, ref string }{{"head", "17"}, {"head", "17"}, {"new-head", "17"}, {"new-head", "18"}} {
		r := request(t, f, "done", RequestArgs{Claim: 1, SHA: tc.sha, Ref: tc.ref}, 0)
		count := i + 1
		if i >= 1 {
			count--
		}
		wantState(t, f, strconv.Itoa(count), "SELECT count(*) FROM outbox WHERE agent='dispatcher' AND text LIKE 'T-1 done at %' AND ticket='T-1' AND needs_worktree IS NULL")
		if i == 1 && r.Result != "no-op" {
			t.Fatal(r)
		}
	}
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text='T-1 done at head (17); review it'")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text='T-1 done at new-head (17); review it'")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text='T-1 done at new-head (18); review it'")
}

func TestDoneNotificationFailureRollsBackCompletion(t *testing.T) {
	f := inProgressFixture(t)
	execState(t, f, "UPDATE agent SET family='claude' WHERE name='worker-1'; CREATE TRIGGER fail_done BEFORE INSERT ON outbox WHEN NEW.text LIKE '%; review it' BEGIN SELECT RAISE(ABORT,'notification failure');END")
	before := domainSnapshot(t, f.Store)
	_, err := f.Store.Write(context.Background(), store.Request{Actor: "worker-1", Command: "req done"}, func(tx *store.Tx) (string, error) {
		return f.Request(tx, Actor{"worker-1", "worker"}, "done", "T-1", RequestArgs{Claim: 1, Ref: "branch", SHA: "head"})
	})
	var coded interface{ Code() int }
	if !errors.As(err, &coded) || coded.Code() != 1811 || before != domainSnapshot(t, f.Store) {
		t.Fatal("notification failure changed completion", err)
	}
}

func TestDoneWithoutEffectiveDispatcherQueuesNothing(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(map[bool]string{false: "absent", true: "pending role"}[pending], func(t *testing.T) {
			f := inProgressFixture(t)
			execState(t, f, "UPDATE agent SET family='claude' WHERE name='worker-1'")
			f.Config.Agents = f.Config.Agents[:1]
			if pending {
				raw, _ := configBlock(f.Config.Agents[0])
				runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "agent_config:worker-1", raw) })
				f.Config.Agents[0].Role = "dispatcher"
			}
			before := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox")
			request(t, f, "done", RequestArgs{Claim: 1, SHA: "head", Ref: "branch"}, 0)
			wantState(t, f, before, "SELECT count(*) FROM outbox")
		})
	}
}
