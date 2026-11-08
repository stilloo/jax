package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/stilloo/jax/internal/store"
)

type passWindow struct {
	At, Floor time.Time
	Elapsed   int64
	Wake      bool
}

func parsed(value string) time.Time { at, _ := time.Parse(time.RFC3339, value); return at }
func later(a, b time.Time) time.Time {
	if a.Before(b) {
		return b
	}
	return a
}
func (f Factory) times(ctx context.Context) (passWindow, error) {
	if f.window != nil {
		return *f.window, nil
	}
	clock := f.Store.Clock
	if clock == nil {
		clock = f.Config.Clock()
	}
	now, err := clock.Now()
	if err != nil {
		return passWindow{}, err
	}
	var floor string
	err = f.Store.DB.QueryRowContext(ctx, "SELECT COALESCE((SELECT value FROM kv WHERE key='last_wake_at'),'')").Scan(&floor)
	return passWindow{At: now, Floor: parsed(floor)}, err
}
func (f Factory) beginPass(ctx context.Context) (passWindow, error) {
	w, err := f.times(ctx)
	if err != nil {
		return w, err
	}
	interval, err := f.Config.interval()
	if err != nil {
		return w, err
	}
	err = f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass wake"}, func(tx *store.Tx) error {
		var previous, active string
		if err := tx.QueryRow("SELECT COALESCE((SELECT value FROM kv WHERE key='last_pass_at'),''),COALESCE((SELECT value FROM kv WHERE key='last_active_at'),'')").Scan(&previous, &active); err != nil {
			return err
		}
		w.Wake = previous != "" && w.At.Sub(parsed(previous)) > 3*interval
		if w.Wake {
			if err := setKV(tx, "last_wake_at", w.At.UTC().Format(time.RFC3339)); err != nil {
				return err
			}
			return tx.Log("wake", "applied", previous)
		}
		if active == "" {
			active = previous
		}
		if active != "" {
			w.Elapsed = int64(min(max(time.Duration(0), w.At.Sub(later(parsed(active), w.Floor))), 3*interval) / time.Second)
		}

		return nil
	})
	return w, err
}
func notice(tx *store.Tx, kind, ticket string, claim int, reason, body string) error {
	var count int
	if err := tx.QueryRow("SELECT count(*) FROM log WHERE kind=? AND ticket=? AND claim=? AND json_extract(detail,'$.reason')=?", kind, ticket, claim, reason).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	if _, err := addItem(tx, kind, ticket, body, false); err != nil {
		return err
	}
	_, err := event(tx, "pass", kind, ticket, claim, map[string]string{"reason": reason})
	return err
}

const freshSQL = `NOT EXISTS(SELECT 1 FROM spec s WHERE s.version>t.spec_read AND EXISTS(SELECT 1 FROM json_each(s.affects) WHERE value IN(t.id,'*')))`

func (f Factory) passBudgets(ctx context.Context) error {
	w, err := f.times(ctx)
	if err != nil || w.Wake {
		return err
	}
	return f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass budgets"}, func(tx *store.Tx) error {
		var accounted string
		if err := tx.QueryRow("SELECT COALESCE((SELECT value FROM kv WHERE key='last_active_at'),'')").Scan(&accounted); err != nil {
			return err
		}
		elapsed := w.Elapsed
		if accounted != "" {
			elapsed = min(elapsed, max(int64(0), int64(w.At.Sub(parsed(accounted))/time.Second)))
		}
		rows, err := tx.Query("SELECT t.id,t.claim,t.size,t.active_s FROM ticket t WHERE t.status='in_progress' AND " + freshSQL)
		err = eachRow(rows, err, func() error {
			var id, size string
			var claim int
			var active int64
			if err := rows.Scan(&id, &claim, &size, &active); err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE ticket SET active_s=active_s+? WHERE id=?", elapsed, id); err != nil {
				return err
			}
			limit := map[string]int64{"s": 7200, "m": 14400, "l": 28800}[size]
			if active+elapsed > limit {
				return notice(tx, "over_time", id, claim, "budget", fmt.Sprintf("%s: over its %s budget", id, size))
			}
			return nil
		})
		if err != nil {
			return err
		}
		return setKV(tx, "last_active_at", w.At.UTC().Format(time.RFC3339))
	})
}
func hungAt(now, floor time.Time, hook, hookAt, spawnAt string) bool {
	at := later(parsed(hookAt), parsed(spawnAt))

	limit := 15 * time.Minute
	if hook == "pre_tool" {
		limit = 2 * time.Hour
	}
	return !at.IsZero() && now.Sub(later(at, floor)) > limit
}
func (f Factory) passProgress(ctx context.Context) error {
	w, err := f.times(ctx)
	if err != nil || w.Wake {
		return err
	}
	return f.passStep(ctx, "progress", func(tx *store.Tx) (string, error) {
		rows, err := tx.Query(`SELECT t.id,t.claim,t.owner,COALESCE(a.last_push_sha,''),COALESCE(a.last_push_at,t.started_at),COALESCE(g.last_hook,''),COALESCE(g.last_hook_at,''),COALESCE(g.spawned_at,'') FROM ticket t JOIN assignment a ON a.ticket=t.id AND a.claim=t.claim JOIN agent g ON g.name=t.owner WHERE t.status='in_progress' AND g.desired='running' AND g.handle IS NOT NULL AND g.last_state IN ('working','idle','blocked','unsupported') AND ` + freshSQL)
		err = eachRow(rows, err, func() error {
			var id, owner, head, push, hook, hookAt, spawn string
			var claim int
			if err := rows.Scan(&id, &claim, &owner, &head, &push, &hook, &hookAt, &spawn); err != nil {
				return err
			}
			if hungAt(w.At, w.Floor, hook, hookAt, spawn) || w.At.Sub(later(parsed(push), w.Floor)) <= time.Hour {
				return nil
			}
			var asked string
			var marker int64
			err := tx.QueryRow("SELECT at,id FROM log WHERE kind='progress_asked' AND ticket=? AND claim=? AND json_extract(detail,'$.push_at')=? ORDER BY id DESC LIMIT 1", id, claim, push).Scan(&asked, &marker)
			if errors.Is(err, sql.ErrNoRows) {
				if err := tx.Outbox(owner, id+": status? (no push for 1 h)", "", id); err != nil {
					return err
				}
				_, err := event(tx, "pass", "progress_asked", id, claim, map[string]string{"head": head, "push_at": push})
				return err
			}
			if err != nil {
				return err
			}
			if w.At.Sub(later(parsed(asked), w.Floor)) <= time.Hour {
				return nil
			}
			var requests int
			if err := tx.QueryRow("SELECT count(*) FROM log WHERE kind='request' AND actor=? AND ticket=? AND claim=? AND command LIKE 'req %' AND result NOT LIKE 'rejected:%' AND id>? AND at<=?", owner, id, claim, marker, later(parsed(asked), w.Floor).Add(time.Hour).Format(time.RFC3339)).Scan(&requests); err != nil {
				return err
			}
			if requests == 0 {
				return notice(tx, "over_time", id, claim, "no_progress", id+": no progress for 2 h")
			}
			return nil
		})
		return "applied", err
	})
}
