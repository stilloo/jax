package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/stilloo/jax/internal/store"
)

var hookEvents = map[string]string{"SessionStart": "start", "UserPromptSubmit": "prompt", "PreToolUse": "pre_tool", "PostToolUse": "post_tool", "Stop": "stop"}

func WriteHookConfigs(key, agent string) error {
	home, err := store.Home()
	if err != nil {
		return err
	}
	command := "'" + strings.ReplaceAll(filepath.Join(home, "bin", "jax"), "'", "'\"'\"'") + "' __hook "
	hooks := map[string]any{}
	for event, op := range hookEvents {
		group := map[string]any{"hooks": []any{map[string]string{"type": "command", "command": command + op}}}
		if event == "PreToolUse" || event == "PostToolUse" {
			group["matcher"] = "*"
		}
		hooks[event] = []any{group}
	}
	claude := map[string]any{"hooks": hooks, "skipDangerousModePermissionPrompt": true}
	data, err := json.MarshalIndent(claude, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	for _, path := range []string{filepath.Join(home, "stores", key, "hooks", "claude.json"), filepath.Join(home, "homes", key, agent, ".codex", "hooks.json")} {
		if filepath.Base(path) == "hooks.json" {
			data, _ = json.MarshalIndent(map[string]any{"hooks": hooks}, "", "  ")
			data = append(data, '\n')
		}
		if err := writeIfChanged(path, data); err != nil {
			return err
		}
	}
	return nil
}
func writeIfChanged(path string, data []byte) error {
	old, err := os.ReadFile(path)
	if err == nil && bytes.Equal(old, data) {
		return nil
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}
func Hook(ctx context.Context, cwd, env, event string, in io.Reader) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	valid := false
	for _, op := range hookEvents {
		valid = valid || event == op
	}
	if !valid {
		return fmt.Errorf("unknown hook event: %s", event)
	}
	var payload map[string]json.RawMessage
	if err := json.NewDecoder(in).Decode(&payload); err != nil {
		return err
	}
	var reported string
	if raw, ok := payload["cwd"]; ok {
		if err := json.Unmarshal(raw, &reported); err != nil {
			return err
		}
	}
	home, err := store.Home()
	if err != nil {
		return err
	}
	parts := strings.Split(store.RelativeWithin(filepath.Join(home, "homes"), reported), string(filepath.Separator))
	candidate, key := "", ""
	if len(parts) >= 2 {
		key, candidate = parts[0], parts[1]
	}
	if env == "" && candidate == "" {
		return nil
	}
	cfg, err := LoadConfig()
	if err != nil {
		return err
	}
	agent, configured := cfg.Agent(env)
	fromHome := !configured
	if fromHome {
		agent, configured = cfg.Agent(candidate)
	}
	if !configured {
		return nil
	}
	s, err := store.OpenHook(ctx, cwd)
	if err != nil {
		return err
	}
	defer s.Close()
	if fromHome && key != s.Key {
		return nil
	}
	s.Clock = cfg.Clock()
	if raw, ok := payload["tool_input"]; ok {
		data, err := json.Marshal(raw)
		if err != nil {
			return err
		}
		if len(data) > 500 {
			n := 500
			for !utf8.Valid(data[:n]) {
				n--
			}
			payload["tool_input"], _ = json.Marshal(string(data[:n]))
		}
	}
	detail, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return s.Bookkeep(ctx, store.Request{Actor: agent.Name, Command: "__hook"}, func(tx *store.Tx) error {
		if _, err := tx.Exec("INSERT OR IGNORE INTO agent(name) VALUES(?)", agent.Name); err != nil {
			return err
		}
		if err := tx.Log("hook", event, string(detail)); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE agent SET last_hook=?,last_hook_at=?,last_hook_cwd=? WHERE name=?", event, tx.At(), reported, agent.Name)
		return err
	})
}
