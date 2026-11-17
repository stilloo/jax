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

var worktreeExists = func(path string) bool {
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
func (f Factory) deliverThrough(ctx context.Context, req store.Request, id int64) (bool, error) {
	var agent string
	var restarting bool
	err := f.Store.DB.QueryRowContext(ctx, "SELECT agent,EXISTS(SELECT 1 FROM kv WHERE key='restart_pending:'||agent) FROM outbox WHERE id=?", id).Scan(&agent, &restarting)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil || restarting {
		return false, err
	}
	// A spawn's role can have a newer id than the message that triggered delivery.
	prefix := "You are " + agent + " in jax."
	rows, err := f.Store.DB.QueryContext(ctx, "SELECT id FROM outbox WHERE agent=? AND delivered_at IS NULL AND (id<=? OR instr(text,?)=1) ORDER BY (instr(text,?)=1) DESC,id", agent, id, prefix, prefix)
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
	var restarting, rolePending bool
	err = f.Store.DB.QueryRowContext(ctx, `SELECT a.handle,a.last_state,o.text,o.needs_worktree,o.ticket,o.agent,o.attempts,
        EXISTS(SELECT 1 FROM kv WHERE key='restart_pending:'||o.agent),
        EXISTS(SELECT 1 FROM outbox AS r WHERE r.agent=o.agent AND r.id<>o.id AND r.delivered_at IS NULL AND instr(r.text,'You are '||o.agent||' in jax.')=1)
        FROM outbox AS o LEFT JOIN agent AS a ON a.name=o.agent WHERE o.id=? AND o.delivered_at IS NULL`, id).Scan(&handle, &state, &text, &gate, &ticket, &agent, &attempts, &restarting, &rolePending)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("outbox %d: %w", id, err)
	}
	if gate.Valid && gate.String != "" {
		var superseded bool
		if err := f.Store.DB.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM assignment a JOIN ticket t ON t.id=a.ticket WHERE a.ticket||'/c'||a.claim=? AND (t.claim<>a.claim OR COALESCE(t.owner,'')<>? OR t.status IN ('merged','cancelled')))", gate.String, agent).Scan(&superseded); err != nil {
			return false, err
		}
		if superseded {
			if err := f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error { _, err := tx.Exec("DELETE FROM outbox WHERE id=?", id); return err }); err != nil {
				return false, err
			}
			return true, os.Remove(file.Name())
		}
	}
	if restarting || rolePending {
		return false, nil
	}
	if attempts >= 5 {
		return false, nil
	}
	if !handle.Valid || handle.String == "" || state.String == contract.StateExited {
		return false, nil
	}
	if gate.Valid && gate.String != "" {
		separator := strings.LastIndex(gate.String, "/c")
		if separator < 0 {
			return false, fmt.Errorf("invalid worktree gate: %s", gate.String)
		}
		claim, err := strconv.Atoi(gate.String[separator+2:])
		if err != nil {
			return false, err
		}
		ready, err := f.worktreeReady(gate.String[:separator], claim)
		if err != nil || !ready {
			return false, err
		}
	}

	var marker int64
	if err := f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error {
		return tx.QueryRow("INSERT INTO log(at,actor,command,ticket,kind,result,detail) VALUES(?,?,'deliver',?,'delivering','applied',?) RETURNING id", tx.At(), agent, ticket, fmt.Sprintf(`{"outbox":%d}`, id)).Scan(&marker)
	}); err != nil {
		return false, fmt.Errorf("outbox %d marker: %w", id, err)
	}
	callErr := backend.Call(ctx, f.Config.Runtime, "doorbell", contract.DoorbellReq{Handle: handle.String, Text: text.String}, nil)
	err = f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error {
		if callErr == nil {
			result, err := tx.Exec("UPDATE outbox SET delivered_at=? WHERE id=? AND agent=? AND text=?", tx.At(), id, agent, text.String)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil || n == 0 {
				return err
			}
			detail := fmt.Sprintf(`{"outbox":%d,"marker":%d}`, id, marker)
			_, err = tx.Exec("INSERT INTO log(at,actor,command,ticket,kind,result,detail) VALUES(?,?,'deliver',?,'delivered','applied',?)", tx.At(), agent, ticket, detail)
			return err
		}
		if _, err := tx.Exec("UPDATE outbox SET attempts=attempts+1 WHERE id=? AND agent=? AND text=?", id, agent, text.String); err != nil {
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
