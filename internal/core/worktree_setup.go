package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/stilloo/jax/internal/store"
)

var worktreeSetupTimeout = 10 * time.Minute

func setupPendingKey(ticket string, claim int) string {
	return fmt.Sprintf("setup_pending:%s/c%d", ticket, claim)
}

func setupPending(q SpecReader, ticket string, claim int) (bool, error) {
	var pending bool
	err := q.QueryRow("SELECT EXISTS(SELECT 1 FROM kv WHERE key=?)", setupPendingKey(ticket, claim)).Scan(&pending)
	return pending, err
}

// Check the tree before the marker: creation writes pending first and clears
// it only after setup. Reading these in the opposite order can admit a new tree.
func (f Factory) worktreeReady(ticket string, claim int) (bool, error) {
	if !worktreeExists(f.Worktree(ticket, claim)) {
		return false, nil
	}
	pending, err := setupPending(f.Store.DB, ticket, claim)
	return !pending, err
}

func (f Factory) addWorktree(ctx context.Context, e store.Effect) error {
	path := f.Worktree(e.Ticket, e.Claim)
	var base string
	if err := f.Store.DB.QueryRowContext(ctx, "SELECT base_sha FROM assignment WHERE ticket=? AND claim=?", e.Ticket, e.Claim).Scan(&base); err != nil {
		return err
	}
	branch, err := f.TicketBranch(f.Store.DB, e.Ticket, e.Claim)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if _, err := repoGit(ctx, f.Store.RepoPath, "fetch", "-q", "origin"); err != nil {
		return err
	}
	_, err = repoGit(ctx, f.Store.RepoPath, "worktree", "add", "-q", "-B", branch, path, base)
	return err
}

func (f Factory) createWorktree(ctx context.Context, e store.Effect) error {
	path := f.Worktree(e.Ticket, e.Claim)
	pending, err := setupPending(f.Store.DB, e.Ticket, e.Claim)
	if err != nil {
		return err
	}
	if worktreeExists(path) && !pending {
		return nil
	}
	if len(f.Config.WorktreeSetup) == 0 && !pending {
		return f.addWorktree(ctx, e)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	// Lock the existing directory so setup leaves no per-claim lock files.
	// Keeping its inode stable also prevents unlink/reopen races between retries.
	lock, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if err == syscall.EWOULDBLOCK {
			return nil
		}
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	pending, err = setupPending(f.Store.DB, e.Ticket, e.Claim)
	if err != nil {
		return err
	}
	if worktreeExists(path) && !pending {
		return nil
	}
	key := setupPendingKey(e.Ticket, e.Claim)
	req := store.Request{Actor: "pass", Command: "worktree", Ticket: e.Ticket, Claim: e.Claim}
	if !pending {
		if err := f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error { return setKV(tx, key, "pending") }); err != nil {
			return err
		}
	}
	// A process may have stopped during setup. Start again from the saved base.
	if worktreeExists(path) {
		if _, err := repoGit(ctx, f.Store.RepoPath, "worktree", "remove", "--force", path); err != nil {
			return err
		}
	}
	if err := f.addWorktree(ctx, e); err != nil {
		return err
	}
	if len(f.Config.WorktreeSetup) > 0 {
		var owner string
		if err := f.Store.DB.QueryRowContext(ctx, "SELECT owner FROM assignment WHERE ticket=? AND claim=?", e.Ticket, e.Claim).Scan(&owner); err != nil {
			return err
		}
		err = f.runWorktreeSetup(ctx, path, owner)
		if err != nil {
			// Cleanup must still run after a setup timeout or caller cancellation.
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			_, removeErr := repoGit(cleanCtx, f.Store.RepoPath, "worktree", "remove", "--force", path)
			var branchErr error
			if removeErr == nil {
				branch, err := f.TicketBranch(f.Store.DB, e.Ticket, e.Claim)
				if err != nil {
					branchErr = err
				} else {
					_, branchErr = repoGit(cleanCtx, f.Store.RepoPath, "branch", "-D", "--", branch)
				}
			}
			cause := errors.Join(err, removeErr, branchErr)
			itemErr := f.Store.Bookkeep(cleanCtx, req, func(tx *store.Tx) error {
				prefix := fmt.Sprintf("%s/c%d:", e.Ticket, e.Claim)
				var exists bool
				if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM item WHERE kind='worktree_setup' AND ticket=? AND state='open' AND substr(body,1,instr(body,':'))=?)", e.Ticket, prefix).Scan(&exists); err != nil {
					return err
				}
				if exists {
					return nil
				}
				_, err := addItem(tx, "worktree_setup", e.Ticket, prefix+" "+cause.Error(), false)
				return err
			})
			return errors.Join(cause, itemErr)
		}
	}
	return f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error {
		if _, err := tx.Exec("DELETE FROM kv WHERE key=?", key); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE item SET state='answered',answer='setup succeeded',answered_by=?,answered_at=? WHERE kind='worktree_setup' AND ticket=? AND state='open' AND substr(body,1,instr(body,':'))=?", tx.Actor(), tx.At(), e.Ticket, fmt.Sprintf("%s/c%d:", e.Ticket, e.Claim))
		return err
	})
}

type setupTail struct{ text string }

func (b *setupTail) Write(p []byte) (int, error) {
	b.text += string(p)
	lines := strings.Split(strings.TrimSuffix(b.text, "\n"), "\n")
	if len(lines) > 20 {
		b.text = strings.Join(lines[len(lines)-20:], "\n")
		if len(p) > 0 && p[len(p)-1] == '\n' {
			b.text += "\n"
		}
	}
	return len(p), nil
}
func (f Factory) runWorktreeSetup(ctx context.Context, path, owner string) error {
	ctx, cancel := context.WithTimeout(ctx, worktreeSetupTimeout)
	defer cancel()
	argv := f.Config.WorktreeSetup
	a, _ := f.Config.Agent(owner)
	var err error
	a, err = appliedConfig(f.Store.DB, a)
	if err != nil {
		return err
	}
	env := f.agentEnvironment(a)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	// LookPath uses the parent's PATH; resolve the command with the agent PATH.
	if !strings.ContainsRune(argv[0], os.PathSeparator) {
		cmd.Err = exec.ErrNotFound
		for _, dir := range filepath.SplitList(env["PATH"]) {
			candidate := filepath.Join(dir, argv[0])
			if !filepath.IsAbs(candidate) {
				candidate = filepath.Join(path, candidate)
			}
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
				cmd.Path = candidate
				cmd.Err = nil
				break
			}
		}
	}
	cmd.Dir, cmd.Env, cmd.WaitDelay = path, os.Environ(), time.Second
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var tail setupTail
	cmd.Stdout, cmd.Stderr = &tail, &tail
	err = cmd.Run()
	if (err != nil || ctx.Err() != nil) && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("worktree_setup %q: %w\n%s", argv, err, tail.text)
	}
	return nil
}
