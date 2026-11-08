package core

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stilloo/jax/internal/store"
)

func withWindow(t *testing.T, f Factory, minute, elapsed int) Factory {
	t.Helper()
	setNow(t, minute)
	now, err := f.Store.Clock.Now()
	if err != nil {
		t.Fatal(err)
	}
	f.window = &passWindow{At: now, Elapsed: int64(elapsed)}
	return f
}
func TestPassSleepBoundaryAndContinuingFloor(t *testing.T) {
	for _, seconds := range []int{360, 361} {
		t.Run(fmt.Sprint(seconds), func(t *testing.T) {
			f := ticketFixture(t)
			f.Config.PassEvery = "2m"
			runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "last_pass_at", "2026-11-05T00:00:00Z") })
			now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC).Add(time.Duration(seconds) * time.Second)
			t.Setenv("JAX_TEST_NOW", now.Format(time.RFC3339))
			w, err := f.beginPass(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if w.Wake != (seconds > 360) {
				t.Fatalf("wake=%v", w.Wake)
			}
			want := int64(seconds)
			if w.Wake {
				want = 0
			}
			if w.Elapsed != want {
				t.Fatal(w)
			}
			if w.Wake {
				if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='wake'"); got != "1" {
					t.Fatal(got)
				}
				if got := specValue(t, f.Store.DB, "SELECT value FROM kv WHERE key='last_wake_at'"); got != now.Format(time.RFC3339) {
					t.Fatal(got)
				}
				runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "last_pass_at", now.Format(time.RFC3339)) })
				setNow(t, 8)
				later, err := f.beginPass(context.Background())
				if err != nil || later.Wake || !later.Floor.Equal(now) {
					t.Fatalf("floor lost: %+v %v", later, err)
				}
			}
		})
	}
}
func TestSizeBudgetsOncePerReasonAndClaim(t *testing.T) {
	for _, tc := range []struct {
		size  string
		limit int
	}{{"s", 7200}, {"m", 14400}, {"l", 28800}} {
		t.Run(tc.size, func(t *testing.T) {
			t.Run("reaches_limit", func(t *testing.T) {
				f := inProgressFixture(t)
				if _, err := f.Store.DB.Exec("UPDATE ticket SET size=?,active_s=? WHERE id='T-1'", tc.size, tc.limit-1); err != nil {
					t.Fatal(err)
				}
				f = withWindow(t, f, 1, 1)
				if err := f.passBudgets(context.Background()); err != nil {
					t.Fatal(err)
				}
				if got := specValue(t, f.Store.DB, "SELECT active_s FROM ticket WHERE id='T-1'"); got != fmt.Sprint(tc.limit) {
					t.Fatal("one second must reach the exact budget", got)
				}
				if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE kind='over_time'"); got != "0" {
					t.Fatal("reaching the exact budget is allowed", got)
				}
			})
			f := inProgressFixture(t)
			if _, err := f.Store.DB.Exec("UPDATE ticket SET size=?,active_s=? WHERE id='T-1'", tc.size, tc.limit); err != nil {
				t.Fatal(err)
			}
			f = withWindow(t, f, 1, 0)
			if err := f.passBudgets(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE kind='over_time'"); got != "0" {
				t.Fatal("exact budget is allowed", got)
			}
			f = withWindow(t, f, 2, 1)
			for i := 0; i < 2; i++ {
				if err := f.passBudgets(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE kind='over_time' AND ticket='T-1' AND body=?", "T-1: over its "+tc.size+" budget"); got != "1" {
				t.Fatal(got)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='over_time' AND ticket='T-1' AND claim=1 AND json_extract(detail,'$.reason')='budget'"); got != "1" {
				t.Fatal(got)
			}
			if got := specValue(t, f.Store.DB, "SELECT active_s FROM ticket WHERE id='T-1'"); got != fmt.Sprint(tc.limit+1) {
				t.Fatal("time double counted", got)
			}
			assignTicket(t, f, "T-1", "worker-2")
			ticketWrite(t, f, "worker-2", "req start", func(tx *store.Tx) (string, error) {
				return f.Request(tx, Actor{"worker-2", "worker"}, "start", "T-1", RequestArgs{Claim: 2})
			}, 0)
			if _, err := f.Store.DB.Exec("UPDATE ticket SET active_s=? WHERE id='T-1'", tc.limit); err != nil {
				t.Fatal(err)
			}
			f = withWindow(t, f, 4, 1)
			if err := f.passBudgets(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE kind='over_time' AND ticket='T-1'"); got != "2" {
				t.Fatal("new claim did not get its own notice", got)
			}
		})
	}
}
func TestBudgetSkipsStaleAndWake(t *testing.T) {
	for _, kind := range []string{"stale", "wake", "done"} {
		t.Run(kind, func(t *testing.T) {
			f := inProgressFixture(t)
			f = withWindow(t, f, 2, 120)
			if _, err := f.Store.DB.Exec("UPDATE ticket SET active_s=30000 WHERE id='T-1'"); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "stale":
				amendTicket(t, f)
			case "wake":
				f.window.Wake = true
			case "done":
				if _, err := f.Store.DB.Exec("UPDATE ticket SET status='done' WHERE id='T-1'"); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.passBudgets(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := specValue(t, f.Store.DB, "SELECT active_s FROM ticket WHERE id='T-1'"); got != "30000" {
				t.Fatal(got)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE kind='over_time'"); got != "0" {
				t.Fatal(got)
			}
		})
	}
}
func TestProgressQuestionEscalationAndPushReset(t *testing.T) {
	f := inProgressFixture(t)
	ctx := context.Background()
	// A recent hook keeps the worker alive while its branch makes no progress.
	for _, minute := range []int{59, 60, 61, 119, 120, 121, 122} {
		setNow(t, minute)
		if _, err := f.Store.DB.Exec("UPDATE agent SET last_hook_at=? WHERE name='worker-1'", fmt.Sprintf("2026-11-05T%02d:%02d:00Z", minute/60, minute%60)); err != nil {
			t.Fatal(err)
		}
		if err := f.passProgress(ctx); err != nil {
			t.Fatal(err)
		}
		asked, over := "0", "0"
		if minute > 60 {
			asked = "1"
		}
		if minute > 121 {
			over = "1"
		}
		wantState(t, f, asked, "SELECT count(*) FROM log WHERE kind='progress_asked'")
		wantState(t, f, over, "SELECT count(*) FROM item WHERE body='T-1: no progress for 2 h'")
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE text='T-1: status? (no push for 1 h)' AND ticket='T-1'"); got != "1" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE body='T-1: no progress for 2 h'"); got != "1" {
		t.Fatal(got)
	}
	if _, err := f.Store.DB.Exec("UPDATE assignment SET last_push_sha='new-head',last_push_at='2026-11-05T02:02:00Z' WHERE ticket='T-1'"); err != nil {
		t.Fatal(err)
	}
	setNow(t, 180)
	if _, err := f.Store.DB.Exec("UPDATE agent SET last_hook_at='2026-11-05T03:00:00Z' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	if err := f.passProgress(ctx); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='progress_asked'"); got != "1" {
		t.Fatal("push reset was ignored", got)
	}
	setNow(t, 183)
	if _, err := f.Store.DB.Exec("UPDATE agent SET last_hook_at='2026-11-05T03:03:00Z' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	if err := f.passProgress(ctx); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='progress_asked' AND json_extract(detail,'$.head')='new-head'"); got != "1" {
		t.Fatal(got)
	}
}
func TestProgressRequiresNoOwnerRequestAndEligibleLiveWork(t *testing.T) {
	for _, kind := range []string{"request", "stale", "stopped", "exited", "hung", "wake", "missing"} {
		t.Run(kind, func(t *testing.T) {
			f := inProgressFixture(t)
			setNow(t, 61)
			if _, err := f.Store.DB.Exec("UPDATE agent SET last_hook_at='2026-11-05T01:01:00Z' WHERE name='worker-1'"); err != nil {
				t.Fatal(err)
			}
			if kind == "request" {
				if err := f.passProgress(context.Background()); err != nil {
					t.Fatal(err)
				}
				setNow(t, 90)
				_, err := f.Store.Write(context.Background(), store.Request{Actor: "worker-1", Command: "req start", Ticket: "T-1", Claim: 1}, func(tx *store.Tx) (string, error) {
					return f.Request(tx, Actor{"worker-1", "worker"}, "start", "T-1", RequestArgs{Claim: 1})
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			setNow(t, 123)
			if kind != "hung" {
				if _, err := f.Store.DB.Exec("UPDATE agent SET last_hook_at='2026-11-05T02:03:00Z' WHERE name='worker-1'"); err != nil {
					t.Fatal(err)
				}
			}
			switch kind {
			case "stale":
				amendTicket(t, f)
			case "stopped":
				if _, err := f.Store.DB.Exec("UPDATE agent SET desired='stopped'"); err != nil {
					t.Fatal(err)
				}
			case "missing":
				if _, err := f.Store.DB.Exec("UPDATE agent SET handle=NULL"); err != nil {
					t.Fatal(err)
				}
			case "exited":
				if _, err := f.Store.DB.Exec("UPDATE agent SET last_state='exited'"); err != nil {
					t.Fatal(err)
				}
			case "wake":
				f = withWindow(t, f, 123, 0)
				f.window.Wake = true
			case "hung":
			default:
				if _, err := f.Store.DB.Exec("UPDATE agent SET last_hook_at='2026-11-05T02:03:00Z' WHERE name='worker-1'"); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.passProgress(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE body='T-1: no progress for 2 h'"); got != "0" {
				t.Fatal(kind, got)
			}
			if kind != "request" {
				if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='progress_asked'"); got != "0" {
					t.Fatal("ineligible work nudged", kind, got)
				}
			}
		})
	}
}
func TestProgressUsesContinuingWakeFloorAndIndependentBudgetReason(t *testing.T) {
	f := inProgressFixture(t)
	setNow(t, 240)
	runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "last_wake_at", tx.At()) })
	for _, minute := range []int{242, 299, 300, 301} {
		setNow(t, minute)
		if _, err := f.Store.DB.Exec("UPDATE agent SET last_hook_at=? WHERE name='worker-1'", fmt.Sprintf("2026-11-05T%02d:%02d:00Z", minute/60, minute%60)); err != nil {
			t.Fatal(err)
		}
		if err := f.passProgress(context.Background()); err != nil {
			t.Fatal(err)
		}
		want := "0"
		if minute == 301 {
			want = "1"
		}
		if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE text LIKE '%status?%'"); got != want {
			t.Fatalf("wake floor at minute %d: %s want %s", minute, got, want)
		}
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE text LIKE '%status?%'"); got != "1" {
		t.Fatal("wake floor lost", got)
	}
	setNow(t, 362)
	if _, err := f.Store.DB.Exec("UPDATE agent SET last_hook_at='2026-11-05T06:02:00Z';UPDATE ticket SET active_s=20000 WHERE id='T-1'"); err != nil {
		t.Fatal(err)
	}
	if err := f.passProgress(context.Background()); err != nil {
		t.Fatal(err)
	}
	f = withWindow(t, f, 362, 0)
	if err := f.passBudgets(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT group_concat(reason,',') FROM (SELECT json_extract(detail,'$.reason') reason FROM log WHERE kind='over_time' ORDER BY id)"); got != "no_progress,budget" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE kind='over_time' AND ticket='T-1'"); got != "2" {
		t.Fatal(got)
	}
}

func TestWakePassSuppressesHungNudgesAndBudgetsButExpiresMessages(t *testing.T) {
	f := liveRuntime(t, inProgressFixture(t))
	if _, err := f.Store.DB.Exec(`UPDATE ticket SET active_s=30000 WHERE id='T-1';
 INSERT INTO message(id,at,sender,recipient,body,expect_by) VALUES('M-1','2026-11-05T00:00:00Z','worker-1','worker-2','waiting','2026-11-05T00:01:00Z');
 INSERT INTO kv(key,value) VALUES('last_pass_at','2026-11-05T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	amendTicket(t, f)
	setNow(t, 60)
	if err := f.Pass(context.Background(), "", &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	if calls(t, "stop") != 0 {
		t.Fatal("wake stopped session")
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind IN ('restart','progress_asked','over_time')"); got != "0" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE text LIKE '%reread%'"); got != "0" {
		t.Fatal("wake nudged", got)
	}
	if got := specValue(t, f.Store.DB, "SELECT active_s FROM ticket WHERE id='T-1'"); got != "30000" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM message WHERE reminded_at IS NOT NULL"); got != "1" {
		t.Fatal("expiry suppressed", got)
	}
}

func TestBudgetCrashRetryCountsOnlyUnaccountedTime(t *testing.T) {
	f := inProgressFixture(t)
	f = withWindow(t, f, 2, 120)
	if err := f.passBudgets(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A crash after budgets leaves last_pass_at behind the accounted interval.
	f = withWindow(t, f, 4, 240)
	if err := f.passBudgets(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT active_s FROM ticket WHERE id='T-1'"); got != "240" {
		t.Fatal("counted interval twice", got)
	}
}

func TestProgressIgnoresUnrelatedOrRejectedRequests(t *testing.T) {
	for _, kind := range []string{"actor", "ticket", "claim", "command", "result", "before"} {
		t.Run(kind, func(t *testing.T) {
			f := inProgressFixture(t)
			setNow(t, 61)
			if _, err := f.Store.DB.Exec("UPDATE agent SET last_hook_at='2026-11-05T01:01:00Z'"); err != nil {
				t.Fatal(err)
			}
			if kind == "before" {
				if _, err := f.Store.DB.Exec("INSERT INTO log(at,actor,command,ticket,claim,kind,result,detail) VALUES('2026-11-05T01:01:00Z','worker-1','req start','T-1',1,'request','no-op','')"); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.passProgress(context.Background()); err != nil {
				t.Fatal(err)
			}
			if kind != "before" {
				actor, ticket, command, result, claim := "worker-1", "T-1", "req start", "no-op", 1
				switch kind {
				case "actor":
					actor = "worker-2"
				case "ticket":
					ticket = "T-2"
				case "claim":
					claim = 2
				case "command":
					command = "list"
				case "result":
					result = "rejected:stale"
				}
				if _, err := f.Store.DB.Exec("INSERT INTO log(at,actor,command,ticket,claim,kind,result,detail) VALUES('2026-11-05T01:01:00Z',?,?,?,?,'request',?,'')", actor, command, ticket, claim, result); err != nil {
					t.Fatal(err)
				}
			}
			setNow(t, 122)
			if _, err := f.Store.DB.Exec("UPDATE agent SET last_hook_at='2026-11-05T02:02:00Z'"); err != nil {
				t.Fatal(err)
			}
			if err := f.passProgress(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE body='T-1: no progress for 2 h'"); got != "1" {
				t.Fatal("unrelated request blocked escalation", got)
			}
		})
	}
}
