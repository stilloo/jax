package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stilloo/jax/internal/store"
)

func TestSetupCreationCannotRaceAssignmentDelivery(t *testing.T) {
	f := remoteFactory(t)
	calls := runtimeProbe(t)
	assignTicket(t, f, "T-1", "worker-1")
	if _, err := f.Store.DB.Exec("UPDATE agent SET handle='h1' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := f.Store.DB.QueryRow("SELECT id FROM outbox WHERE needs_worktree='T-1/c1'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	original := worktreeExists
	t.Cleanup(func() { worktreeExists = original })
	// Interleave creation between delivery's readiness reads. If delivery reads
	// pending first, it observes false and then incorrectly accepts the new tree.
	worktreeExists = func(path string) bool {
		if _, err := f.Store.DB.Exec("INSERT OR IGNORE INTO kv(key,value) VALUES('setup_pending:T-1/c1','pending')"); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(path, ".git"), []byte("setup in progress"))
		return true
	}
	delivered, err := f.deliverOne(context.Background(), store.Request{Actor: "pass", Command: "repair"}, id)
	if err != nil || delivered {
		t.Fatalf("delivered=%t %v", delivered, err)
	}
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE id=? AND delivered_at IS NULL AND attempts=0", id)
	if data, err := os.ReadFile(calls); !os.IsNotExist(err) {
		t.Fatalf("assignment reached worker: %s %v", data, err)
	}
}

func TestSetupBlocksWorkerRequestsAndHidesTree(t *testing.T) {
	f := remoteFactory(t)
	f.Config.WorktreeSetup = []string{"sh", "-c", "touch prepared"}
	assignTicket(t, f, "T-1", "worker-1")
	wantState(t, f, "1", "SELECT count(*) FROM kv WHERE key='setup_pending:T-1/c1'")
	ctx := context.Background()
	checkHidden := func() {
		t.Helper()
		var out bytes.Buffer
		if err := f.Read(ctx, Actor{"worker-1", "worker"}, "whoami", "", false, &out); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "setup=setting up") || strings.Contains(out.String(), f.Worktree("T-1", 1)) || strings.Contains(out.String(), "worktree=") {
			t.Fatal(out.String())
		}
	}
	checkHidden()
	for _, op := range []string{"start", "done"} {
		result := request(t, f, op, RequestArgs{Claim: 1, Ref: "17", SHA: "head"}, 3)
		if !strings.Contains(result.Result, "setting up") {
			t.Fatal(result)
		}
	}
	// Even a worktree already added by the setup process stays unavailable.
	if err := f.addWorktree(ctx, store.Effect{Ticket: "T-1", Claim: 1}); err != nil {
		t.Fatal(err)
	}
	checkHidden()
	for _, status := range []string{"assigned", "in_progress", "done"} {
		if _, err := f.Store.DB.Exec("UPDATE ticket SET status=?,done_ref='17',done_head_sha='head' WHERE id='T-1'", status); err != nil {
			t.Fatal(err)
		}
		for _, op := range []string{"start", "done"} {
			request(t, f, op, RequestArgs{Claim: 1, Ref: "17", SHA: "head"}, 3)
		}
	}
	if _, err := f.Store.DB.Exec("UPDATE ticket SET status='assigned',done_ref=NULL,done_head_sha=NULL WHERE id='T-1'"); err != nil {
		t.Fatal(err)
	}
	if err := f.createWorktree(ctx, store.Effect{Ticket: "T-1", Claim: 1}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := f.Read(ctx, Actor{"worker-1", "worker"}, "whoami", "", false, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "setting up") || !strings.Contains(out.String(), "worktree="+f.Worktree("T-1", 1)) {
		t.Fatal(out.String())
	}
	if _, err := f.Store.DB.Exec("UPDATE agent SET family='openai' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	request(t, f, "start", RequestArgs{Claim: 1}, 0)
	request(t, f, "done", RequestArgs{Claim: 1, Ref: "17", SHA: "head"}, 0)
}

type noBookkeepingClock struct{}

func (noBookkeepingClock) Now() (time.Time, error) {
	return time.Time{}, errors.New("unexpected bookkeeping transaction")
}

func TestUnsetSetupPreservesWorktreeCreation(t *testing.T) {
	f := remoteFactory(t)
	assignTicket(t, f, "T-1", "worker-1")
	before := specValue(t, f.Store.DB, "SELECT group_concat(key||'='||value) FROM (SELECT key,value FROM kv ORDER BY key)")
	originalClock := f.Store.Clock
	f.Store.Clock = noBookkeepingClock{}
	t.Cleanup(func() { f.Store.Clock = originalClock })
	for i := 0; i < 2; i++ {
		if err := f.createWorktree(context.Background(), store.Effect{Ticket: "T-1", Claim: 1}); err != nil {
			t.Fatal(err)
		}
	}
	wantState(t, f, before, "SELECT group_concat(key||'='||value) FROM (SELECT key,value FROM kv ORDER BY key)")
	if _, err := os.Stat(f.Worktree("T-1", 1) + ".lock"); !os.IsNotExist(err) {
		t.Fatal("unset setup left lock", err)
	}
}

func TestSetupCancellationKillsDescendants(t *testing.T) {
	for _, kind := range []string{"timeout", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			f := remoteFactory(t)
			dir := t.TempDir()
			f.Config.WorktreeSetup = []string{"sh", "-c", "sleep 600 & echo \"$!\" > child; wait"}
			original := worktreeSetupTimeout
			worktreeSetupTimeout = 300 * time.Millisecond
			if kind == "cancel" {
				worktreeSetupTimeout = 10 * time.Second
			}
			t.Cleanup(func() { worktreeSetupTimeout = original })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- f.runWorktreeSetup(ctx, dir, "worker-1") }()
			var pid int
			deadline := time.Now().Add(2 * time.Second)
			for pid == 0 && time.Now().Before(deadline) {
				data, err := os.ReadFile(filepath.Join(dir, "child"))
				if err == nil {
					_, _ = fmt.Sscan(string(data), &pid)
				}
				if pid == 0 {
					time.Sleep(5 * time.Millisecond)
				}
			}
			if pid == 0 {
				cancel()
				t.Fatal("setup never started its child")
			}
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			if kind == "cancel" {
				cancel()
			}
			select {
			case err := <-done:
				cause := context.DeadlineExceeded
				if kind == "cancel" {
					cause = context.Canceled
				}
				if !errors.Is(err, cause) {
					t.Fatalf("setup=%v want %v", err, cause)
				}
			case <-time.After(3 * time.Second):
				cancel()
				t.Fatal("setup did not stop")
			}
			deadline = time.Now().Add(time.Second)
			for time.Now().Before(deadline) {
				err := syscall.Kill(pid, 0)
				if errors.Is(err, syscall.ESRCH) {
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatalf("setup descendant %d survived %s", pid, kind)
		})
	}
}
