package core

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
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
				settings := filepath.Join(f.Store.Home, "profiles", "claude", "settings.json")
				if isolate {
					writeFile(t, settings, []byte(`{"theme":"dark","claudeMdExcludes":["/human/custom.md"]}`))
				}
				agentsPass(t, f)
				requests := spawnRequests(t)
				if len(requests) != 1 {
					t.Fatalf("requests=%v", requests)
				}
				req := requests[0]
				if isolate {
					for _, target := range []string{"claude", "codex"} {
						if req.Env[profileEnvKey(target)] != filepath.Join(f.Store.Home, "profiles", target) {
							t.Fatalf("environment=%v", req.Env)
						}
					}
					if text := readFile(t, filepath.Join(f.Store.Home, "profiles", "codex", "config.toml")); !strings.Contains(text, skill) {
						t.Fatal("subprocess skills not isolated", text)
					}
					first := readFile(t, settings)
					var config struct {
						Theme    string
						Excludes []string `json:"claudeMdExcludes"`
					}
					if err := json.Unmarshal([]byte(first), &config); err != nil {
						t.Fatal(err)
					}
					real, err := filepath.EvalSymlinks(f.Store.Home)
					if err != nil {
						t.Fatal(err)
					}
					paths := map[string]bool{}
					for _, root := range []string{f.Store.Home, real} {
						for dir := root; filepath.Dir(dir) != dir; {
							dir = filepath.Dir(dir)
							for _, name := range []string{"CLAUDE.md", "CLAUDE.local.md", ".claude/CLAUDE.md", ".claude/rules/**"} {
								paths[filepath.Join(dir, name)] = true
							}
						}
					}
					var ancestors []string
					for path := range paths {
						ancestors = append(ancestors, path)
					}
					sort.Strings(ancestors)
					want := append([]string{"/human/custom.md"}, ancestors...)
					if config.Theme != "dark" || !slices.Equal(config.Excludes, want) {
						t.Fatalf("settings=%s want excludes=%q", first, want)
					}
					t.Setenv("JAX_LIVE_STATE", "exited")
					agentsPass(t, f)
					if calls(t, "spawn") != 2 || readFile(t, settings) != first {
						t.Fatal("respawn changed Claude exclusions")
					}
				} else if _, err := os.Stat(settings); !os.IsNotExist(err) {
					t.Fatalf("profile settings touched without isolation: %v", err)
				}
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
	for _, cli := range []string{"claude", "codex", "agent", ""} {
		a := AgentConfig{Name: "worker-1"}
		if cli != "" {
			a.CLI = []string{cli}
		}
		if env := f.agentEnvironment(a); env["CODEX_HOME"] != "" || env["CLAUDE_CONFIG_DIR"] != "" {
			t.Fatal(env)
		}
		f.Config.IsolateUserConfig = true
		env := f.agentEnvironment(a)
		for _, target := range []string{"claude", "codex"} {
			if env[profileEnvKey(target)] != filepath.Join(f.Store.Home, "profiles", target) {
				t.Fatal(env)
			}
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
	isolatedCLIConfig(t)
	f := remoteFactory(t)
	fake := filepath.Join(t.TempDir(), "codex")
	marker := filepath.Join(t.TempDir(), "auth-called")
	t.Setenv("JAX_AUTH_MARKER", marker)
	if err := os.WriteFile(fake, []byte("#!/bin/sh\ntouch \"$JAX_AUTH_MARKER\"\nexit 93\n"), 0700); err != nil {
		t.Fatal(err)
	}
	f.Config.Agents[0].CLI = []string{fake}
	for _, role := range []string{"worker", "architect", "dispatcher", "reviewer", "timer"} {
		err := f.Auth(context.Background(), Actor{"agent", role}, "codex", nil, io.Discard, io.Discard)
		if store.ExitCode(err) != 3 {
			t.Fatalf("role=%s err=%v", role, err)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("agent ran authentication", err)
		}
	}
}

func TestSubprocessJudgesRequireBothProfiles(t *testing.T) {
	for _, role := range []string{"architect", "dispatcher", "worker"} {
		for _, mode := range []string{"subprocess", "resident"} {
			t.Run(role+"/"+mode, func(t *testing.T) {
				isolatedCLIConfig(t)
				f := liveRuntime(t, remoteFactory(t))
				f.Config.IsolateUserConfig = true
				f.Config.Reviews = mode
				f.Config.Agents = []AgentConfig{{Name: "worker-1", Role: role, CLI: []string{filepath.Join(t.TempDir(), "claude")}}}
				writeFile(t, filepath.Join(f.Store.Home, "profiles", "claude", ".claude.json"), []byte(`{"oauthAccount":{"emailAddress":"fake"}}`))
				result := control(t, f, Actor{"human", "human"}, "up", "", "")
				needsCodex := mode == "subprocess" && role != "worker"
				if needsCodex {
					if result.Code != 3 || !strings.Contains(result.Result, "jax auth codex") || calls(t, "spawn") != 0 {
						t.Fatalf("up=%+v", result)
					}
					writeFile(t, filepath.Join(f.Store.Home, "profiles", "codex", "auth.json"), []byte("{}"))
					if result := control(t, f, Actor{"human", "human"}, "up", "", ""); result.Code != 0 {
						t.Fatal(result)
					}
				} else if result.Code != 0 {
					t.Fatal(result)
				}
			})
		}
	}
}

func TestIsolatedProfilesSurviveDownUpWithTwoAgents(t *testing.T) {
	isolatedCLIConfig(t)
	f := liveRuntime(t, remoteFactory(t))
	f.Config.IsolateUserConfig = true
	f.Config.Agents = []AgentConfig{{Name: "worker-1", Role: "worker", CLI: []string{filepath.Join(t.TempDir(), "claude")}}, {Name: "worker-2", Role: "worker", CLI: []string{filepath.Join(t.TempDir(), "codex")}}}
	skill := filepath.Join(os.Getenv("HOME"), ".agents", "skills", "personal", "SKILL.md")
	writeFile(t, skill, []byte("personal"))
	writeFile(t, filepath.Join(f.Store.Home, "profiles", "claude", ".claude.json"), []byte(`{"oauthAccount":{"emailAddress":"fake"}}`))
	writeFile(t, filepath.Join(f.Store.Home, "profiles", "codex", "auth.json"), []byte("{}"))
	for cycle := 0; cycle < 3; cycle++ {
		if result := control(t, f, Actor{"human", "human"}, "up", "", ""); result.Code != 0 {
			t.Fatal(result)
		}
		agentsPass(t, f)
		wantState(t, f, "2", "SELECT count(*) FROM agent WHERE name<>'timer' AND handle IS NOT NULL")
		if result := control(t, f, Actor{"human", "human"}, "down", "", ""); result.Code != 0 {
			t.Fatal(result)
		}
		config := readFile(t, filepath.Join(f.Store.Home, "profiles", "codex", "config.toml"))
		if !strings.Contains(config, skill) || strings.Contains(config, "trust_level") {
			t.Fatalf("profile=%s", config)
		}
	}
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='side_effect'")
}

func TestInlineSkillsFailureBlocksSpawnUntilRepaired(t *testing.T) {
	isolatedCLIConfig(t)
	f := liveRuntime(t, remoteFactory(t))
	f.Config.IsolateUserConfig = true
	f.Config.Agents[0].CLI = []string{filepath.Join(t.TempDir(), "codex")}
	file := filepath.Join(f.Store.Home, "profiles", "codex", "config.toml")
	original := "[skills]\nconfig = []\n"
	writeFile(t, file, []byte(original))
	for attempt := 0; attempt < 2; attempt++ {
		warnings, err := f.passAgents(context.Background())
		if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0].Error(), file) {
			t.Fatalf("warnings=%v error=%v", warnings, err)
		}
		if calls(t, "spawn") != 0 {
			t.Fatal("spawned with conflicting skills config")
		}
		needs, err := f.NeedsYou(context.Background())
		if err != nil || len(needs.Items) != 1 || needs.Items[0].Kind != "profile_config" || !strings.Contains(needs.Items[0].Body, "inline skills.config") || !strings.Contains(needs.Items[0].Body, file) {
			t.Fatalf("needs-you=%+v error=%v", needs, err)
		}
		if readFile(t, file) != original {
			t.Fatal("invalid profile changed")
		}
	}
	wantState(t, f, "0:0", "SELECT spawn_gen||':'||restarts FROM agent WHERE name='worker-1'")
	writeFile(t, file, []byte("model='chosen'\n"))
	agentsPass(t, f)
	if calls(t, "spawn") != 1 {
		t.Fatal("profile repair not retried")
	}
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='profile_config' AND state='answered' AND answer='profile config succeeded'")
}

func TestClaudeExcludesFailureBlocksSpawnUntilRepaired(t *testing.T) {
	for _, cli := range []string{"claude", "codex"} {
		t.Run(cli, func(t *testing.T) {
			isolatedCLIConfig(t)
			f := liveRuntime(t, remoteFactory(t))
			f.Config.IsolateUserConfig = true
			f.Config.Agents[0].CLI = []string{filepath.Join(t.TempDir(), cli)}
			file := filepath.Join(f.Store.Home, "profiles", "claude", "settings.json")
			original := `{"claudeMdExcludes":"custom"}`
			writeFile(t, file, []byte(original))
			skills := filepath.Join(f.Store.Home, "profiles", "codex", "config.toml")
			if cli == "codex" {
				writeFile(t, skills, []byte("[skills]\nconfig = []\n"))
			}
			for attempt := 0; attempt < 2; attempt++ {
				warnings, err := f.passAgents(context.Background())
				if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0].Error(), file) {
					t.Fatalf("warnings=%v error=%v", warnings, err)
				}
				if calls(t, "spawn") != 0 {
					t.Fatal("spawned with invalid Claude exclusions")
				}
				needs, err := f.NeedsYou(context.Background())
				if err != nil || len(needs.Items) != 1 || needs.Items[0].Kind != "profile_config" || !strings.Contains(needs.Items[0].Body, "claudeMdExcludes must be an array of strings") || !strings.Contains(needs.Items[0].Body, file) {
					t.Fatalf("needs-you=%+v error=%v", needs, err)
				}
				if cli == "codex" && !strings.Contains(needs.Items[0].Body, "inline skills.config") {
					t.Fatal("skills failure missing from shared profile item", needs.Items[0])
				}
				if readFile(t, file) != original {
					t.Fatal("invalid profile settings changed")
				}
			}
			wantState(t, f, "0:0", "SELECT spawn_gen||':'||restarts FROM agent WHERE name='worker-1'")
			writeFile(t, file, []byte(`{"theme":"dark"}`))
			if cli == "codex" {
				writeFile(t, skills, []byte("model='chosen'\n"))
			}
			agentsPass(t, f)
			if calls(t, "spawn") != 1 {
				t.Fatal("profile repair not retried")
			}
			wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='profile_config' AND state='answered' AND answer='profile config succeeded'")
		})
	}
}

func TestClaudeExcludesSettingsIgnoredWithoutIsolation(t *testing.T) {
	isolatedCLIConfig(t)
	f := liveRuntime(t, remoteFactory(t))
	file := filepath.Join(f.Store.Home, "profiles", "claude", "settings.json")
	original := `{"claudeMdExcludes":"custom"}`
	writeFile(t, file, []byte(original))
	agentsPass(t, f)
	if calls(t, "spawn") != 1 || readFile(t, file) != original {
		t.Fatal("profile settings used without isolation")
	}
	wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='profile_config'")
}
