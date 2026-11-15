package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stilloo/jax/internal/store"
)

func remoteFactory(t *testing.T) Factory {
	t.Helper()
	f := ticketFixture(t)
	origin := t.TempDir()
	gitSpec(t, origin, "init", "--bare", "-q")
	gitSpec(t, filepath.Dir(f.Store.RepoPath), "remote", "add", "origin", origin)
	branch := gitSpec(t, filepath.Dir(f.Store.RepoPath), "symbolic-ref", "--short", "HEAD")
	gitSpec(t, filepath.Dir(f.Store.RepoPath), "push", "-qu", "origin", "HEAD")
	gitSpec(t, origin, "symbolic-ref", "HEAD", "refs/heads/"+branch)
	addTickets(t, f)
	return f
}
func runtimeProbe(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(t.TempDir(), "calls")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("JAX_TEST_CALL_LOG", calls)
	script := `#!/bin/sh
IFS= read -r request
printf '%s\n' "$request" >> "$JAX_TEST_CALL_LOG"
if [ "$JAX_TEST_RUNTIME_FAIL" = 1 ]; then
 printf '{"error":{"code":"probe","message":"simulated failure"}}'; exit 1
fi
if [ -n "$JAX_TEST_WORKTREE" ] && [ ! -f "$JAX_TEST_WORKTREE/.git" ]; then
 printf '{"error":{"code":"order","message":"worktree missing before doorbell"}}'; exit 1
fi
printf '{}'
`
	if err := os.WriteFile(filepath.Join(dir, "jax-runtime-probe"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return calls
}
func TestAfterCommitWorktreeBeforeDoorbell(t *testing.T) {
	f := remoteFactory(t)
	calls := runtimeProbe(t)
	base, err := f.PrepareAssign(context.Background(), "T-1")
	if err != nil {
		t.Fatal(err)
	}
	result := ticketWrite(t, f, "human/terminal", "assign", func(tx *store.Tx) (string, error) { return f.Assign(tx, "T-1", "worker-1", base) }, 0)
	if _, err := f.Store.DB.Exec("UPDATE agent SET handle='h1' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	path := f.Worktree("T-1", 1)
	t.Setenv("JAX_TEST_WORKTREE", path)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("worktree existed before effects: %v", err)
	}
	before := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='request'")
	effects := result.Effects
	warnings := f.AfterCommit(context.Background(), store.Request{Actor: "human/terminal", Command: "assign", Ticket: "T-1", Claim: 1}, effects)
	if len(warnings) != 0 {
		t.Fatalf("warnings=%v", warnings)
	}
	if got := gitSpec(t, path, "rev-parse", "HEAD"); got != base.SHA {
		t.Fatalf("worktree base=%s want %s", got, base.SHA)
	}
	data, err := os.ReadFile(calls)
	if err != nil || !strings.Contains(string(data), "T-1 assigned") {
		t.Fatalf("calls=%s, %v", data, err)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE delivered_at IS NOT NULL AND attempts=0"); got != "1" {
		t.Fatalf("delivered rows=%s", got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='request'"); got != before {
		t.Fatal("bookkeeping added a request log")
	}
}
func TestWorktreeFailureKeepsAssignmentQueued(t *testing.T) {
	f := remoteFactory(t)
	runtimeProbe(t)
	base, err := f.PrepareAssign(context.Background(), "T-1")
	if err != nil {
		t.Fatal(err)
	}
	result := ticketWrite(t, f, "human/terminal", "assign", func(tx *store.Tx) (string, error) { return f.Assign(tx, "T-1", "worker-1", base) }, 0)
	if _, err := f.Store.DB.Exec("UPDATE agent SET handle='h1' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	path := f.Worktree("T-1", 1)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("block"), 0600); err != nil {
		t.Fatal(err)
	}
	warnings := f.AfterCommit(context.Background(), store.Request{Actor: "human/terminal", Command: "assign"}, result.Effects)
	if len(warnings) != 1 || !strings.Contains(warnings[0].Error(), "worktree") {
		t.Fatalf("warnings=%v", warnings)
	}
	if got := specValue(t, f.Store.DB, "SELECT status FROM ticket WHERE id='T-1'"); got != "assigned" {
		t.Fatal("side effect rolled back assignment")
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE delivered_at IS NULL AND attempts=0"); got != "1" {
		t.Fatalf("pending rows=%s", got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='side_effect' AND result LIKE 'failed:%'"); got != "1" {
		t.Fatalf("failure logs=%s", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if warnings := f.AfterCommit(context.Background(), store.Request{Actor: "pass", Command: "repair"}, result.Effects); len(warnings) != 0 {
		t.Fatalf("repair warnings=%v", warnings)
	}
	if got := gitSpec(t, path, "rev-parse", "HEAD"); got != base.SHA {
		t.Fatalf("repaired head=%s want %s", got, base.SHA)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE delivered_at IS NOT NULL"); got != "1" {
		t.Fatal("repair did not deliver queued doorbell")
	}
}
func TestOutboxSkipsAndGivesUp(t *testing.T) {
	f := assignedFixture(t)
	calls := runtimeProbe(t)
	var id int64
	if err := f.Store.DB.QueryRow("SELECT id FROM outbox LIMIT 1").Scan(&id); err != nil {
		t.Fatal(err)
	}
	effects := []store.Effect{{Kind: "outbox", OutboxID: id}}
	req := store.Request{Actor: "human/terminal", Command: "assign"}
	if _, err := f.Store.DB.Exec("UPDATE outbox SET needs_worktree=NULL"); err != nil {
		t.Fatal(err)
	}
	if warnings := f.AfterCommit(context.Background(), req, effects); len(warnings) != 0 {
		t.Fatal(warnings)
	}
	if _, err := f.Store.DB.Exec("UPDATE agent SET handle='h1' WHERE name='worker-1'; UPDATE outbox SET needs_worktree='T-1/c1'"); err != nil {
		t.Fatal(err)
	}
	if warnings := f.AfterCommit(context.Background(), req, effects); len(warnings) != 0 {
		t.Fatal(warnings)
	}
	if got := specValue(t, f.Store.DB, "SELECT attempts FROM outbox WHERE id=?", id); got != "0" {
		t.Fatal("skips counted as attempts")
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatal("skipped doorbell was called")
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='delivering'"); got != "0" {
		t.Fatal("skip created marker: " + got)
	}
	if _, err := f.Store.DB.Exec("UPDATE outbox SET needs_worktree=NULL"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JAX_TEST_RUNTIME_FAIL", "1")
	before := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='request'")
	for i := 0; i < 6; i++ {
		warnings := f.AfterCommit(context.Background(), req, effects)
		want := 1
		if i == 5 {
			want = 0
		}
		if len(warnings) != want {
			t.Fatalf("attempt %d warnings=%v", i+1, warnings)
		}
	}
	if got := specValue(t, f.Store.DB, "SELECT attempts FROM outbox WHERE id=?", id); got != "5" {
		t.Fatalf("attempts=%s", got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='side_effect' AND result='failed:gave up'"); got != "1" {
		t.Fatalf("give-up logs=%s", got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='delivering'"); got != "5" {
		t.Fatal("failed attempt markers: " + got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='delivered'"); got != "0" {
		t.Fatal("failed attempt marked delivered: " + got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='side_effect' AND result LIKE 'failed:%'"); got != "5" {
		t.Fatal("failed attempt logs: " + got)
	}
	data, err := os.ReadFile(calls)
	if err != nil || len(strings.Split(strings.TrimSpace(string(data)), "\n")) != 5 {
		t.Fatalf("calls=%s, %v", data, err)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='request'"); got != before {
		t.Fatal("delivery bookkeeping used request writes")
	}
}

func TestConcurrentOutboxDelivery(t *testing.T) {
	if os.Getenv("JAX_TEST_DELIVERY_PROBE") == "1" {
		fail := func(message string) { fmt.Printf(`{"error":{"code":"probe","message":%q}}`, message); os.Exit(1) }
		db, err := sql.Open("sqlite", os.Getenv("JAX_TEST_DELIVERY_DB"))
		if err != nil {
			fail(err.Error())
		}
		var delivered sql.NullString
		if err := db.QueryRow("SELECT delivered_at FROM outbox WHERE id=?", os.Getenv("JAX_TEST_DELIVERY_ID")).Scan(&delivered); err != nil {
			fail(err.Error())
		}
		if delivered.Valid {
			fail("row was marked delivered before runtime reply")
		}
		probeID, err := strconv.ParseInt(os.Getenv("JAX_TEST_DELIVERY_ID"), 10, 64)
		if err != nil {
			fail(err.Error())
		}
		var markers int
		if err := db.QueryRow("SELECT count(*) FROM log WHERE kind='delivering' AND actor='worker-1' AND ticket='T-1' AND json_extract(detail,'$.outbox')=?", probeID).Scan(&markers); err != nil || markers != 1 {
			fail(fmt.Sprintf("committed marker count=%d err=%v", markers, err))
		}
		file, err := os.OpenFile(os.Getenv("JAX_TEST_DELIVERY_CALLS"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			fail(err.Error())
		}
		file.WriteString("doorbell\n")
		file.Close()
		if err := os.WriteFile(os.Getenv("JAX_TEST_DELIVERY_STARTED"), nil, 0600); err != nil {
			fail(err.Error())
		}
		deadline := time.Now().Add(4 * time.Second)
		for {
			if _, err := os.Stat(os.Getenv("JAX_TEST_DELIVERY_RELEASE")); err == nil {
				break
			}
			if time.Now().After(deadline) {
				fail("probe release timed out")
			}
			time.Sleep(5 * time.Millisecond)
		}
		fmt.Print(`{}`)
		os.Exit(0)
	}
	f := assignedFixture(t)
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	release := filepath.Join(dir, "release")
	calls := filepath.Join(dir, "calls")
	t.Setenv("JAX_TEST_DELIVERY_PROBE", "1")
	t.Setenv("JAX_TEST_DELIVERY_DB", f.Store.Path)
	t.Setenv("JAX_TEST_DELIVERY_CALLS", calls)
	t.Setenv("JAX_TEST_DELIVERY_STARTED", started)
	t.Setenv("JAX_TEST_DELIVERY_RELEASE", release)
	t.Setenv("JAX_TEST_DELIVERY_BINARY", os.Args[0])
	script := "#!/bin/sh\nexec \"$JAX_TEST_DELIVERY_BINARY\" -test.run=^TestConcurrentOutboxDelivery$\n"
	if err := os.WriteFile(filepath.Join(dir, "jax-runtime-probe"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var id int64
	if err := f.Store.DB.QueryRow("SELECT id FROM outbox LIMIT 1").Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JAX_TEST_DELIVERY_ID", strconv.FormatInt(id, 10))
	if _, err := f.Store.DB.Exec("UPDATE outbox SET needs_worktree=NULL; UPDATE agent SET handle='h1' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	effects := []store.Effect{{Kind: "outbox", OutboxID: id}}
	req := store.Request{Actor: "pass", Command: "delivery"}
	defer os.WriteFile(release, nil, 0600)
	first := make(chan []error, 1)
	go func() { first <- f.AfterCommit(context.Background(), req, effects) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		select {
		case warnings := <-first:
			t.Fatalf("doorbell probe failed before release: %v", warnings)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("probe did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	second := make(chan []error, 1)
	go func() { second <- f.AfterCommit(context.Background(), req, effects) }()
	select {
	case warnings := <-second:
		if len(warnings) != 0 {
			t.Fatal(warnings)
		}
	case <-time.After(time.Second):
		t.Fatal("concurrent deliverer did not skip held row")
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case warnings := <-first:
		if len(warnings) != 0 {
			t.Fatal(warnings)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first deliverer did not finish")
	}
	data, err := os.ReadFile(calls)
	if err != nil || string(data) != "doorbell\n" {
		t.Fatalf("duplicate doorbells: %q, %v", data, err)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE delivered_at IS NOT NULL AND attempts=0"); got != "1" {
		t.Fatalf("delivered rows=%s", got)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(f.Store.Path), "outbox-locks", strconv.FormatInt(id, 10))); !os.IsNotExist(err) {
		t.Fatalf("successful delivery left lock file: %v", err)
	}
}

func TestOutboxWaitsForLiveHandle(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing=%t", missing), func(t *testing.T) {
			f := remoteFactory(t)
			calls := runtimeProbe(t)
			assignTicket(t, f, "T-1", "worker-1")
			if _, err := f.Store.DB.Exec("UPDATE agent SET desired='stopped'; UPDATE agent SET handle='h1',last_state='exited' WHERE name='worker-1'"); err != nil {
				t.Fatal(err)
			}
			if missing {
				if _, err := f.Store.DB.Exec("UPDATE agent SET handle=NULL,last_state='idle' WHERE name='worker-1'"); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("JAX_TEST_RUNTIME_FAIL", "1")
			for i := 0; i < 2; i++ {
				if err := f.passRepairs(context.Background()); err != nil {
					t.Fatal(err)
				}
				if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE delivered_at IS NULL AND attempts=0"); got != "1" {
					t.Fatalf("pass %d consumed attempt: pending=%s", i+1, got)
				}
			}
			if _, err := os.Stat(calls); !os.IsNotExist(err) {
				t.Fatalf("dead or missing handle was called: %v", err)
			}
			if _, err := f.Store.DB.Exec("UPDATE agent SET handle='h2',last_state=NULL WHERE name='worker-1'"); err != nil {
				t.Fatal(err)
			}
			t.Setenv("JAX_TEST_RUNTIME_FAIL", "")
			for i := 0; i < 2; i++ {
				if err := f.passRepairs(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE delivered_at IS NOT NULL AND attempts=0"); got != "1" {
				t.Fatalf("new handle did not deliver=%s", got)
			}
			data, err := os.ReadFile(calls)
			if err != nil || strings.Count(string(data), "\n") != 1 || !strings.Contains(string(data), `"handle":"h2"`) {
				t.Fatalf("delivery calls=%q: %v", data, err)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='side_effect'"); got != "0" {
				t.Fatalf("skip logged a failed effect=%s", got)
			}
		})
	}
}

func TestDeliveryMarkerFailurePreventsRuntime(t *testing.T) {
	f := assignedFixture(t)
	calls := runtimeProbe(t)
	f.Config.Runtime = "probe"
	if _, err := f.Store.DB.Exec("UPDATE agent SET handle='h1';UPDATE outbox SET needs_worktree=NULL;CREATE TRIGGER fail_marker BEFORE INSERT ON log WHEN NEW.kind='delivering' BEGIN SELECT RAISE(ABORT,'marker failure');END"); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := f.Store.DB.QueryRow("SELECT id FROM outbox LIMIT 1").Scan(&id); err != nil {
		t.Fatal(err)
	}
	err := f.deliver(context.Background(), store.Request{Actor: "pass", Command: "repair"}, id)
	var coded interface{ Code() int }
	if !errors.As(err, &coded) || coded.Code() != 1811 {
		t.Fatalf("expected SQLITE_CONSTRAINT_TRIGGER: %v", err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatal("runtime called without marker")
	}
	if got := specValue(t, f.Store.DB, "SELECT attempts FROM outbox WHERE id=?", id); got != "0" {
		t.Fatal("marker failure counted as runtime attempt: " + got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind IN ('delivering','delivered')"); got != "0" {
		t.Fatal(got)
	}
}

func (f Factory) deliver(ctx context.Context, req store.Request, id int64) error {
	_, err := f.deliverThrough(ctx, req, id)
	return err
}

func TestOutboxAcknowledgmentDoesNotDeliverReusedID(t *testing.T) {
	for _, replacement := range []string{"different agent", "different text"} {
		t.Run(replacement, func(t *testing.T) {
			f := assignedFixture(t)
			dir := t.TempDir()
			started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
			t.Setenv("JAX_TEST_DELIVERY_PROBE", "1")
			t.Setenv("JAX_TEST_DELIVERY_DB", f.Store.Path)
			t.Setenv("JAX_TEST_DELIVERY_CALLS", filepath.Join(dir, "calls"))
			t.Setenv("JAX_TEST_DELIVERY_STARTED", started)
			t.Setenv("JAX_TEST_DELIVERY_RELEASE", release)
			t.Setenv("JAX_TEST_DELIVERY_BINARY", os.Args[0])
			script := "#!/bin/sh\nexec \"$JAX_TEST_DELIVERY_BINARY\" -test.run=^TestConcurrentOutboxDelivery$\n"
			if err := os.WriteFile(filepath.Join(dir, "jax-runtime-probe"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			reviewExec(t, f, "UPDATE agent SET handle='h1' WHERE name='worker-1'")
			id := queueDoorbell(t, f, "worker-1", "old delivery", "", "T-1")
			t.Setenv("JAX_TEST_DELIVERY_ID", strconv.FormatInt(id, 10))
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			defer os.WriteFile(release, nil, 0600)
			done := make(chan error, 1)
			go func() {
				_, err := f.deliverOne(ctx, store.Request{Actor: "pass", Command: "delivery"}, id)
				done <- err
			}()
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				if _, err := os.Stat(started); err == nil {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("delivery ended before acknowledgment: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-ticker.C:
				}
			}
			agent, text := "worker-1", "old delivery"
			if replacement == "different agent" {
				agent = "worker-2"
			} else {
				text = "replacement delivery"
			}
			runBookkeep(t, f, func(tx *store.Tx) error {
				if _, err := tx.Exec("DELETE FROM outbox WHERE id=?", id); err != nil {
					return err
				}
				return tx.Outbox(agent, text, "", "")
			})
			wantState(t, f, strconv.FormatInt(id, 10), "SELECT MAX(id) FROM outbox")
			if err := os.WriteFile(release, nil, 0600); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE id=? AND agent=? AND text=? AND delivered_at IS NULL AND attempts=0", id, agent, text)
			wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='delivered' AND json_extract(detail,'$.outbox')=?", id)
		})
	}
}
