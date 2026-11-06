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

	"github.com/stilloo/jax/contract"
	backend "github.com/stilloo/jax/internal/runtime"
	"github.com/stilloo/jax/internal/store"
)

func (f Factory) Worktree(ticket string, claim int) string {
	return filepath.Join(f.Store.Home, "worktrees", f.Store.Key, fmt.Sprintf("%s-c%d", ticket, claim))
}
func worktreeExists(path string) bool {
	_, err := os.Stat(filepath.Join(path, ".git"))
	return err == nil
}
func (f Factory) AfterCommit(ctx context.Context, req store.Request, effects []store.Effect) []error {
	var warnings []error
	for _, kind := range []string{"worktree", "outbox"} {
		for _, effect := range effects {
			if effect.Kind != kind {
				continue
			}
			var err error
			if kind == "worktree" {
				err = f.createWorktree(ctx, effect)
				if err != nil {
					detail := fmt.Sprintf("worktree %s/c%d: %v", effect.Ticket, effect.Claim, err)
					source := req
					source.Ticket = effect.Ticket
					source.Claim = effect.Claim
					logErr := f.Store.Bookkeep(ctx, source, func(tx *store.Tx) error { return tx.Log("side_effect", "failed:"+err.Error(), detail) })
					if logErr != nil {
						detail += "; logging failed: " + logErr.Error()
					}
					err = errors.New(detail)
				}
			} else {
				err = f.deliver(ctx, req, effect.OutboxID)
			}
			if err != nil {
				warnings = append(warnings, err)
			}
		}
	}
	return warnings
}
func (f Factory) createWorktree(ctx context.Context, effect store.Effect) error {
	path := f.Worktree(effect.Ticket, effect.Claim)
	if worktreeExists(path) {
		return nil
	}
	var base string
	if err := f.Store.DB.QueryRowContext(ctx, "SELECT base_sha FROM assignment WHERE ticket=? AND claim=?", effect.Ticket, effect.Claim).Scan(&base); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if _, err := gitOutput(ctx, f.RepoDir, "", nil, "fetch", "-q", "origin"); err != nil {
		return err
	}
	_, err := gitOutput(ctx, f.RepoDir, "", nil, "worktree", "add", "-q", "-b", fmt.Sprintf("jax/%s-c%d", effect.Ticket, effect.Claim), path, base)
	return err
}
func (f Factory) deliver(ctx context.Context, req store.Request, id int64) error {
	var handle, text, gate sql.NullString
	var attempts int
	ready := false
	err := f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error {
		if err := f.EnsureAgents(tx); err != nil {
			return err
		}
		err := tx.QueryRow("SELECT a.handle,o.text,o.needs_worktree,o.attempts FROM outbox AS o LEFT JOIN agent AS a ON a.name=o.agent WHERE o.id=? AND o.delivered_at IS NULL AND o.attempts<5", id).Scan(&handle, &text, &gate, &attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !handle.Valid || handle.String == "" {
			return nil
		}
		if gate.Valid && gate.String != "" {
			split := strings.LastIndex(gate.String, "/c")
			if split < 0 {
				return fmt.Errorf("invalid worktree gate: %s", gate.String)
			}
			claim, err := strconv.Atoi(gate.String[split+2:])
			if err != nil {
				return err
			}
			if !worktreeExists(f.Worktree(gate.String[:split], claim)) {
				return nil
			}
		}
		ready = true
		return nil
	})
	if err != nil {
		return fmt.Errorf("outbox %d: %w", id, err)
	}
	if !ready {
		return nil
	}
	callErr := backend.Call(ctx, f.Config.Runtime, "doorbell", contract.DoorbellReq{Handle: handle.String, Text: text.String}, nil)
	err = f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error {
		var count int
		err := tx.QueryRow("SELECT attempts FROM outbox WHERE id=? AND delivered_at IS NULL AND attempts<5", id).Scan(&count)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if callErr == nil {
			_, err := tx.Exec("UPDATE outbox SET delivered_at=? WHERE id=?", tx.At(), id)
			return err
		}
		if _, err := tx.Exec("UPDATE outbox SET attempts=attempts+1 WHERE id=?", id); err != nil {
			return err
		}
		result := "failed:" + callErr.Error()
		if count+1 == 5 {
			result = "failed:gave up"
		}
		return tx.Log("side_effect", result, fmt.Sprintf("outbox %d: %v", id, callErr))
	})
	if err != nil {
		return fmt.Errorf("outbox %d bookkeeping: %w", id, err)
	}
	if callErr != nil {
		return fmt.Errorf("outbox %d doorbell: %w", id, callErr)
	}
	return nil
}
