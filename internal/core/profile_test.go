package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func TestIsolatedProfileSpawnEnvironmentTrustAndSkills(t *testing.T) {
	for _, isolate := range []bool{false, true} {
		for _, cli := range []string{"claude", "codex", "agent"} {
			t.Run(cli+"/"+map[bool]string{false: "personal", true: "isolated"}[isolate], func(t *testing.T) {
				env := isolatedCLIConfig(t)
				f := liveRuntime(t, remoteFactory(t))
				f.Config.IsolateUserConfig = isolate
				// The fake runtime records the argv; it never executes this CLI.
				f.Config.Agents[0].CLI = []string{filepath.Join(t.TempDir(), cli)}
				f.Config.Agents[0].Env = env
				skill := filepath.Join(env["HOME"], ".agents", "skills", "personal", "SKILL.md")
				writeFile(t, skill, []byte("personal"))
				profile := filepath.Join(f.Store.Home, "profiles", cli)
				instruction := "AGENTS.md"
				if cli == "claude" {
					instruction = "CLAUDE.md"
				}
				writeFile(t, filepath.Join(profile, instruction), []byte("shared instructions"))
				agentsPass(t, f)
				requests := spawnRequests(t)
				if len(requests) != 1 {
					t.Fatalf("requests=%v", requests)
				}
				req := requests[0]
				key := profileEnvKey(cli)
				if key == "" {
					return
				}
				want := env[key]
				if isolate {
					want = profile
				}
				if req.Env[key] != want {
					t.Fatalf("env=%v want %s=%s", req.Env, key, want)
				}
				if readFile(t, filepath.Join(profile, instruction)) != "shared instructions" {
					t.Fatal("profile instructions changed")
				}
				file := filepath.Join(want, ".claude.json")
				if cli == "codex" {
					file = filepath.Join(want, "config.toml")
				}
				text := readFile(t, file)
				home := filepath.Join(f.Store.Home, "homes", f.Store.Key, "worker-1")
				for _, path := range []string{home, filepath.Join(home, "repo"), filepath.Join(f.Store.Home, "worktrees", f.Store.Key)} {
					if !strings.Contains(text, path) {
						t.Fatalf("trust missing %s: %s", path, text)
					}
				}
				if cli == "codex" && strings.Contains(text, skill) != isolate {
					t.Fatalf("skills=%s", text)
				}
				if isolate {
					if _, err := os.Stat(filepath.Join(env[key], filepath.Base(file))); !os.IsNotExist(err) {
						t.Fatalf("personal config touched: %v", err)
					}
				}
			})
		}
	}
}

func TestProfileEnvironmentOnlyAddedWhenEnabled(t *testing.T) {
	f := remoteFactory(t)
	for _, cli := range []string{"claude", "codex", "agent"} {
		a := AgentConfig{Name: "worker-1", CLI: []string{cli}}
		if env := f.agentEnvironment(a); env["CODEX_HOME"] != "" || env["CLAUDE_CONFIG_DIR"] != "" {
			t.Fatal(env)
		}
		f.Config.IsolateUserConfig = true
		env := f.agentEnvironment(a)
		if key := profileEnvKey(cli); key != "" && env[key] != filepath.Join(f.Store.Home, "profiles", cli) {
			t.Fatal(env)
		}
		f.Config.IsolateUserConfig = false
	}
}

func TestUpRequiresAllConfiguredProfiles(t *testing.T) {
	f := liveRuntime(t, remoteFactory(t))
	f.Config.IsolateUserConfig = true
	f.Config.Agents = []AgentConfig{{Name: "worker-1", Role: "worker", CLI: []string{"/fake/claude"}}, {Name: "dispatcher", Role: "dispatcher", CLI: []string{"/fake/codex"}}}
	for _, cli := range []string{"claude", "codex"} {
		result := control(t, f, Actor{"human", "human"}, "up", "", "")
		if result.Code != 3 || !strings.Contains(result.Result, "jax auth "+cli) {
			t.Fatalf("up=%+v", result)
		}
		wantState(t, f, "0", "SELECT count(*) FROM agent WHERE name='timer'")
		if calls(t, "spawn") != 0 {
			t.Fatal("spawn before authentication")
		}
		file, content := "auth.json", "{}"
		if cli == "claude" {
			file, content = ".claude.json", `{"oauthAccount":{"emailAddress":"test@example.invalid"}}`
		}
		writeFile(t, filepath.Join(f.Store.Home, "profiles", cli, file), []byte(content))
	}
	if result := control(t, f, Actor{"human", "human"}, "up", "", ""); result.Code != 0 {
		t.Fatal(result)
	}
	if calls(t, "spawn") != 1 {
		t.Fatal("authenticated up did not start timer")
	}
}

func TestProfileLoginDetection(t *testing.T) {
	f := remoteFactory(t)
	for _, tc := range []struct {
		text string
		want bool
		bad  bool
	}{{`{}`, false, false}, {`{"oauthAccount":null}`, false, false}, {`{"oauthAccount":{"emailAddress":"test"}}`, true, false}, {`broken`, false, true}} {
		writeFile(t, filepath.Join(f.Store.Home, "profiles", "claude", ".claude.json"), []byte(tc.text))
		got, err := profileLoggedIn(f.Store.Home, "claude")
		if got != tc.want || (err != nil) != tc.bad {
			t.Fatalf("%s: %t %v", tc.text, got, err)
		}
	}
}

func TestIsolationConfigLoadsAndDefaultsOff(t *testing.T) {
	isolatedCLIConfig(t)
	t.Setenv("JAX_HOME", t.TempDir())
	for _, text := range []string{"", "isolate_user_config = true"} {
		writeFile(t, filepath.Join(os.Getenv("JAX_HOME"), "config.toml"), []byte(text))
		config, err := LoadConfig()
		if err != nil || config.IsolateUserConfig != (text != "") {
			t.Fatalf("config=%+v err=%v", config, err)
		}
	}
}

func TestAuthRejectsAgentsBeforeRunningCLI(t *testing.T) {
	f := remoteFactory(t)
	for _, role := range []string{"worker", "architect", "dispatcher", "reviewer", "timer"} {
		err := f.Auth(context.Background(), Actor{"agent", role}, "codex", nil, os.Stdout, os.Stderr)
		if store.ExitCode(err) != 3 {
			t.Fatalf("role=%s err=%v", role, err)
		}
	}
}
