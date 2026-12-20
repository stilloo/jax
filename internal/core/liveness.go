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
	err = q.QueryRow(`SELECT name,desired,COALESCE(handle,''),spawn_gen,COALESCE(last_state,''),COALESCE(last_hook,''),COALESCE(last_hook_at,''),COALESCE(spawned_at,''),COALESCE(stop_for,''),EXISTS(SELECT 1 FROM ticket t WHERE t.owner=agent.name AND t.status='in_progress' AND `+freshSQL+`) OR EXISTS(SELECT 1 FROM review_request r WHERE r.reviewer=agent.name AND r.state='assigned') FROM agent WHERE name=?`, name).Scan(&a.Name, &a.Desired, &a.Handle, &a.Gen, &a.State, &a.Hook, &a.HookAt, &a.SpawnAt, &a.StopFor, &a.Eligible)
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
	if err == nil && !allowed {
		a, readErr := readAgent(f.Store.DB, name)
		if readErr != nil {
			return false, readErr
		}
		if a.Desired == "stopped" && a.Handle != "" {
			_, err = f.stopSession(ctx, name, a.Handle, "", "restart_limit", 0)
		}
	}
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
	if reason != "cut" && reason != "idea" && reason != "review_cap" {
		if err := tx.QueryRow("SELECT count(*) FROM log WHERE actor=? AND kind='restart' AND at>? AND COALESCE(json_extract(detail,'$.reason'),'') NOT IN ('cut','idea','review_cap')", name, parsed(tx.At()).Add(-time.Hour).Format(time.RFC3339)).Scan(&n); err != nil {
			return false, err
		}
		if n >= 2 {
			if err := agentDead(tx, name, "restart_limit", name+" restarted 3 times in an hour", 0); err != nil {
				return false, err
			}
			config, err := appliedConfig(tx, AgentConfig{Name: name})
			if err != nil {
				return false, err
			}
			if config.Role == "reviewer" {
				if _, err := tx.Exec("UPDATE agent SET desired='stopped' WHERE name=?", name); err != nil {
					return false, err
				}
				if err := requeueReviewer(tx, name); err != nil {
					return false, err
				}
			}
			return false, nil
		}
	}
	if !commit {
		return true, nil
	}
	detail := map[string]any{"generation": gen, "reason": reason}
	if reason == "unconsumed" {
		var delivery int64
		// The pending stop preserves the cause across failed RPCs and pass crashes.
		if err := tx.QueryRow("SELECT json_extract(detail,'$.delivery') FROM log WHERE actor=? AND kind='stop' AND json_extract(detail,'$.reason')='unconsumed' ORDER BY id DESC LIMIT 1", name).Scan(&delivery); err != nil {
			return false, err
		}
		detail["delivery"] = delivery
	}
	if _, err := event(tx, name, "restart", "", 0, detail); err != nil {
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
	if err := requeueReviewer(tx, name); err != nil {
		return false, err
	}
	if name == "timer" {
		if _, err := tx.Exec("DELETE FROM kv WHERE key='timer_handle' AND value=?", handle); err != nil {
			return false, err
		}
	}
	automatic := desired == "running" && reason != "human"
	retired, err := event(tx, name, "retired", "", 0, map[string]any{"generation": gen, "restart": automatic, "reason": reason})
	if err != nil {
		return false, err
	}
	if automatic {
		if reason == "delivery" {
			if _, err := tx.Exec("UPDATE outbox SET attempts=0 WHERE agent=? AND delivered_at IS NULL", name); err != nil {
				return false, err
			}
		}
		ready, err := reserveRestart(tx, name, gen, reason, true)
		if err == nil && !ready {
			var stopped bool
			if err := tx.QueryRow("SELECT desired='stopped' FROM agent WHERE name=?", name).Scan(&stopped); err != nil {
				return false, err
			}
			if stopped {
				// A limit-stopped session resumes only through an explicit start.
				_, err = tx.Exec("UPDATE log SET detail=json_set(detail,'$.restart',json('false')) WHERE id=?", retired)
			}
		}
		return ready, err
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
func (f Factory) stopSession(ctx context.Context, name, handle, value, reason string, marker int64, delivery ...int64) (ready bool, err error) {
	req := store.Request{Actor: "pass", Command: "pass stop"}
	if marker == 0 {
		withdrawn := false
		if err := f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error {
			// Agents run before Reviews; recheck demand atomically with starting the stop.
			if reason == "idea" {
				if err := f.pruneIdeaRestarts(tx); err != nil {
					return err
				}
				if err := tx.QueryRow("SELECT NOT EXISTS(SELECT 1 FROM kv WHERE key=? AND value='idea')", "restart_pending:"+name).Scan(&withdrawn); err != nil {
					return err
				}
				if withdrawn {
					return nil
				}
			}
			var err error
			detail := map[string]any{"for": value, "reason": reason, "handle": handle, "pending": true, "stopped": false}
			if len(delivery) > 0 && delivery[0] != 0 {
				detail["delivery"] = delivery[0]
			}
			// Orphan cleanup must not return a newer session's work.
			var current bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM agent WHERE name=? AND handle=?)", name, handle).Scan(&current); err != nil {
				return err
			}
			if current {
				if err := requeueReviewer(tx, name); err != nil {
					return err
				}
			}
			marker, err = event(tx, name, "stop", "", 0, detail)
			return err
		}); err != nil {
			return false, err
		}
		if withdrawn {
			return false, nil
		}
	}
	if err := backend.Call(ctx, f.Config.Runtime, "stop", contract.StopReq{Handle: handle}, nil); err != nil {
		if recordErr := f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error {
			_, err := tx.Exec("UPDATE log SET detail=json_set(detail,'$.failed',json('true')) WHERE id=?", marker)
			return err
		}); recordErr != nil {
			return false, recordErr
		}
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

	resident, err := f.ResidentReviews(f.Store.DB)
	if err != nil {
		return false, err
	}
	if config, ok := f.Config.Agent(a.Name); ok && resident {
		config, err = appliedConfig(f.Store.DB, config)
		if err != nil {
			return false, err
		}
		if config.Role == "reviewer" {
			var id string
			var claim int
			err := f.Store.DB.QueryRowContext(ctx, "SELECT id,review_claim FROM review_request WHERE reviewer=? AND state='assigned'", a.Name).Scan(&id, &claim)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return false, err
			}
			if err == nil {
				var delivered sql.NullString
				err = f.Store.DB.QueryRowContext(ctx, "SELECT delivered_at FROM outbox WHERE agent=? AND text=? ORDER BY id DESC LIMIT 1", a.Name, reviewAssignment(id, claim)).Scan(&delivered)
				if errors.Is(err, sql.ErrNoRows) {
					return false, nil
				}
				if err != nil {
					return false, err
				}
				if !delivered.Valid || a.Desired != "running" || !a.Eligible {
					return false, nil
				}
				return hungAt(w.At, w.Floor, a.Hook, later(parsed(a.HookAt), parsed(delivered.String)).Format(time.RFC3339), a.SpawnAt), nil
			}
		}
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
	architect := false
	if config, ok := f.Config.Agent(a.Name); ok {
		config, err = appliedConfig(f.Store.DB, config)
		if err != nil {
			return false, err
		}
		architect = config.Role == "architect" || config.Role == "scheduler" || config.Role == "concierge"
	}
	if a.Desired != "running" || !a.Eligible && !architect || architect && a.Hook != "pre_tool" {
		return false, nil
	}
	return hungAt(w.At, w.Floor, a.Hook, a.HookAt, a.SpawnAt), nil
}

func (a agentRow) idle() bool {
	return a.State == contract.StateIdle || a.State == contract.StateUnsupported && a.Hook == "stop"
}

func (f Factory) unconsumed(ctx context.Context, a agentRow, w passWindow) (int64, error) {
	if w.Wake || !a.idle() || a.Desired != "running" || a.Handle == "" {
		return 0, nil
	}
	rows, err := f.Store.DB.QueryContext(ctx, `SELECT d.id,d.at FROM log AS d WHERE d.kind='delivered' AND d.actor=?
        AND d.id>COALESCE((SELECT MAX(id) FROM log WHERE kind='spawn' AND actor=d.actor),0)
        AND NOT `+consumedSQL+`
        AND NOT EXISTS(SELECT 1 FROM log AS r WHERE r.kind='restart' AND r.actor=d.actor AND json_extract(r.detail,'$.delivery')=d.id)
        ORDER BY d.id`, a.Name)
	var overdue int64
	err = eachRow(rows, err, func() error {
		var id int64
		var at string
		if err := rows.Scan(&id, &at); err != nil {
			return err
		}
		since := later(parsed(at), later(parsed(a.HookAt), w.Floor))
		if overdue == 0 && w.At.Sub(since) >= 15*time.Minute {
			overdue = id
		}
		return nil
	})
	return overdue, err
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
	current, err := readAgent(f.Store.DB, a.Name)
	if err != nil {
		return false, err
	}
	if current.Handle != a.Handle || current.Gen != a.Gen {
		return false, nil
	}
	a = current
	w, err := f.times(ctx)
	if err != nil {
		return false, err
	}
	var planned string
	var holding bool
	if err := f.Store.DB.QueryRowContext(ctx, "SELECT COALESCE((SELECT value FROM kv WHERE key=?),''),EXISTS(SELECT 1 FROM review_request WHERE reviewer=? AND state='assigned')", "restart_pending:"+a.Name, a.Name).Scan(&planned, &holding); err != nil {
		return false, err
	}
	var unconsumed int64
	if planned != "" && a.idle() && (!(planned == "idea" || planned == "review_cap") || !holding) {
		reason = planned
	} else {
		unconsumed, err = f.unconsumed(ctx, a, w)
		if err != nil {
			return false, err
		}
		if unconsumed != 0 {
			reason = "unconsumed"
		} else {
			var delivery bool
			if !w.Wake && a.Name != "timer" {
				if err := f.Store.DB.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM outbox WHERE agent=? AND delivered_at IS NULL AND attempts>=5)", a.Name).Scan(&delivery); err != nil {
					return false, err
				}
			}
			reason = "delivery"
			if !delivery {
				reason = "hung"
				isHung, err := f.hung(ctx, a)
				if err != nil || !isHung {
					return false, err
				}
			}
		}
	}
	allowed, err := f.restartDecision(ctx, a.Name, a.Gen+1, reason, false)
	if err != nil || !allowed {
		return false, err
	}
	return f.stopSession(ctx, a.Name, a.Handle, "", reason, 0, unconsumed)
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
