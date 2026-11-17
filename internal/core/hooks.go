package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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
	return writeHookConfigs(home, key, filepath.Join(home, "homes", key, agent, "repo", ".codex", "hooks.json"), nil)
}

func (f Factory) writeAgentHookConfigs(ctx context.Context, name string) error {
	checkout := filepath.Join(f.Store.Home, "homes", f.Store.Key, name, "repo")
	file := filepath.Join(checkout, ".codex", "hooks.json")
	var base []byte
	tracked := false
	var err error
	if f.Config.IsolateUserConfig {
		file = filepath.Join(f.Store.Home, "profiles", "codex", "hooks.json")
		base, err = os.ReadFile(file)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
	} else if name != "timer" {
		tracked, err = trackedHookFile(ctx, checkout)
		if err != nil {
			return err
		}
		if tracked {
			base, err = gitOutput(ctx, checkout, "", nil, "show", ":.codex/hooks.json")
			if err != nil {
				return err
			}
		}
	}
	if err := writeHookConfigs(f.Store.Home, f.Store.Key, file, base); err != nil {
		return err
	}
	if tracked {
		_, err := gitOutput(ctx, checkout, "", nil, "update-index", "--skip-worktree", "--", ".codex/hooks.json")
		return err
	}
	return nil
}

func writeHookConfigs(home, key, codexFile string, base []byte) error {
	command := "'" + strings.ReplaceAll(filepath.Join(home, "bin", "jax"), "'", "'\"'\"'") + "' __hook "
	hooks := map[string]any{}
	for event, op := range hookEvents {
		group := map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command + op}}}
		if event == "PreToolUse" || event == "PostToolUse" {
			group["matcher"] = "*"
		}
		hooks[event] = []any{group}
	}
	// Predicted prompts look like typed text to the doorbell's screen check.
	claude, err := json.MarshalIndent(map[string]any{"hooks": hooks, "skipDangerousModePermissionPrompt": true, "promptSuggestionEnabled": false}, "", "  ")
	if err != nil {
		return err
	}
	if err := writeIfChanged(filepath.Join(home, "stores", key, "hooks", "claude.json"), append(claude, '\n')); err != nil {
		return err
	}
	config := map[string]any{}
	if len(base) > 0 {
		if err := json.Unmarshal(base, &config); err != nil {
			return fmt.Errorf("%s: %w", codexFile, err)
		}
		if config == nil {
			return fmt.Errorf("%s: hooks config must be an object", codexFile)
		}
	}
	combined := map[string]any{}
	if existing, ok := config["hooks"]; ok {
		var valid bool
		combined, valid = existing.(map[string]any)
		if !valid {
			return fmt.Errorf("%s: hooks must be an object", codexFile)
		}
	}
	for event, groups := range hooks {
		entries := []any{}
		if existing, ok := combined[event]; ok {
			var valid bool
			entries, valid = existing.([]any)
			if !valid {
				return fmt.Errorf("%s: hooks.%s must be an array", codexFile, event)
			}
		}
		for _, group := range groups.([]any) {
			if !slices.ContainsFunc(entries, func(existing any) bool { return reflect.DeepEqual(existing, group) }) {
				entries = append(entries, group)
			}
		}
		combined[event] = entries
	}
	config["hooks"] = combined
	codex, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	return writeIfChanged(codexFile, append(codex, '\n'))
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
	if !slices.Contains(slices.Collect(maps.Values(hookEvents)), event) {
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
	err = s.Bookkeep(ctx, store.Request{Actor: agent.Name, Command: "__hook"}, func(tx *store.Tx) error {
		if _, err := tx.Exec("INSERT OR IGNORE INTO agent(name) VALUES(?)", agent.Name); err != nil {
			return err
		}
		if err := tx.Log("hook", event, string(detail)); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE agent SET last_hook=?,last_hook_at=?,last_hook_cwd=? WHERE name=?", event, tx.At(), reported, agent.Name)
		return err
	})
	// An agent that just went idle can take a held doorbell: ask for an
	// early pass instead of waiting for the timer's interval.
	if err == nil && event == "stop" {
		Factory{Store: s}.KickPass()
	}
	return err
}
