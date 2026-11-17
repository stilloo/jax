package core

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHookConfigs(t *testing.T) {
	home := filepath.Join(t.TempDir(), "agent's home")
	t.Setenv("JAX_HOME", home)
	if err := WriteHookConfigs("key", "worker-1"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(home, "stores", "key", "hooks", "claude.json"), filepath.Join(home, "homes", "key", "worker-1", "repo", ".codex", "hooks.json")} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var cfg struct {
			SkipDangerous           bool  `json:"skipDangerousModePermissionPrompt"`
			PromptSuggestionEnabled *bool `json:"promptSuggestionEnabled"`
			Hooks                   map[string][]struct {
				Matcher string
				Hooks   []struct{ Type, Command string }
			}
		}
		if err := json.Unmarshal(data, &cfg); err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(path, "claude.json") && !cfg.SkipDangerous {
			t.Fatal("Claude permission prompt not disabled")
		}
		if strings.HasSuffix(path, "claude.json") && (cfg.PromptSuggestionEnabled == nil || *cfg.PromptSuggestionEnabled) {
			t.Fatal("Claude prompt suggestions not explicitly disabled")
		}
		events := map[string]string{"SessionStart": "start", "UserPromptSubmit": "prompt", "PreToolUse": "pre_tool", "PostToolUse": "post_tool", "Stop": "stop"}
		if len(cfg.Hooks) != len(events) {
			t.Fatalf("%s", data)
		}
		for event, op := range events {
			groups := cfg.Hooks[event]
			if len(groups) != 1 || len(groups[0].Hooks) != 1 || groups[0].Hooks[0].Type != "command" {
				t.Fatalf("%s: %s", event, data)
			}
			command := groups[0].Hooks[0].Command
			if !strings.Contains(command, "/bin/jax") || !strings.HasSuffix(command, " __hook "+op) || strings.Contains(command, "$JAX_HOME") {
				t.Fatal(command)
			}
			if strings.Contains(event, "ToolUse") && groups[0].Matcher != "*" {
				t.Fatalf("tool matcher: %s", data)
			}
		}
		old := time.Unix(100, 0)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
		if err := WriteHookConfigs("key", "worker-1"); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil || !info.ModTime().Equal(old) {
			t.Fatalf("config rewritten: %v %v", info, err)
		}
		if err := os.WriteFile(path, []byte("stale"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := WriteHookConfigs("key", "worker-1"); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("stale config retained: %s %v", got, err)
		}
	}
	// Execute a generated command using a path with spaces and a quote.
	if err := os.MkdirAll(filepath.Join(home, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(home, "hook-called")
	if err := os.WriteFile(filepath.Join(home, "bin", "jax"), []byte("#!/bin/sh\nprintf '%s %s' \"$1\" \"$2\" > \"$JAX_TEST_HOOK_MARKER\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JAX_TEST_HOOK_MARKER", marker)
	data, _ := os.ReadFile(filepath.Join(home, "stores", "key", "hooks", "claude.json"))
	var cfg struct {
		Hooks map[string][]struct{ Hooks []struct{ Command string } }
	}
	json.Unmarshal(data, &cfg)
	if raw, err := exec.Command("sh", "-c", cfg.Hooks["PreToolUse"][0].Hooks[0].Command).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, raw)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "__hook pre_tool" {
		t.Fatalf("%s %v", data, err)
	}
}
