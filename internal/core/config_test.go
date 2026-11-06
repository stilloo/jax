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
	if config.Runtime != "fake" || config.ExportRemote != "origin" || config.PassEvery != "2m" || !config.TestClock || len(config.Agents) != 1 || config.Agents[0].Env["KEY"] != "value" || config.Agents[0].ProfileDir != "~/.codex" {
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
