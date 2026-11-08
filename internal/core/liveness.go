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

func event(tx *store.Tx, actor, kind, ticket string, claim int, detail any) (int64, error) {
	data, err := json.Marshal(detail)
	if err != nil {
		return 0, err
	}
	text := string(data)
	if raw, ok := detail.(string); ok {
		text = raw
	}
	var id int64
	err = tx.QueryRow("INSERT INTO log(at,actor,command,ticket,claim,kind,result,detail) VALUES(?,?,'pass',NULLIF(?,''),NULLIF(?,0),?,'applied',?) RETURNING id", tx.At(), actor, ticket, claim, kind, text).Scan(&id)
	return id, err
}

type agentRow struct {
	Name, Desired, Handle, State, Hook, HookAt, SpawnAt, StopFor string
	Gen                                                          int
	Eligible                                                     bool
}

func readAgent(q SpecReader, name string) (a agentRow, err error) {
	err = q.QueryRow(`SELECT name,desired,COALESCE(handle,''),spawn_gen,COALESCE(last_state,''),COALESCE(last_hook,''),COALESCE(last_hook_at,''),COALESCE(spawned_at,''),COALESCE(stop_for,''),EXISTS(SELECT 1 FROM ticket t WHERE t.owner=agent.name AND t.status='in_progress' AND `+freshSQL+`) FROM agent WHERE name=?`, name).Scan(&a.Name, &a.Desired, &a.Handle, &a.Gen, &a.State, &a.Hook, &a.HookAt, &a.SpawnAt, &a.StopFor, &a.Eligible)
	return
}
func (a agentRow) hooked() bool { return parsed(a.HookAt).After(parsed(a.SpawnAt)) }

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
	_, err := event(tx, agent, "dead", "", 0, map[string]any{"reason": reason, "restart": since})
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
	if _, err := event(tx, name, "restart", "", 0, map[string]any{"generation": gen, "reason": reason}); err != nil {
		return false, err
	}
	_, err := tx.Exec("UPDATE agent SET restarts=restarts+1 WHERE name=?", name)
	return true, err
}

func clearHandle(tx *store.Tx, name, handle, reason string) (bool, error) {
	var desired string
	var gen int
	err := tx.QueryRow("UPDATE agent SET handle=NULL,spawn_gen=spawn_gen+1 WHERE name=? AND handle=? RETURNING desired,spawn_gen", name, handle).Scan(&desired, &gen)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if name == "timer" {
		if _, err := tx.Exec("DELETE FROM kv WHERE key='timer_handle' AND value=?", handle); err != nil {
			return false, err
		}
	}
	automatic := desired == "running" && reason != "human"
	if _, err := event(tx, name, "retired", "", 0, map[string]any{"generation": gen, "restart": automatic, "reason": reason}); err != nil {
		return false, err
	}
	if automatic {
		return reserveRestart(tx, name, gen, reason, true)
	}
	return desired == "running", nil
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
func (f Factory) stopSession(ctx context.Context, name, handle, value, reason string, marker int64) (ready bool, err error) {
	req := store.Request{Actor: "pass", Command: "pass stop"}
	if marker == 0 {
		if err := f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error {
			var err error
			marker, err = event(tx, name, "stop", "", 0, map[string]any{"for": value, "reason": reason, "handle": handle, "pending": true, "stopped": false})
			return err
		}); err != nil {
			return false, err
		}
	}
	if err := backend.Call(ctx, f.Config.Runtime, "stop", contract.StopReq{Handle: handle}, nil); err != nil {
		return false, f.agentFailure(ctx, "runtime stop "+name, err)
	}
	err = f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error {
		var err error
		ready, err = clearHandle(tx, name, handle, reason)
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE log SET detail=json_set(detail,'$.pending',json('false'),'$.stopped',json('true')) WHERE id=?", marker)
		return err
	})
	return
}
func (f Factory) agentFailure(ctx context.Context, detail string, cause error) error {
	if err := f.passFailure(ctx, detail, cause); err != nil {
		return err
	}
	return stopFailure{fmt.Errorf("%s: %w", detail, cause)}
}

func (f Factory) hung(ctx context.Context, a agentRow) (bool, error) {
	w, err := f.times(ctx)
	if err != nil || w.Wake {
		return false, err
	}
	if a.HookAt == "" {
		return false, f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass silent"}, func(tx *store.Tx) error {
			a, err := readAgent(tx, a.Name)
			if err != nil {
				return err
			}
			if a.Name == "timer" || a.Desired != "running" || a.Handle == "" || a.HookAt != "" || a.SpawnAt == "" || w.At.Sub(later(parsed(a.SpawnAt), w.Floor)) <= 15*time.Minute {
				return nil
			}
			var n int
			if err := tx.QueryRow("SELECT count(*) FROM log WHERE actor=? AND kind='dead' AND json_extract(detail,'$.reason')='silent_spawn' AND json_extract(detail,'$.generation')=?", a.Name, a.Gen).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return nil
			}
			if _, err := addItem(tx, "dead", "", a.Name+" silent since spawn", false); err != nil {
				return err
			}
			_, err = event(tx, a.Name, "dead", "", 0, map[string]any{"reason": "silent_spawn", "generation": a.Gen})
			return err
		})
	}
	if a.Desired != "running" || !a.Eligible {
		return false, nil
	}
	var id int64
	var restart string
	err = f.Store.DB.QueryRowContext(ctx, "SELECT id,at FROM log WHERE kind='restart' AND actor=? AND json_extract(detail,'$.reason')='hung' ORDER BY id DESC LIMIT 1", a.Name).Scan(&id, &restart)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if id > 0 {
		var hooks int
		if err := f.Store.DB.QueryRowContext(ctx, "SELECT count(*) FROM log WHERE kind='hook' AND actor=? AND id>?", a.Name, id).Scan(&hooks); err != nil {
			return false, err
		}
		if hooks == 0 {
			if w.At.Sub(later(later(parsed(restart), parsed(a.SpawnAt)), w.Floor)) > 15*time.Minute {
				err = f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass hung"}, func(tx *store.Tx) error { return agentDead(tx, a.Name, "silent", a.Name+" silent after restart", id) })
			}
			return false, err
		}
	}
	return hungAt(w.At, w.Floor, a.Hook, a.HookAt, a.SpawnAt), nil
}
func (f Factory) passStops(ctx context.Context) error {
	type stop struct {
		agentRow
		marker int64
		active bool
	}
	var stops []stop
	w, err := f.times(ctx)
	if err != nil {
		return err
	}
	err = f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass stops"}, func(tx *store.Tx) error {
		rows, err := tx.Query("SELECT name FROM agent WHERE stop_for IS NOT NULL ORDER BY rowid")
		return eachRow(rows, err, func() error {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			a, err := readAgent(tx, name)
			if err != nil {
				return err
			}
			s := stop{agentRow: a}
			s.active = a.Handle != "" && (a.State == contract.StateWorking || a.hooked() && (a.State == contract.StateUnsupported && a.Hook == "pre_tool" || w.At.Sub(parsed(a.HookAt)) <= 2*time.Minute))
			if strings.HasSuffix(a.StopFor, ":stall") {
				tickets, err := WorkingIn(tx, a.Name)
				if err != nil {
					return err
				}
				ticket, _, _ := strings.Cut(a.StopFor, "/c")
				s.active = s.active && slices.Contains(tickets, ticket)
			}
			s.marker, err = event(tx, a.Name, "stop", "", 0, map[string]any{"for": a.StopFor, "reason": "stop_for", "handle": a.Handle, "pending": s.active, "stopped": false})
			if err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE agent SET stop_for=NULL WHERE name=?", a.Name); err != nil {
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
			if _, err := f.stopSession(ctx, s.Name, s.Handle, s.StopFor, "stop_for", s.marker); stopError(err) != nil {
				return err
			}
		}
	}
	return nil
}

func (f Factory) pollAgent(ctx context.Context, a agentRow) (ready bool, err error) {
	if a.Handle == "" {
		if a.Desired != "running" {
			return false, nil
		}
		var reason string
		err := f.Store.DB.QueryRowContext(ctx, "SELECT json_extract(detail,'$.reason') FROM log WHERE actor=? AND kind='retired' AND json_extract(detail,'$.generation')=? AND json_extract(detail,'$.restart')=1 ORDER BY id DESC LIMIT 1", a.Name, a.Gen).Scan(&reason)
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		return f.restartDecision(ctx, a.Name, a.Gen, reason, true)
	}
	var status contract.StatusResp
	callErr := backend.Call(ctx, f.Config.Runtime, "status", contract.StatusReq{Handle: a.Handle}, &status)
	if callErr != nil {
		status.State = contract.StateUnknown
	}
	if err := f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass status"}, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE agent SET last_state=?,last_state_at=? WHERE name=? AND handle=?", status.State, tx.At(), a.Name, a.Handle)
		return err
	}); err != nil {
		return false, err
	}
	if callErr != nil {
		callErr = f.agentFailure(ctx, "runtime status "+a.Name, callErr)
		if stopError(callErr) != nil {
			return false, callErr
		}
	}
	var pending int64
	var reason string
	if err := f.Store.DB.QueryRowContext(ctx, "SELECT id,json_extract(detail,'$.reason') FROM log WHERE actor=? AND kind='stop' AND json_extract(detail,'$.pending')=1 AND json_extract(detail,'$.handle')=? ORDER BY id DESC LIMIT 1", a.Name, a.Handle).Scan(&pending, &reason); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if status.State == contract.StateExited {
		if reason == "" {
			reason = "exit"
		}
		err = f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass exit"}, func(tx *store.Tx) error {
			var err error
			ready, err = clearHandle(tx, a.Name, a.Handle, reason)
			if err != nil {
				return err
			}
			if pending > 0 {
				_, err = tx.Exec("UPDATE log SET detail=json_set(detail,'$.pending',json('false')) WHERE id=?", pending)
			}
			return err
		})
		return ready, err
	}
	if a.Desired == "stopped" || pending > 0 {
		if reason == "" {
			reason = "human"
		}
		ready, err = f.stopSession(ctx, a.Name, a.Handle, "", reason, pending)
		if err == nil {
			err = callErr
		}
		return
	}
	if callErr != nil {
		return false, callErr
	}
	isHung, err := f.hung(ctx, a)
	if err != nil || !isHung {
		return false, err
	}
	allowed, err := f.restartDecision(ctx, a.Name, a.Gen+1, "hung", false)
	if err != nil || !allowed {
		return false, err
	}
	return f.stopSession(ctx, a.Name, a.Handle, "", "hung", 0)
}

// A spawn rejected by the adoption CAS still needs durable stop retries.
func (f Factory) repairOrphanStops(ctx context.Context, name string) error {
	for {
		var marker int64
		var handle string
		err := f.Store.DB.QueryRowContext(ctx, "SELECT id,json_extract(detail,'$.handle') FROM log WHERE actor=? AND kind='stop' AND json_extract(detail,'$.reason')='unadopted' AND json_extract(detail,'$.pending')=1 ORDER BY id LIMIT 1", name).Scan(&marker, &handle)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := f.stopSession(ctx, name, handle, "", "unadopted", marker); err != nil {
			return err
		}
	}
}
