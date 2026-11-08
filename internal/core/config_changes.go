package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/stilloo/jax/internal/store"
)

func configBlock(a AgentConfig) (string, string) {
	cli := a.CLI
	if cli == nil {
		cli = []string{}
	}
	env := a.Env
	if env == nil {
		env = map[string]string{}
	}
	data, _ := json.Marshal(map[string]any{"name": a.Name, "role": a.Role, "cli": cli, "family": a.Family, "model": a.Model, "env": env})
	sum := sha256.Sum256(data)
	return string(data), hex.EncodeToString(sum[:])
}
func appliedConfig(q SpecReader, a AgentConfig) (AgentConfig, error) {
	var raw string
	err := q.QueryRow("SELECT value FROM kv WHERE key=?", "agent_config:"+a.Name).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return a, nil
	}
	if err != nil {
		return a, err
	}
	profile := a.ProfileDir
	a = AgentConfig{}
	err = json.Unmarshal([]byte(raw), &a)
	a.ProfileDir = profile
	return a, err
}
func (f Factory) passConfigs(ctx context.Context) error {
	return f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass config"}, func(tx *store.Tx) error {
		for _, a := range f.Config.Agents {
			raw, hash := configBlock(a)
			var seen string
			if err := tx.QueryRow("SELECT COALESCE((SELECT value FROM kv WHERE key=?),'')", "agent_seen:"+a.Name).Scan(&seen); err != nil {
				return err
			}
			if seen == "" {
				if _, err := tx.Exec("INSERT OR IGNORE INTO kv(key,value) VALUES(?,?)", "agent_config:"+a.Name, raw); err != nil {
					return err
				}
			}
			if seen != raw {
				old, next := map[string]any{}, map[string]any{}
				if seen != "" {
					if err := json.Unmarshal([]byte(seen), &old); err != nil {
						return err
					}
				}
				if err := json.Unmarshal([]byte(raw), &next); err != nil {
					return err
				}
				changes := map[string]any{}
				for field, value := range next {
					if !reflect.DeepEqual(old[field], value) {
						changes[field] = map[string]any{"old": old[field], "new": value}
					}
				}
				if seen != "" {
					if _, err := event(tx, a.Name, "org_change", "", 0, map[string]any{"agent": a.Name, "changes": changes, "config_sha": hash}); err != nil {
						return err
					}
				}
				if err := setKV(tx, "agent_seen:"+a.Name, raw); err != nil {
					return err
				}
			}
			applied, err := appliedConfig(tx, a)
			if err != nil {
				return err
			}
			_, err = tx.Exec("UPDATE agent SET change_pending=(COALESCE(config_sha,'')<>? AND (change_pending=1 OR EXISTS(SELECT 1 FROM ticket WHERE owner=? AND status='in_progress') OR (?<>? AND EXISTS(SELECT 1 FROM ticket WHERE owner=? AND status NOT IN('merged','cancelled'))))) WHERE name=?", hash, a.Name, a.Role, applied.Role, a.Name, a.Name)
			if err != nil {
				return err
			}
		}
		return nil
	})
}
func applySpawnConfig(tx *store.Tx, a AgentConfig) error {
	old, err := appliedConfig(tx, a)
	if err != nil {
		return err
	}
	var claims bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM ticket WHERE owner=? AND status NOT IN('merged','cancelled'))", a.Name).Scan(&claims); err != nil {
		return err
	}
	pending := claims && old.Role != a.Role
	if pending {
		a.Role = old.Role
	}
	raw, hash := configBlock(a)
	if _, err := tx.Exec("UPDATE agent SET config_sha=?,change_pending=? WHERE name=?", hash, pending, a.Name); err != nil {
		return err
	}
	return setKV(tx, "agent_config:"+a.Name, raw)
}
