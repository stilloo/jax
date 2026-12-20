package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

type fixedClock struct{}

func (fixedClock) Now() (time.Time, error) { return time.Date(2026, 11, 5, 20, 0, 0, 0, time.UTC), nil }
func TestWriteReplayAndEffects(t *testing.T) {
	s, _ := fixture(t)
	s.Clock = fixedClock{}
	ctx := context.Background()
	req := Request{Actor: "human/terminal", Command: "test", Ticket: "T-1", Claim: 2, RID: "request-1", Detail: "detail"}
	calls := 0
	fn := func(tx *Tx) (string, error) {
		calls++
		if _, err := tx.Exec("INSERT INTO kv(key,value) VALUES('test','value')"); err != nil {
			return "", err
		}
		if err := tx.Outbox("worker-1", "assigned", "T-1/c2", ""); err != nil {
			return "", err
		}
		if err := tx.Taste("N-1", "which?", "A", "because"); err != nil {
			return "", err
		}
		if err := tx.Violation("human assignment"); err != nil {
			return "", err
		}
		if err := tx.Log("transition", "applied", "assigned"); err != nil {
			return "", err
		}
		tx.AddEffect(Effect{Kind: "worktree", Ticket: "T-1"})
		tx.AddEffect(Effect{Kind: "github"})
		return "applied", nil
	}
	first, err := s.Write(ctx, req, fn)
	if err != nil {
		t.Fatal(err)
	}
	if first.Replayed || first.Code != 0 || first.Result != "applied" || len(first.Effects) != 3 {
		t.Fatalf("result=%+v", first)
	}
	if first.Effects[0].Kind != "worktree" || first.Effects[1].Kind != "outbox" || first.Effects[1].OutboxID == 0 || first.Effects[2].Kind != "github" {
		t.Fatalf("effects are not ordered as worktree, outbox, GitHub: %+v", first.Effects)
	}
	second, err := s.Write(ctx, req, fn)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Replayed || second.Result != first.Result || second.Code != first.Code || len(second.Effects) != 0 || calls != 1 {
		t.Fatalf("replay=%+v calls=%d", second, calls)
	}
	for table, want := range map[string]string{"log": "3", "outbox": "1", "taste": "1"} {
		if got := scalar(t, s.DB, "SELECT count(*) FROM "+table); got != want {
			t.Fatalf("%s rows=%s", table, got)
		}
	}
	if got := scalar(t, s.DB, "SELECT count(*) FROM log WHERE rid='request-1' AND actor='human/terminal' AND command='test' AND ticket='T-1' AND claim=2 AND detail='detail' AND at='2026-11-05T20:00:00Z'"); got != "1" {
		t.Fatalf("request metadata rows=%s", got)
	}
	if got := scalar(t, s.DB, "SELECT count(*) FROM outbox WHERE delivered_at IS NULL AND needs_worktree='T-1/c2'"); got != "1" {
		t.Fatalf("outbox was delivered: %s", got)
	}
}
func TestRejectedWriteRollsBackCallbackAndReplays(t *testing.T) {
	s, _ := fixture(t)
	ctx := context.Background()
	req := Request{Actor: "worker-1", Command: "req start", RID: "rejected-1"}
	first, err := s.Write(ctx, req, func(tx *Tx) (string, error) {
		tx.Exec("INSERT INTO kv(key,value) VALUES('discard','value')")
		tx.Outbox("worker-1", "discard", "", "")
		tx.Taste("N-1", "discard", "discard", "discard")
		tx.Violation("discard")
		tx.AddEffect(Effect{Kind: "github"})
		return "", fmt.Errorf("rule failed: %w", &Rejected{"stale"})
	})
	if err != nil || first.Result != "rejected:stale" || first.Code != 3 || len(first.Effects) != 0 {
		t.Fatalf("rejection=%+v err=%v", first, err)
	}
	for _, table := range []string{"outbox", "taste"} {
		if got := scalar(t, s.DB, "SELECT count(*) FROM "+table); got != "0" {
			t.Fatalf("%s rows=%s", table, got)
		}
	}
	if got := scalar(t, s.DB, "SELECT count(*) FROM kv WHERE key='discard'"); got != "0" {
		t.Fatal("rejected callback changed kv")
	}
	if got := scalar(t, s.DB, "SELECT count(*) FROM log"); got != "1" {
		t.Fatalf("log rows=%s", got)
	}
	second, err := s.Write(ctx, req, func(*Tx) (string, error) { t.Fatal("rejected callback replayed"); return "", nil })
	if err != nil || !second.Replayed || second.Code != 3 || second.Result != first.Result {
		t.Fatalf("replay=%+v err=%v", second, err)
	}
}
func TestWriteFailureRollsBack(t *testing.T) {
	s, _ := fixture(t)
	ctx := context.Background()
	failure := errors.New("failed")
	_, err := s.Write(ctx, Request{Actor: "test", Command: "test"}, func(tx *Tx) (string, error) {
		tx.Exec("INSERT INTO kv(key,value) VALUES('discard','value')")
		tx.Outbox("worker-1", "discard", "", "")
		return "", failure
	})
	if !errors.Is(err, failure) {
		t.Fatalf("error=%v", err)
	}
	if got := scalar(t, s.DB, "SELECT count(*) FROM kv WHERE key='discard'"); got != "0" {
		t.Fatal("failed callback changed kv")
	}
	if got := scalar(t, s.DB, "SELECT count(*) FROM log"); got != "0" {
		t.Fatal("failed callback logged request")
	}
	// No request id means independent writes, not a shared empty-string id.
	for i := 0; i < 2; i++ {
		if _, err := s.Write(ctx, Request{Actor: "test", Command: "test"}, func(*Tx) (string, error) { return "applied", nil }); err != nil {
			t.Fatal(err)
		}
	}
	if got := scalar(t, s.DB, "SELECT count(*) FROM log WHERE rid IS NULL"); got != "2" {
		t.Fatalf("no-rid writes=%s", got)
	}
	if got := scalar(t, s.DB, "SELECT count(*) FROM log WHERE ticket IS NULL AND claim IS NULL"); got != "2" {
		t.Fatalf("unticketed request metadata rows=%s", got)
	}
}
func TestCompareAndSwap(t *testing.T) {
	s, _ := fixture(t)
	ctx := context.Background()
	_, err := s.DB.Exec("INSERT INTO ticket(id,title,body,epoch,owns,status,spec_read,updated_at) VALUES('T-1','title','body',1,'[]','open',1,'now')")
	if err != nil {
		t.Fatal(err)
	}
	update := func(rev int, title string) error {
		_, err := s.Write(ctx, Request{Actor: "test", Command: "test"}, func(tx *Tx) (string, error) { return "applied", tx.CAS("T-1", rev, "title = ?", title) })
		return err
	}
	if err := update(0, "new title"); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, s.DB, "SELECT rev FROM ticket WHERE id='T-1'"); got != "1" {
		t.Fatalf("rev=%s", got)
	}
	if got := scalar(t, s.DB, "SELECT title FROM ticket WHERE id='T-1'"); got != "new title" {
		t.Fatalf("title=%s", got)
	}
	var retry Retry
	if err := update(0, "stale title"); !errors.As(err, &retry) {
		t.Fatalf("stale CAS error=%v", err)
	}
	if got := scalar(t, s.DB, "SELECT title FROM ticket WHERE id='T-1'"); got != "new title" {
		t.Fatalf("stale CAS changed title: %s", got)
	}
	if got := scalar(t, s.DB, "SELECT rev FROM ticket WHERE id='T-1'"); got != "1" {
		t.Fatalf("stale CAS changed rev: %s", got)
	}
	if got := scalar(t, s.DB, "SELECT count(*) FROM log"); got != "1" {
		t.Fatalf("failed CAS logged request: %s", got)
	}
}

func TestTxHasNoConnectionMethods(t *testing.T) {
	typ := reflect.TypeOf(&Tx{})
	for _, name := range []string{"Close", "BeginTx", "ExecContext", "QueryContext", "QueryRowContext"} {
		if _, exists := typ.MethodByName(name); exists {
			t.Errorf("Tx exposes %s", name)
		}
	}
}

func TestBookkeepRollbackAndNoRequestLog(t *testing.T) {
	s, _ := fixture(t)
	ctx := context.Background()
	req := Request{Actor: "pass", Command: "delivery"}
	err := s.Bookkeep(ctx, req, func(tx *Tx) error {
		if _, err := tx.Exec("INSERT INTO kv(key,value) VALUES('temporary','discard')"); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE kv SET value=NULL WHERE key='schema_version'")
		return err
	})
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) || sqliteErr.Code() != 1299 {
		t.Fatalf("expected SQLITE_CONSTRAINT_NOTNULL: %v", err)
	}
	if got := scalar(t, s.DB, "SELECT count(*) FROM kv WHERE key='temporary'"); got != "0" {
		t.Fatal("bookkeeping error committed partial changes")
	}
	if got := scalar(t, s.DB, "SELECT count(*) FROM log"); got != "0" {
		t.Fatal("bookkeeping error added a log")
	}
	if err := s.Bookkeep(ctx, req, func(tx *Tx) error { return tx.Log("side_effect", "ok", "delivered") }); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, s.DB, "SELECT count(*) FROM log WHERE kind='side_effect' AND result='ok' AND actor='pass'"); got != "1" {
		t.Fatal("missing bookkeeping log")
	}
	if got := scalar(t, s.DB, "SELECT count(*) FROM log WHERE kind='request'"); got != "0" {
		t.Fatal("bookkeeping created a request log")
	}
}

func TestDryRunRollsBackWritesAndEffects(t *testing.T) {
	for _, callbackErr := range []error{nil, errors.New("validation failed"), Rejected{Reason: "invalid"}} {
		t.Run(fmt.Sprint(callbackErr), func(t *testing.T) {
			s, _ := fixture(t)
			s.Clock = fixedClock{}
			result, err := s.Write(context.Background(), Request{Actor: "test", Command: "validate"}, func(tx *Tx) (string, error) {
				write := func(key string) error {
					if _, err := tx.Exec("INSERT INTO kv(key,value) VALUES(?,?)", key, key); err != nil {
						return err
					}
					return tx.Outbox("worker-1", key, "", "")
				}
				if err := write("before"); err != nil {
					return "", err
				}
				err := tx.DryRun(func() error {
					if err := write("discard"); err != nil {
						return err
					}
					tx.AddEffect(Effect{Kind: "github", Ticket: "discard"})
					return callbackErr
				})
				if !errors.Is(err, callbackErr) {
					t.Fatalf("callback error: %v, want %v", err, callbackErr)
				}
				var count int
				if err := tx.QueryRow("SELECT count(*) FROM kv WHERE key='discard'").Scan(&count); err != nil || count != 0 {
					t.Fatalf("dry run retained kv: %d %v", count, err)
				}
				if err := tx.QueryRow("SELECT count(*) FROM outbox WHERE text='discard'").Scan(&count); err != nil || count != 0 {
					t.Fatalf("dry run retained outbox: %d %v", count, err)
				}
				return "applied", write("after")
			})
			if err != nil || result.Code != 0 || result.Result != "applied" || len(result.Effects) != 2 {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if got := scalar(t, s.DB, "SELECT group_concat(value,',') FROM (SELECT value FROM kv WHERE key IN ('before','after','discard') ORDER BY rowid)"); got != "before,after" {
				t.Fatal(got)
			}
			if got := scalar(t, s.DB, "SELECT group_concat(text,',') FROM (SELECT text FROM outbox ORDER BY id)"); got != "before,after" {
				t.Fatal(got)
			}
			for i, text := range []string{"before", "after"} {
				if result.Effects[i].Kind != "outbox" {
					t.Fatal(result.Effects)
				}
				if got := scalar(t, s.DB, fmt.Sprintf("SELECT text FROM outbox WHERE id=%d", result.Effects[i].OutboxID)); got != text {
					t.Fatalf("stale effect: %s want %s", got, text)
				}
			}
		})
	}
}
