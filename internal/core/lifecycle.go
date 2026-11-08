package core

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/stilloo/jax/contract"
	"github.com/stilloo/jax/internal/store"
	"github.com/stilloo/jax/internal/trust"
)

func (f Factory) Control(tx *store.Tx, actor Actor, command, name string) (string, error) {
	ok, violation := Allowed(actor, command, PermissionArgs{})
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
	if command == "up" {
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
	if command == "up" {
		for _, a := range append(append([]AgentConfig(nil), f.Config.Agents...), AgentConfig{Name: "timer"}) {
			if _, err := tx.Exec("UPDATE agent SET desired=? WHERE name=?", desired, a.Name); err != nil {
				return "", err
			}
		}
	} else if command == "down" {
		if _, err := tx.Exec("UPDATE agent SET desired='stopped'"); err != nil {
			return "", err
		}
	} else {
		if _, err := tx.Exec("UPDATE agent SET desired=? WHERE name=?", desired, name); err != nil {
			return "", err
		}
	}
	if command == "stop" || command == "down" {
		rows, err := tx.Query("SELECT name,handle FROM agent WHERE handle IS NOT NULL AND (?='down' OR name=?) ORDER BY rowid", command, name)
		if err := eachRow(rows, err, func() error {
			var a, h string
			if err := rows.Scan(&a, &h); err != nil {
				return err
			}
			tx.AddEffect(store.Effect{Kind: "runtime-stop", Agent: a, Handle: h})
			return nil
		}); err != nil {
			return "", err
		}
	}
	if command == "up" {
		tx.AddEffect(store.Effect{Kind: "timer-start"})
	}
	if command == "down" {
		tx.AddEffect(store.Effect{Kind: "trust-release"})
	}
	return "applied", nil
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
	return contract.SpawnReq{Name: fmt.Sprintf("jax-%s-timer-g%d", f.Store.Key, gen), Cwd: cwd, Headless: true, Argv: []string{"sh", "-c", fmt.Sprintf("while true; do jax pass; sleep %d; done", int64(interval.Seconds()))}, Env: map[string]string{"JAX_AGENT": "timer", "JAX_KEY": f.Store.Key, "JAX_HOME": f.Store.Home, "PATH": filepath.Join(f.Store.Home, "bin") + string(os.PathListSeparator) + os.Getenv("PATH")}}, nil
}
func (f Factory) startTimer(ctx context.Context) error {
	f.Config.Agents = nil
	var boundary int64
	if err := f.Store.DB.QueryRowContext(ctx, "SELECT COALESCE(MAX(id),0) FROM log").Scan(&boundary); err != nil {
		return err
	}
	if err := f.passAgents(ctx); err != nil {
		return err
	}
	var failure string
	if err := f.Store.DB.QueryRowContext(ctx, "SELECT COALESCE(MAX(detail||': '||result),'') FROM log WHERE kind='side_effect' AND id>?", boundary).Scan(&failure); err != nil {
		return err
	}
	if failure != "" {
		return fmt.Errorf("%s", failure)
	}
	var ready int
	if err := f.Store.DB.QueryRowContext(ctx, "SELECT count(*) FROM agent WHERE name='timer' AND (handle IS NOT NULL OR desired='stopped')").Scan(&ready); err != nil {
		return err
	}
	if ready == 0 {
		return fmt.Errorf("runtime spawn timer failed or restart limited")
	}
	return nil
}
func (f Factory) controlStop(ctx context.Context, e store.Effect) error {
	var current int
	if err := f.Store.DB.QueryRowContext(ctx, "SELECT count(*) FROM agent WHERE name=? AND handle=? AND desired='stopped'", e.Agent, e.Handle).Scan(&current); err != nil {
		return err
	}
	if current == 0 {
		return nil
	}
	return f.stopSession(ctx, e.Agent, e.Handle, "", "human", 0)
}
func (f Factory) releaseTrust(ctx context.Context) error {
	var running int
	if err := f.Store.DB.QueryRowContext(ctx, "SELECT count(*) FROM agent WHERE desired='running'").Scan(&running); err != nil {
		return err
	}
	if running > 0 {
		return nil
	}
	if err := trust.Release(f.Store.Key); err != nil {
		if logErr := f.passFailure(ctx, "trust release", err); logErr != nil {
			return logErr
		}
		return fmt.Errorf("trust release: %w", err)
	}
	return nil
}
