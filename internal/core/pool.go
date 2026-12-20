package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/stilloo/jax/internal/store"
)

func (f Factory) poolWorker(q SpecReader, name string) (bool, error) {
	config, ok := f.Config.Agent(name)
	if !ok || !config.Pool || config.Role != "worker" {
		return false, nil
	}
	applied, err := appliedConfig(q, config)
	return applied.Role == "worker", err
}

func (f Factory) poolWorkers(q SpecReader) ([]string, error) {
	var names []string
	for _, config := range f.Config.Agents {
		if !config.Pool {
			continue
		}
		ok, err := f.poolWorker(q, config.Name)
		if err != nil {
			return nil, err
		}
		if ok {
			names = append(names, config.Name)
		}
	}
	return names, nil
}

func stoppedBy(q SpecReader, name string) (string, error) {
	var by string
	err := q.QueryRow("SELECT COALESCE((SELECT value FROM kv WHERE key=?),'')", "stopped_by:"+name).Scan(&by)
	return by, err
}

func livePoolTicket(q SpecReader, name string) (string, error) {
	var ticket string
	err := q.QueryRow("SELECT id FROM ticket WHERE owner=? AND status NOT IN ('open','merged','cancelled') ORDER BY rowid LIMIT 1", name).Scan(&ticket)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return ticket, err
}

func (f Factory) startablePoolWorkers(q SpecReader, exclude string) ([]string, error) {
	workers, err := f.poolWorkers(q)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, name := range workers {
		if name == exclude {
			continue
		}
		var ok bool
		err := q.QueryRow(`SELECT desired='stopped' AND COALESCE(stop_for,'')=''
   AND NOT EXISTS(SELECT 1 FROM log WHERE actor=agent.name AND kind='dead' AND at>=COALESCE(spawned_at,''))
   AND NOT EXISTS(SELECT 1 FROM ticket WHERE owner=agent.name AND status NOT IN ('open','merged','cancelled'))
   AND EXISTS(SELECT 1 FROM kv WHERE key='stopped_by:'||agent.name AND value IN ('pool','scheduler'))
   FROM agent WHERE name=?`, name).Scan(&ok)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if ok {
			names = append(names, name)
		}
	}
	return names, nil
}

// A cleanly retired session can leave an exited observation after its handle
// is cleared. Starting it makes it available before the next pass spawns it.
func startAgent(tx *store.Tx, name string, stoppedOnly bool) error {
	result, err := tx.Exec(`UPDATE agent SET desired='running',
  last_state=CASE WHEN handle IS NULL AND last_state='exited' THEN NULL ELSE last_state END
  WHERE name=? AND (NOT ? OR desired='stopped')`, name, stoppedOnly)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 && stoppedOnly {
		return store.Retry{}
	}
	_, err = tx.Exec("DELETE FROM kv WHERE key=?", "stopped_by:"+name)
	return err
}

func startPoolWorker(tx *store.Tx, name string) error {
	return startAgent(tx, name, true)
}

func (f Factory) applyPoolUp(tx *store.Tx) ([]AgentConfig, error) {
	mode, err := scheduleMode(tx)
	if err != nil {
		return nil, err
	}
	var stopped []AgentConfig
	for _, config := range f.Config.Agents {
		pool, err := f.poolWorker(tx, config.Name)
		if err != nil {
			return nil, err
		}
		ticket := ""
		if mode == "agent" && pool {
			ticket, err = livePoolTicket(tx, config.Name)
			if err != nil {
				return nil, err
			}
		}
		if mode != "agent" || !pool || ticket != "" {
			if _, err := tx.Exec("DELETE FROM kv WHERE key=?", "stopped_by:"+config.Name); err != nil {
				return nil, err
			}
			continue
		}
		if _, err := tx.Exec("UPDATE agent SET desired='stopped' WHERE name=?", config.Name); err != nil {
			return nil, err
		}
		by, err := stoppedBy(tx, config.Name)
		if err != nil {
			return nil, err
		}
		if by != "human" {
			if err := setKV(tx, "stopped_by:"+config.Name, "pool"); err != nil {
				return nil, err
			}
		}
		stopped = append(stopped, config)
	}
	return stopped, nil
}

func (f Factory) passPoolAssign(ctx context.Context, live bool, cutoff, itemID string) error {
	workers, err := f.poolWorkers(f.Store.DB)
	if err != nil || len(workers) == 0 {
		return err
	}
	rows, err := f.Store.DB.QueryContext(ctx, "SELECT t.id FROM ticket t WHERE "+readyTicketSQL+" AND (? OR EXISTS(SELECT 1 FROM kv WHERE key='sched_waiting_since:'||t.id AND value<=?)) ORDER BY t.rowid", !live, cutoff)
	var tickets []string
	if err := eachRow(rows, err, func() error {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		tickets = append(tickets, id)
		return nil
	}); err != nil {
		return err
	}
	for _, id := range tickets {
		candidates, err := f.startablePoolWorkers(f.Store.DB, "")
		if err != nil {
			return err
		}
		if len(candidates) == 0 {
			break
		}
		target := candidates[0]
		base, prepErr := f.PrepareAssign(ctx, id)
		base.Err = prepErr
		req := store.Request{Actor: "pass", Command: "assign", Ticket: id}
		nextItemID := itemID
		result, err := f.Store.Write(ctx, req, func(tx *store.Tx) (string, error) {
			running, err := schedulerRunning(tx)
			if err != nil || !running {
				return "no-op", err
			}
			reason, err := f.assignmentReason(tx, id)
			if err != nil || reason == "" {
				return "no-op", err
			}
			available, err := f.availableWorkers(tx)
			if err != nil || len(available) > 0 {
				return "no-op", err
			}
			candidates, err := f.startablePoolWorkers(tx, "")
			if err != nil || !slices.Contains(candidates, target) {
				return "no-op", err
			}
			t, err := ReadTicket(tx, id)
			if err != nil {
				return "", err
			}
			if ok, _ := Allowed(Actor{"pass", "pass"}, "assign", PermissionArgs{TicketStatus: t.Status}); !ok {
				return "", store.Rejected{Reason: "ticket is not open"}
			}
			if err := startPoolWorker(tx, target); err != nil {
				return "", err
			}
			applied, err := f.Assign(tx, id, target, base)
			if err != nil {
				return "", err
			}
			if applied == "applied" {
				nextItemID, err = fallbackItem(tx, itemID, fmt.Sprintf("assigned %s to %s (started from the pool): %s", id, target, reason))
			}
			return applied, err
		})
		if err != nil {
			if err := f.passFailure(ctx, "assign "+id, err); err != nil {
				return err
			}
			continue
		}
		if result.Code == 0 {
			itemID = nextItemID
		}
		f.AfterCommit(ctx, req, result.Effects)
	}
	return nil
}
