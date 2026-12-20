package core

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/stilloo/jax/contract"
	"github.com/stilloo/jax/internal/store"
	"github.com/stilloo/jax/internal/trust"
)

func (f Factory) Control(tx *store.Tx, actor Actor, command, name string) (string, error) {
	pool := false
	if command == "start" || command == "stop" {
		var err error
		pool, err = f.poolWorker(tx, name)
		if err != nil {
			return "", err
		}
	}
	ok, violation, err := f.Allowed(tx, actor, command, PermissionArgs{Pool: pool})
	if err != nil {
		return "", err
	}
	if !ok {
		return "", store.Rejected{Reason: "not allowed for " + actor.Name}
	}
	if err := f.EnsureAgents(tx); err != nil {
		return "", err
	}
	if command == "stop" || command == "start" {
		if _, exists := f.Config.Agent(name); !exists && name != "timer" {
			return "", store.Rejected{Reason: "unknown agent: " + name}
		}
	}
	if actor.Role == "scheduler" && (command == "start" || command == "stop") {
		if command == "stop" {
			ticket, err := livePoolTicket(tx, name)
			if err != nil {
				return "", err
			}
			if ticket != "" {
				return "", store.Rejected{Reason: fmt.Sprintf("%s owns %s; reassign it first", name, ticket)}
			}
		}
		by, err := stoppedBy(tx, name)
		if err != nil {
			return "", err
		}
		if by == "human" {
			return "", store.Rejected{Reason: name + " was stopped by the human; only the human starts it"}
		}
		if command == "start" {
			up, err := lifecycleUp(tx)
			if err != nil {
				return "", err
			}
			a, err := readAgent(tx, name)
			if err != nil {
				return "", err
			}
			if !up || a.Desired != "running" && by != "pool" && by != "scheduler" {
				return "", store.Rejected{Reason: "not allowed for " + actor.Name}
			}
		}
	}
	if command == "up" {
		if err := f.applyScheduleMode(tx); err != nil {
			return "", err
		}
		if err := f.checkProfiles(); err != nil {
			return "", err
		}
		if !f.Config.ResidentReviews() {
			rows, err := tx.Query("SELECT id FROM review_set WHERE state IN ('open','complete') AND round>0 ORDER BY rowid")
			var sets []string
			if err := eachRow(rows, err, func() error {
				var id string
				if err := rows.Scan(&id); err != nil {
					return err
				}
				sets = append(sets, id)
				return nil
			}); err != nil {
				return "", err
			}
			if len(sets) > 0 {
				return "", store.Rejected{Reason: "cancel unrecorded review sets before switching to subprocess: " + strings.Join(sets, ", ")}
			}
			rows, err = tx.Query("SELECT id FROM review_set WHERE round=0 AND state='open' ORDER BY rowid")
			sets = nil
			if err := eachRow(rows, err, func() error {
				var id string
				if err := rows.Scan(&id); err != nil {
					return err
				}
				sets = append(sets, id)
				return nil
			}); err != nil {
				return "", err
			}
			for _, id := range sets {
				if err := cancelReviewSet(tx, id, "reviews switched to subprocess"); err != nil {
					return "", err
				}
			}
		}
		mode := "subprocess"
		if f.Config.ResidentReviews() {
			mode = "resident"
		}
		if err := setKV(tx, "review_mode", mode); err != nil {
			return "", err
		}
		var first int
		if err := tx.QueryRow("SELECT count(*) FROM kv WHERE key='first_up_at'").Scan(&first); err != nil {
			return "", err
		}
		if first == 0 {
			violation = false
			if err := setKV(tx, "first_up_at", tx.At()); err != nil {
				return "", err
			}
		}
		if _, err := tx.Exec("INSERT INTO agent(name) VALUES('timer') ON CONFLICT(name) DO NOTHING"); err != nil {
			return "", err
		}
	}
	if violation {
		if err := tx.Violation("human command"); err != nil {
			return "", err
		}
	}
	desired := "running"
	if command == "stop" || command == "down" {
		desired = "stopped"
	}
	if command == "start" {
		if err := startAgent(tx, name, false); err != nil {
			return "", err
		}
	} else if _, err := tx.Exec("UPDATE agent SET desired=? WHERE ?='down' OR name=? OR (?='up' AND (name='timer' OR name IN(SELECT value FROM json_each(?))))", desired, command, name, command, agentNames(f.Config.Agents)); err != nil {
		return "", err
	}

	if command == "stop" {
		config, _ := f.Config.Agent(name)
		applied, err := appliedConfig(tx, config)
		if err != nil {
			return "", err
		}
		if applied.Role == "worker" {
			if err := setKV(tx, "stopped_by:"+name, actor.Role); err != nil {
				return "", err
			}
		}
	}
	if command == "up" {
		disabled, err := unusedAgents(tx, f.Config, f.Config.ResidentReviews())
		if err != nil {
			return "", err
		}
		if f.Config.ResidentReviews() {
			coordinators := disabled[:0]
			for _, a := range disabled {
				if a.Role == "scheduler" || a.Role == "concierge" {
					coordinators = append(coordinators, a)
				}
			}
			disabled = coordinators
		}
		stopped, err := f.applyPoolUp(tx)
		if err != nil {
			return "", err
		}
		disabled = append(disabled, stopped...)
		if _, err := tx.Exec("UPDATE agent SET desired='stopped' WHERE name IN (SELECT value FROM json_each(?))", agentNames(disabled)); err != nil {
			return "", err
		}
		if err := queueControlStops(tx, command, name, disabled); err != nil {
			return "", err
		}
	}
	if command == "stop" || command == "down" {
		if err := queueControlStops(tx, command, name, nil); err != nil {
			return "", err
		}
	}

	if command == "up" {
		tx.AddEffect(store.Effect{Kind: "timer-start"})
	}
	if command == "down" {
		if err := setKV(tx, "trust_release", f.Store.Key); err != nil {
			return "", err
		}
	}
	return "applied", nil
}

// Include persisted roles so removed sessions remain subject to stop retries.
func unusedAgents(tx *store.Tx, config Config, resident bool) ([]AgentConfig, error) {
	inUse := map[string]bool{}
	configured := map[string]bool{}
	names := map[string]string{}
	for _, a := range config.Agents {
		configured[a.Name] = true
		if a.Role == "reviewer" || a.Role == "scheduler" || a.Role == "concierge" {
			inUse[a.Name] = a.Role != "reviewer" || resident
			if !inUse[a.Name] {
				names[a.Name] = a.Role
			}
		}
	}
	rows, err := tx.Query("SELECT name,json_extract(value,'$.role') FROM agent JOIN kv ON key='agent_config:'||agent.name WHERE json_extract(value,'$.role') IN ('reviewer','scheduler','concierge') ORDER BY agent.rowid")
	if err := eachRow(rows, err, func() error {
		var name, role string
		if err := rows.Scan(&name, &role); err != nil {
			return err
		}
		if !inUse[name] && (role == "reviewer" || !configured[name]) {
			names[name] = role
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var disabled []AgentConfig
	for name, role := range names {
		disabled = append(disabled, AgentConfig{Name: name, Role: role})
	}
	return disabled, nil
}

func (f Factory) retireUnusedAgents(ctx context.Context) ([]AgentConfig, error) {
	var disabled []AgentConfig
	err := f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass reviewers"}, func(tx *store.Tx) error {
		resident, err := f.ResidentReviews(tx)
		if err != nil {
			return err
		}
		disabled, err = unusedAgents(tx, f.Config, resident)
		if err != nil {
			return err
		}
		for _, a := range disabled {
			if _, err := tx.Exec("UPDATE agent SET desired='stopped' WHERE name=?", a.Name); err != nil {
				return err
			}
			if a.Role == "reviewer" {
				if err := requeueReviewer(tx, a.Name); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return disabled, err
}
func queueControlStops(tx *store.Tx, command, name string, disabled []AgentConfig) error {
	rows, err := tx.Query("SELECT name,COALESCE(handle,'') FROM agent WHERE desired='stopped' AND (?='down' OR name=? OR (?='up' AND name IN (SELECT value FROM json_each(?)))) ORDER BY rowid", command, name, command, agentNames(disabled))
	return eachRow(rows, err, func() error {
		var agent, handle string
		if err := rows.Scan(&agent, &handle); err != nil {
			return err
		}
		if err := requeueReviewer(tx, agent); err != nil {
			return err
		}
		if handle != "" {
			tx.AddEffect(store.Effect{Kind: "runtime-stop", Agent: agent, Handle: handle})
		}
		return nil
	})
}

func (f Factory) timerRequest(gen int) (contract.SpawnReq, error) {
	interval, err := f.Config.interval()
	if err != nil {
		return contract.SpawnReq{}, err
	}
	cwd := f.Store.RepoPath
	if filepath.Base(cwd) == ".git" {
		cwd = filepath.Dir(cwd)
	}
	return contract.SpawnReq{Name: fmt.Sprintf("jax-%s-timer-g%d", f.Store.Key, gen), Cwd: cwd, Headless: true, Argv: []string{"sh", "-c", timerScript(filepath.Dir(f.Store.Path), int64(interval.Seconds()))}, Env: map[string]string{"JAX_AGENT": "timer", "JAX_KEY": f.Store.Key, "JAX_HOME": f.Store.Home, "PATH": filepath.Join(f.Store.Home, "bin") + string(os.PathListSeparator) + os.Getenv("PATH")}}, nil
}
func (f Factory) startTimer(ctx context.Context) error {
	warnings, err := f.passAgentPool(ctx, true)
	if err == nil && len(warnings) > 0 {
		err = warnings[0]
	}
	return err
}

func (f Factory) controlStop(ctx context.Context, e store.Effect) error {
	var current int
	if err := f.Store.DB.QueryRowContext(ctx, "SELECT count(*) FROM agent WHERE name=? AND handle=? AND desired='stopped'", e.Agent, e.Handle).Scan(&current); err != nil {
		return err
	}
	if current == 0 {
		return nil
	}
	_, err := f.stopSession(ctx, e.Agent, e.Handle, "", "human", 0)
	return err
}
func (f Factory) releaseTrust(ctx context.Context) error {
	var pending bool
	if err := f.Store.DB.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM kv WHERE key='trust_release' AND value=?) AND NOT EXISTS(SELECT 1 FROM agent WHERE desired='running')", f.Store.Key).Scan(&pending); err != nil {
		return err
	}
	if !pending {
		return nil
	}
	if err := trust.Release(f.Store.Key); err != nil {
		return f.agentFailure(ctx, "trust release", err)
	}
	return f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "trust release"}, func(tx *store.Tx) error {
		_, err := tx.Exec("DELETE FROM kv WHERE key='trust_release' AND value=? AND NOT EXISTS(SELECT 1 FROM agent WHERE desired='running')", f.Store.Key)
		return err
	})
}
func agentNames(agents []AgentConfig) string {
	var names []string
	for _, a := range agents {
		names = append(names, a.Name)
	}
	return stringArray(names)
}
