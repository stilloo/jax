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
)

func TestWorktreeSetupRetriesBeforeDelivery(t *testing.T) {
	f := remoteFactory(t)
	calls := runtimeProbe(t)
	f.Config.Branch = "task/{ticket}"
	bin := filepath.Join(f.Store.Home, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	fail := filepath.Join(t.TempDir(), "fail")
	writeFile(t, fail, []byte("fail"))
	setup := filepath.Join(bin, "prepare-tree")
	script := fmt.Sprintf("#!/bin/sh\nif [ -f %q ]; then\n i=1; while [ $i -le 25 ]; do echo line-$i; i=$((i+1)); done\n exit 1\nfi\nprintf '%%s\\n' \"$PWD\" > prepared\n", fail)
	if err := os.WriteFile(setup, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	f.Config.WorktreeSetup = []string{"prepare-tree"}
	base, err := f.PrepareAssign(context.Background(), "T-1")
	if err != nil {
		t.Fatal(err)
	}
	result := ticketWrite(t, f, "dispatcher", "assign", func(tx *store.Tx) (string, error) { return f.Assign(tx, "T-1", "worker-1", base) }, 0)
	if _, err := f.Store.DB.Exec("UPDATE agent SET handle='h1' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if warnings := f.AfterCommit(context.Background(), store.Request{Actor: "pass", Command: "repair"}, result.Effects); len(warnings) != 1 {
			t.Fatalf("warnings=%v", warnings)
		}
		if worktreeExists(f.Worktree("T-1", 1)) {
			t.Fatal("failed setup retained tree")
		}
		if _, err := os.Stat(f.Worktree("T-1", 1) + ".lock"); !os.IsNotExist(err) {
			t.Fatal("failed setup left lock", err)
		}
		if refs := gitSpec(t, filepath.Dir(f.Store.RepoPath), "branch", "--list", "task/T-1"); refs != "" {
			t.Fatal("failed setup retained branch", refs)
		}
		wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='worktree_setup' AND state='open'")
		wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE delivered_at IS NULL AND attempts=0")
		if _, err := os.Stat(calls); !os.IsNotExist(err) {
			t.Fatal("assignment delivered before setup", err)
		}
	}
	body := specValue(t, f.Store.DB, "SELECT body FROM item WHERE kind='worktree_setup'")
	if !strings.Contains(body, "prepare-tree") || !strings.Contains(body, "\nline-6\n") || !strings.Contains(body, "line-25") || strings.Contains(body, "\nline-5\n") {
		t.Fatal(body)
	}
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	if err := f.passRepairs(context.Background()); err != nil {
		t.Fatal(err)
	}
	expectedPath, err := filepath.EvalSymlinks(f.Worktree("T-1", 1))
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := os.ReadFile(filepath.Join(f.Worktree("T-1", 1), "prepared"))
	if err != nil || strings.TrimSpace(string(prepared)) != expectedPath {
		t.Fatalf("prepared=%s %v", prepared, err)
	}
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE delivered_at IS NOT NULL")
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='worktree_setup' AND state='answered'")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'setup_pending:%'")
	if _, err := os.Stat(f.Worktree("T-1", 1) + ".lock"); !os.IsNotExist(err) {
		t.Fatal("successful setup left lock", err)
	}
	// A successful tree must not run setup again on each pass.
	if err := os.Remove(setup); err != nil {
		t.Fatal(err)
	}
	if err := f.createWorktree(context.Background(), store.Effect{Ticket: "T-1", Claim: 1}); err != nil {
		t.Fatal(err)
	}
}

func TestWorktreeSetupTimeout(t *testing.T) {
	f := remoteFactory(t)
	assignTicket(t, f, "T-1", "worker-1")
	f.Config.WorktreeSetup = []string{"sh", "-c", "exec sleep 5"}
	old := worktreeSetupTimeout
	worktreeSetupTimeout = 20 * time.Millisecond
	t.Cleanup(func() { worktreeSetupTimeout = old })
	err := f.createWorktree(context.Background(), store.Effect{Ticket: "T-1", Claim: 1})
	if err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
		t.Fatal(err)
	}
	if worktreeExists(f.Worktree("T-1", 1)) {
		t.Fatal("timeout retained tree")
	}
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='worktree_setup'")
}

func TestPendingSetupBlocksExistingTreeDelivery(t *testing.T) {
	f := remoteFactory(t)
	calls := runtimeProbe(t)
	assignTicket(t, f, "T-1", "worker-1")
	if err := f.createWorktree(context.Background(), store.Effect{Ticket: "T-1", Claim: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Store.DB.Exec("INSERT INTO kv(key,value) VALUES('setup_pending:T-1/c1','pending'); UPDATE agent SET handle='h1' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	id := specValue(t, f.Store.DB, "SELECT id FROM outbox WHERE needs_worktree='T-1/c1'")
	var n int64
	if _, err := fmt.Sscan(id, &n); err != nil {
		t.Fatal(err)
	}
	delivered, err := f.deliverOne(context.Background(), store.Request{Actor: "pass", Command: "repair"}, n)
	if err != nil || delivered {
		t.Fatalf("delivered=%t %v", delivered, err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatal("pending setup delivered", err)
	}
	// Interrupted setup is rebuilt from its base before it can be delivered.
	writeFile(t, filepath.Join(f.Worktree("T-1", 1), "partial"), []byte("unfinished"))
	f.Config.WorktreeSetup = []string{"sh", "-c", "test ! -e partial; touch prepared"}
	if err := f.passRepairs(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE delivered_at IS NOT NULL")
}

func TestWorktreeSetupUsesAgentEnvironment(t *testing.T) {
	f := remoteFactory(t)
	agentBin := t.TempDir()
	script := filepath.Join(agentBin, "prepare-env")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n%s\\n%s\\n' \"$1\" \"$SETUP_VALUE\" \"$PATH\" > environment\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for i := range f.Config.Agents {
		if f.Config.Agents[i].Name == "worker-1" {
			f.Config.Agents[i].Env = map[string]string{"PATH": agentBin, "SETUP_VALUE": "configured"}
		}
	}
	f.Config.WorktreeSetup = []string{"prepare-env", "a b"}
	dir := t.TempDir()
	if err := f.runWorktreeSetup(context.Background(), dir, "worker-1"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "environment"))
	if err != nil {
		t.Fatal(err)
	}
	want := "a b\nconfigured\n" + filepath.Join(f.Store.Home, "bin") + string(os.PathListSeparator) + agentBin + "\n"
	if string(data) != want {
		t.Fatalf("environment=%q want=%q", data, want)
	}
	// A pinned agent PATH must not fall back to a command in the caller's PATH.
	f.Config.WorktreeSetup = []string{"git", "--version"}
	if err := f.runWorktreeSetup(context.Background(), dir, "worker-1"); err == nil {
		t.Fatal("used caller PATH instead of agent PATH")
	}
}

func TestSupersededSetupDoesNotBlockMessages(t *testing.T) {
	f := remoteFactory(t)
	calls := runtimeProbe(t)
	f.Config.WorktreeSetup = []string{"sh", "-c", "exit 1"}
	assignTicket(t, f, "T-1", "worker-1")
	if err := f.createWorktree(context.Background(), store.Effect{Ticket: "T-1", Claim: 1}); err == nil {
		t.Fatal("expected setup failure")
	}
	if _, err := f.Store.DB.Exec("UPDATE agent SET handle='h1' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	assignTicket(t, f, "T-1", "worker-2")
	result := ticketWrite(t, f, "dispatcher", "send", func(tx *store.Tx) (string, error) {
		return f.Send(tx, Actor{"dispatcher", "dispatcher"}, "worker-1", "Please check the next task", SendArgs{})
	}, 0)
	if warnings := f.AfterCommit(context.Background(), store.Request{Actor: "dispatcher", Command: "send"}, result.Effects); len(warnings) > 0 {
		t.Fatal(warnings)
	}
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text LIKE '%run jax inbox' AND delivered_at IS NOT NULL")
	data, err := os.ReadFile(calls)
	if err != nil || !strings.Contains(string(data), "run jax inbox") || strings.Contains(string(data), "T-1 assigned") {
		t.Fatalf("calls=%s %v", data, err)
	}
	wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE needs_worktree='T-1/c1'")
}
