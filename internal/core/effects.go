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
	"syscall"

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
	blocked := map[string]bool{}
	for _, effect := range effects {
		var err error
		switch effect.Kind {
		case "worktree":
			if err = f.createWorktree(ctx, effect); err != nil {
				detail := fmt.Sprintf("worktree %s/c%d: %v", effect.Ticket, effect.Claim, err)
				source := req
				source.Ticket = effect.Ticket
				source.Claim = effect.Claim
				if logErr := f.Store.Bookkeep(ctx, source, func(tx *store.Tx) error { return tx.Log("side_effect", "failed:"+err.Error(), detail) }); logErr != nil {
					detail += "; logging failed: " + logErr.Error()
				}
				err = errors.New(detail)
			}
		case "runtime-stop":
			err = f.controlStop(ctx, effect)
		case "timer-start":
			err = f.startTimer(ctx)
		case "outbox":
			var agent string
			err = f.Store.DB.QueryRowContext(ctx, "SELECT agent FROM outbox WHERE id=?", effect.OutboxID).Scan(&agent)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err == nil && !blocked[agent] {
				var delivered bool
				delivered, err = f.deliverThrough(ctx, req, effect.OutboxID)
				blocked[agent] = !delivered
			}
		}
		if err != nil {
			warnings = append(warnings, err)
		}
	}
	if req.Command == "down" {
		if err := f.releaseTrust(ctx); err != nil {
			warnings = append(warnings, err)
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
	if _, err := repoGit(ctx, f.Store.RepoPath, "fetch", "-q", "origin"); err != nil {
		return err
	}
	_, err := repoGit(ctx, f.Store.RepoPath, "worktree", "add", "-q", "-B", fmt.Sprintf("jax/%s-c%d", effect.Ticket, effect.Claim), path, base)
	return err
}
func (f Factory) deliver(ctx context.Context, req store.Request, id int64) error {
	_, err := f.deliverThrough(ctx, req, id)
	return err
}

func (f Factory) deliverThrough(ctx context.Context, req store.Request, id int64) (bool, error) {
	rows, err := f.Store.DB.QueryContext(ctx, "SELECT id FROM outbox WHERE agent=(SELECT agent FROM outbox WHERE id=?) AND id<=? AND delivered_at IS NULL AND attempts<5 ORDER BY id", id, id)
	var pending []int64
	if err := eachRow(rows, err, func() error {
		var next int64
		if err := rows.Scan(&next); err != nil {
			return err
		}
		pending = append(pending, next)
		return nil
	}); err != nil {
		return false, err
	}
	for _, next := range pending {
		delivered, err := f.deliverOne(ctx, req, next)
		if err != nil || !delivered {
			return false, err
		}
	}
	return true, nil
}

func (f Factory) deliverOne(ctx context.Context, req store.Request, id int64) (bool, error) {
	dir := filepath.Join(filepath.Dir(f.Store.Path), "outbox-locks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return false, err
	}
	file, err := os.OpenFile(filepath.Join(dir, strconv.FormatInt(id, 10)), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return false, err
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if err == syscall.EWOULDBLOCK {
			return false, nil
		}
		return false, err
	}
	defer syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	var handle, state, text, gate, ticket sql.NullString
	var agent string
	var attempts int
	err = f.Store.DB.QueryRowContext(ctx, "SELECT a.handle,a.last_state,o.text,o.needs_worktree,o.ticket,o.agent,o.attempts FROM outbox AS o LEFT JOIN agent AS a ON a.name=o.agent WHERE o.id=? AND o.delivered_at IS NULL AND o.attempts<5", id).Scan(&handle, &state, &text, &gate, &ticket, &agent, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("outbox %d: %w", id, err)
	}
	if !handle.Valid || handle.String == "" || state.String == contract.StateExited {
		return false, nil
	}
	if gate.Valid && gate.String != "" && !worktreeExists(filepath.Join(f.Store.Home, "worktrees", f.Store.Key, strings.Replace(gate.String, "/c", "-c", 1))) {
		return false, nil
	}
	var marker int64
	if err := f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error {
		result, err := tx.Exec("INSERT INTO log(at,actor,command,ticket,kind,result,detail) VALUES(?,?,'deliver',?,'delivering','applied',?)", tx.At(), agent, ticket, fmt.Sprintf(`{"outbox":%d}`, id))
		if err != nil {
			return err
		}
		marker, err = result.LastInsertId()
		return err
	}); err != nil {
		return false, fmt.Errorf("outbox %d marker: %w", id, err)
	}
	callErr := backend.Call(ctx, f.Config.Runtime, "doorbell", contract.DoorbellReq{Handle: handle.String, Text: text.String}, nil)
	err = f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error {
		if callErr == nil {
			if _, err := tx.Exec("UPDATE outbox SET delivered_at=? WHERE id=?", tx.At(), id); err != nil {
				return err
			}
			detail := fmt.Sprintf(`{"outbox":%d,"marker":%d}`, id, marker)
			_, err := tx.Exec("INSERT INTO log(at,actor,command,ticket,kind,result,detail) VALUES(?,?,'deliver',?,'delivered','applied',?)", tx.At(), agent, ticket, detail)
			return err
		}
		if _, err := tx.Exec("UPDATE outbox SET attempts=attempts+1 WHERE id=?", id); err != nil {
			return err
		}
		result := "failed:" + callErr.Error()
		if attempts+1 == 5 {
			result = "failed:gave up"
		}
		return tx.Log("side_effect", result, fmt.Sprintf("outbox %d: %v", id, callErr))
	})
	if err != nil {
		return false, fmt.Errorf("outbox %d bookkeeping: %w", id, err)
	}
	if callErr != nil {
		return false, fmt.Errorf("outbox %d doorbell: %w", id, callErr)
	}
	return true, os.Remove(file.Name())
}
