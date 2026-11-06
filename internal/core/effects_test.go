package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func remoteFactory(t *testing.T) Factory {
	t.Helper()
	f := ticketFixture(t)
	origin := t.TempDir()
	gitSpec(t, origin, "init", "--bare", "-q")
	gitSpec(t, f.RepoDir, "remote", "add", "origin", origin)
	branch := gitSpec(t, f.RepoDir, "symbolic-ref", "--short", "HEAD")
	gitSpec(t, f.RepoDir, "push", "-qu", "origin", "HEAD")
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
	base, err := f.PrepareAssign(context.Background(), "T-1", "worker-1")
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
	effects := []store.Effect{result.Effects[1], result.Effects[0]}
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
	base, err := f.PrepareAssign(context.Background(), "T-1", "worker-1")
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
	data, err := os.ReadFile(calls)
	if err != nil || len(strings.Split(strings.TrimSpace(string(data)), "\n")) != 5 {
		t.Fatalf("calls=%s, %v", data, err)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='request'"); got != before {
		t.Fatal("delivery bookkeeping used request writes")
	}
}
