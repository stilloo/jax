package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/stilloo/jax/contract"
	backend "github.com/stilloo/jax/internal/runtime"
	"github.com/stilloo/jax/internal/store"
)

func agentEvent(tx *store.Tx, agent, kind string, detail any) (int64, error) {
	data, err := json.Marshal(detail)
	if err != nil {
		return 0, err
	}
	r, err := tx.Exec("INSERT INTO log(at,actor,command,kind,result,detail) VALUES(?,?,'pass agents',?,'applied',?)", tx.At(), agent, kind, string(data))
	if err != nil {
		return 0, err
	}
	return r.LastInsertId()
}
func agentDead(tx *store.Tx, agent, reason, body string, since int64) error {
	var n int
	cutoff := parsed(tx.At()).Add(-time.Hour).Format(time.RFC3339)
	if err := tx.QueryRow("SELECT count(*) FROM log WHERE actor=? AND kind='dead' AND json_extract(detail,'$.reason')=? AND (?=0 AND at>? OR ?>0 AND json_extract(detail,'$.restart')=?)", agent, reason, since, cutoff, since, since).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	if _, err := addItem(tx, "dead", "", body, false); err != nil {
		return err
	}
	_, err := agentEvent(tx, agent, "dead", map[string]any{"reason": reason, "restart": since})
	return err
}

// A generation's decision is durable before spawning, so failed spawns retry it.
func (f Factory) restartDecision(ctx context.Context, name string, gen int, reason string, commit bool) (bool, error) {
	allowed := true
	err := f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass restart"}, func(tx *store.Tx) error {
		var err error
		allowed, err = reserveRestart(tx, name, gen, reason, commit)
		return err
	})
	return allowed, err
}
func reserveRestart(tx *store.Tx, name string, gen int, reason string, commit bool) (bool, error) {
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM log WHERE actor=? AND kind='restart' AND json_extract(detail,'$.generation')=?", name, gen).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		return true, nil
	}
	if err := tx.QueryRow("SELECT count(*) FROM log WHERE actor=? AND kind='restart' AND at>?", name, parsed(tx.At()).Add(-time.Hour).Format(time.RFC3339)).Scan(&n); err != nil {
		return false, err
	}
	if n >= 2 {
		return false, agentDead(tx, name, "restart_limit", name+" restarted 3 times in an hour", 0)
	}
	if !commit {
		return true, nil
	}
	if _, err := agentEvent(tx, name, "restart", map[string]any{"generation": gen, "reason": reason}); err != nil {
		return false, err
	}
	_, err := tx.Exec("UPDATE agent SET restarts=restarts+1 WHERE name=?", name)
	return true, err
}

func clearHandle(tx *store.Tx, name, handle, reason string) error {
	r, err := tx.Exec("UPDATE agent SET handle=NULL,spawn_gen=spawn_gen+1 WHERE name=? AND handle=?", name, handle)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err == nil && n > 0 && name == "timer" {
		_, err = tx.Exec("DELETE FROM kv WHERE key='timer_handle' AND value=?", handle)
	}
	if err != nil || n == 0 {
		return err
	}
	var desired string
	var gen int
	if err := tx.QueryRow("SELECT desired,spawn_gen FROM agent WHERE name=?", name).Scan(&desired, &gen); err != nil {
		return err
	}
	if desired == "running" {
		_, err = reserveRestart(tx, name, gen, reason, true)
	}
	return err
}

type stopFailure struct{ error }

func stopError(err error) error {
	var failure stopFailure
	if errors.As(err, &failure) {
		return nil
	}
	return err
}

// Pending stop rows survive the cleared stop_for flag and a crash during the RPC.
func (f Factory) stopSession(ctx context.Context, name, handle, value, reason string, marker int64) error {
	req := store.Request{Actor: "pass", Command: "pass stop"}
	if marker == 0 {
		if err := f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error {
			var err error
			marker, err = agentEvent(tx, name, "stop", map[string]any{"for": value, "reason": reason, "handle": handle, "pending": true, "stopped": false})
			return err
		}); err != nil {
			return err
		}
	}
	if err := backend.Call(ctx, f.Config.Runtime, "stop", contract.StopReq{Handle: handle}, nil); err != nil {
		if logErr := f.passFailure(ctx, "runtime stop "+name, err); logErr != nil {
			return logErr
		}
		return stopFailure{fmt.Errorf("runtime stop %s: %w", name, err)}
	}
	return f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error {
		if err := clearHandle(tx, name, handle, reason); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE log SET detail=json_set(detail,'$.pending',json('false'),'$.stopped',json('true')) WHERE id=?", marker)
		return err
	})
}
func (f Factory) pendingStop(ctx context.Context, name, handle string) (int64, string, error) {
	var marker int64
	var reason string
	err := f.Store.DB.QueryRowContext(ctx, "SELECT id,json_extract(detail,'$.reason') FROM log WHERE actor=? AND kind='stop' AND json_extract(detail,'$.pending')=1 AND json_extract(detail,'$.handle')=? ORDER BY id DESC LIMIT 1", name, handle).Scan(&marker, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return marker, reason, err
}
func (f Factory) hung(ctx context.Context, name string) (bool, error) {
	w, err := f.times(ctx)
	if err != nil || w.Wake {
		return false, err
	}
	var hook, at, spawn string
	var eligible int
	if err := f.Store.DB.QueryRowContext(ctx, `SELECT COALESCE(last_hook,''),COALESCE(last_hook_at,''),COALESCE(spawned_at,''),(SELECT count(*) FROM ticket t WHERE t.owner=agent.name AND t.status='in_progress' AND `+freshSQL+`) FROM agent WHERE name=? AND desired='running'`, name).Scan(&hook, &at, &spawn, &eligible); errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if eligible == 0 {
		return false, nil
	}
	var id int64
	var restart string
	err = f.Store.DB.QueryRowContext(ctx, "SELECT id,at FROM log WHERE kind='restart' AND actor=? AND json_extract(detail,'$.reason')='hung' ORDER BY id DESC LIMIT 1", name).Scan(&id, &restart)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if id > 0 {
		var hooks int
		if err := f.Store.DB.QueryRowContext(ctx, "SELECT count(*) FROM log WHERE kind='hook' AND actor=? AND id>?", name, id).Scan(&hooks); err != nil {
			return false, err
		}
		if hooks == 0 {
			if w.At.Sub(later(parsed(restart), w.Floor)) >= 15*time.Minute {
				err = f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass hung"}, func(tx *store.Tx) error { return agentDead(tx, name, "silent", name+" silent after restart", id) })
			}
			return false, err
		}
	}
	return hungAt(w.At, w.Floor, hook, at, spawn), nil
}
func (f Factory) passStops(ctx context.Context) error {
	type stop struct {
		name, handle, value, state, hook, at string
		marker                               int64
		active                               bool
	}
	var stops []stop
	w, err := f.times(ctx)
	if err != nil {
		return err
	}
	err = f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass stops"}, func(tx *store.Tx) error {
		rows, err := tx.Query("SELECT name,COALESCE(handle,''),stop_for,COALESCE(last_state,''),COALESCE(last_hook,''),COALESCE(last_hook_at,'') FROM agent WHERE stop_for IS NOT NULL ORDER BY rowid")
		return eachRow(rows, err, func() error {
			var s stop
			if err := rows.Scan(&s.name, &s.handle, &s.value, &s.state, &s.hook, &s.at); err != nil {
				return err
			}
			s.active = s.handle != "" && (s.state == contract.StateWorking || s.state == contract.StateUnsupported && s.hook == "pre_tool" || !parsed(s.at).IsZero() && w.At.Sub(parsed(s.at)) <= 2*time.Minute)
			if strings.HasSuffix(s.value, ":stall") {
				tickets, err := WorkingIn(tx, s.name)
				if err != nil {
					return err
				}
				ticket, _, _ := strings.Cut(s.value, "/c")
				s.active = s.active && slices.Contains(tickets, ticket)
			}
			s.marker, err = agentEvent(tx, s.name, "stop", map[string]any{"for": s.value, "reason": "stop_for", "handle": s.handle, "pending": s.active, "stopped": false})
			if err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE agent SET stop_for=NULL WHERE name=?", s.name); err != nil {
				return err
			}
			stops = append(stops, s)
			return nil
		})
	})
	if err != nil {
		return err
	}
	for _, s := range stops {
		if s.active {
			if err := f.stopSession(ctx, s.name, s.handle, s.value, "stop_for", s.marker); err != nil {
				if err := stopError(err); err != nil {
					return err
				}
				continue
			}
		}
	}
	return nil
}
func (f Factory) pollAgent(ctx context.Context, a AgentConfig) (bool, error) {
	var desired string
	var handle sql.NullString
	var gen int
	if err := f.Store.DB.QueryRowContext(ctx, "SELECT desired,handle,spawn_gen FROM agent WHERE name=?", a.Name).Scan(&desired, &handle, &gen); err != nil {
		return false, err
	}
	if handle.String != "" {
		var status contract.StatusResp
		callErr := backend.Call(ctx, f.Config.Runtime, "status", contract.StatusReq{Handle: handle.String}, &status)
		if callErr != nil {
			status.State = contract.StateUnknown
		}
		if err := f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass status"}, func(tx *store.Tx) error {
			_, err := tx.Exec("UPDATE agent SET last_state=?,last_state_at=? WHERE name=? AND handle=?", status.State, tx.At(), a.Name, handle.String)
			return err
		}); err != nil {
			return false, err
		}
		if callErr != nil {
			if err := f.passFailure(ctx, "runtime status "+a.Name, callErr); err != nil {
				return false, err
			}
		}
		pending, reason, err := f.pendingStop(ctx, a.Name, handle.String)
		if err != nil {
			return false, err
		}
		if status.State == contract.StateExited {
			if reason == "" {
				reason = "exit"
			}
			if err := f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass exit"}, func(tx *store.Tx) error {
				if err := clearHandle(tx, a.Name, handle.String, reason); err != nil {
					return err
				}
				if pending > 0 {
					_, err := tx.Exec("UPDATE log SET detail=json_set(detail,'$.pending',json('false')) WHERE id=?", pending)
					return err
				}
				return nil
			}); err != nil {
				return false, err
			}
			if reason == "" {
				reason = "exit"
			}
		} else if desired == "stopped" || pending > 0 {
			if err := f.stopSession(ctx, a.Name, handle.String, "", reason, pending); err != nil {
				return false, stopError(err)
			}
		} else {
			isHung, err := f.hung(ctx, a.Name)
			if err != nil || !isHung {
				return false, err
			}
			allowed, err := f.restartDecision(ctx, a.Name, gen+1, "hung", false)
			if err != nil || !allowed {
				return false, err
			}
			if err := f.stopSession(ctx, a.Name, handle.String, "", "hung", 0); err != nil {
				return false, stopError(err)
			}
			reason = "hung"
		}
		gen++
		if desired == "running" {
			allowed, err := f.restartDecision(ctx, a.Name, gen, reason, true)
			if err != nil || !allowed {
				return false, err
			}
		}
	}
	if desired != "running" {
		return false, nil
	}
	if gen > 0 {
		return f.restartDecision(ctx, a.Name, gen, "resume", true)
	}
	return true, nil
}
