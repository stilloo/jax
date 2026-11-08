package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("JAX_HOME", home)
	data := `runtime = "fake"
export_remote = "origin"
pass_every = "2m"
test_clock = true
[[agent]]
name = "worker-1"
role = "worker"
cli = ["codex","--flag"]
family = "openai"
model = "test"
profile_dir = "~/.codex"
env = {KEY = "value"}
[[agent]]
name = "dispatcher"
role = "dispatcher"
`
	write := func(value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(data)
	config, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if config.Runtime != "fake" || config.ExportRemote != "origin" || config.PassEvery != "2m" || !config.TestClock || len(config.Agents) != 2 || config.Agents[0].Env["KEY"] != "value" || config.Agents[0].ProfileDir != "~/.codex" || config.Agents[1].Role != "dispatcher" {
		t.Fatalf("config=%+v", config)
	}
	t.Setenv("JAX_TEST_NOW", "2026-11-05T00:00:00Z")
	now, err := config.Clock().Now()
	if err != nil || now.Format(time.RFC3339) != "2026-11-05T00:00:00Z" {
		t.Fatalf("configured clock=%v, %v", now, err)
	}
	for _, bad := range []string{data + "unknown = true\n", strings.Replace(data, "test_clock", "test_clok", 1), strings.Replace(data, "worker-1", "timer", 1), strings.Replace(data, "worker-1", "pass", 1), "broken = ["} {
		write(bad)
		if _, err := LoadConfig(); err == nil {
			t.Fatalf("accepted invalid config: %s", bad)
		}
	}
}

func TestConfigAgentValidation(t *testing.T) {
	t.Setenv("JAX_HOME", t.TempDir())
	for _, tc := range []struct{ name, text, want string }{
		{"invalid role", `[[agent]]
name = "worker-1"
role = "reviewer"
`, "invalid agent role"},
		{"missing role", `[[agent]]
name = "worker-1"
`, "invalid agent role"},
		{"duplicate name", `[[agent]]
name = "worker-1"
role = "worker"
[[agent]]
name = "worker-1"
role = "dispatcher"
`, "duplicate agent name"},
		{"timer", `[[agent]]
name = "timer"
role = "worker"
`, "reserved agent name"},
		{"pass", `[[agent]]
name = "pass"
role = "dispatcher"
`, "reserved agent name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(os.Getenv("JAX_HOME"), "config.toml"), []byte(tc.text), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error=%v; want %s", err, tc.want)
			}
		})
	}
}

func TestForgeConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("JAX_HOME", home)
	for _, name := range []string{"", "git", "github", "other"} {
		text := ""
		if name != "" {
			text = "forge='" + name + "'\n"
		}
		text += "[forge_env]\nGH_CONFIG_DIR='/separate/account'\n"
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig()
		if name == "other" {
			if err == nil {
				t.Fatal("invalid forge accepted")
			}
			continue
		}
		want := name
		if want == "" {
			want = "git"
		}
		if err != nil || cfg.Forge != want || cfg.ForgeEnv["GH_CONFIG_DIR"] != "/separate/account" {
			t.Fatalf("%+v %v", cfg, err)
		}
	}
}
