package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/stilloo/jax/internal/store"
)

func (f Factory) ensureAgentCheckout(ctx context.Context, name, home string) error {
	_, cause := f.prepareCheckout(ctx, home)
	// Keep failures visible even when Git stopped because the caller cancelled.
	itemCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	itemErr := f.Store.Bookkeep(itemCtx, store.Request{Actor: "pass", Command: "agent checkout"}, func(tx *store.Tx) error {
		prefix := name + ":"
		if cause == nil {
			_, err := tx.Exec("UPDATE item SET state='answered',answer='checkout succeeded',answered_by=?,answered_at=? WHERE kind='agent_checkout' AND state='open' AND substr(body,1,instr(body,':'))=?", tx.Actor(), tx.At(), prefix)
			return err
		}
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM item WHERE kind='agent_checkout' AND state='open' AND substr(body,1,instr(body,':'))=?)", prefix).Scan(&exists); err != nil {
			return err
		}
		body := prefix + " " + cause.Error()
		if exists {
			_, err := tx.Exec("UPDATE item SET body=? WHERE kind='agent_checkout' AND state='open' AND substr(body,1,instr(body,':'))=?", body, prefix)
			return err
		}
		_, err := addItem(tx, "agent_checkout", "", body, false)
		return err
	})
	return errors.Join(cause, itemErr)
}

func (f Factory) prepareCheckout(ctx context.Context, home string) (string, error) {
	checkout := filepath.Join(home, "repo")
	if _, err := os.Stat(checkout); os.IsNotExist(err) {
		origin, err := repoGit(ctx, f.Store.RepoPath, "remote", "get-url", "origin")
		if err != nil {
			return "", fmt.Errorf("clone origin: %w", err)
		}
		staging, err := os.MkdirTemp(home, ".repo-*")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(staging)
		source := f.Store.RepoPath
		if filepath.Base(source) == ".git" {
			source = filepath.Dir(source)
		}
		if _, err = gitOutput(ctx, source, "", nil, "clone", "--reference-if-able", f.Store.RepoPath, "--", strings.TrimSpace(string(origin)), staging); err != nil {
			return "", fmt.Errorf("clone: %w", err)
		}
		if err = os.Rename(staging, checkout); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	git := func(args ...string) ([]byte, error) { return gitOutput(ctx, checkout, "", nil, args...) }
	// Each checkout must own its excludes; a linked worktree would share them.
	dir, err := git("rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	owned, err := filepath.EvalSymlinks(filepath.Join(checkout, ".git"))
	if err != nil {
		return "", err
	}
	if filepath.Clean(strings.TrimSpace(string(dir))) != owned {
		return "", fmt.Errorf("agent checkout must be a clone: %s", checkout)
	}
	exclude := filepath.Join(checkout, ".git", "info", "exclude")
	data, err := os.ReadFile(exclude)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if !strings.Contains("\n"+string(data)+"\n", "\n/.codex/\n") {
		if len(data) > 0 && data[len(data)-1] != '\n' {
			data = append(data, '\n')
		}
		if err := writeIfChanged(exclude, append(data, []byte("/.codex/\n")...)); err != nil {
			return "", err
		}
	}
	if _, err := git("fetch", "origin"); err != nil {
		return "", fmt.Errorf("fetch origin: %w", err)
	}
	if _, err := git("remote", "set-head", "origin", "--auto"); err != nil {
		return "", err
	}
	target, err := git("symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err != nil {
		return "", err
	}
	// A detached checkout can hold agent work too.
	branch, err := git("symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return checkout, nil
	}
	if strings.TrimSpace(string(branch)) != strings.TrimPrefix(strings.TrimSpace(string(target)), "origin/") {
		return checkout, nil
	}
	status, err := git("status", "--porcelain")
	if err != nil {
		return "", err
	}
	if len(status) != 0 {
		return checkout, nil
	}
	ref := strings.TrimSpace(string(target))
	if _, err := git("merge-base", "--is-ancestor", "HEAD", ref); err != nil {
		return checkout, nil
	}
	if err := restoreManagedHooks(ctx, checkout); err != nil {
		return "", err
	}
	if _, err := git("merge", "--ff-only", ref); err != nil {
		return "", err
	}
	return checkout, nil
}
