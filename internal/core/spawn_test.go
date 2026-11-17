package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func isolatedCLIConfig(t *testing.T) map[string]string {
	t.Helper()
	env := map[string]string{}
	for _, key := range []string{"HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		t.Setenv(key, t.TempDir())
		env[key] = t.TempDir()
	}
	return env
}
func TestSpawnRequestArgvEnvAndTrust(t *testing.T) {
	for _, cli := range []string{"claude", "codex", "echo"} {
		for _, model := range []string{"", "chosen"} {
			t.Run(cli+"/"+model, func(t *testing.T) {
				env := isolatedCLIConfig(t)
				f := assignedFixture(t)
				env["KEEP"] = "value"
				env["JAX_AGENT"] = "wrong"
				env["JAX_KEY"] = "wrong"
				env["JAX_HOME"] = "wrong"
				a := AgentConfig{Name: "worker-1", CLI: []string{"/bin/" + cli, "--permission-choice"}, Model: model, Env: env}
				original := append([]string{}, a.CLI...)
				home := filepath.Join(f.Store.Home, "homes", f.Store.Key, a.Name)
				req, err := f.spawnRequest(a, 2, home)
				if err != nil {
					t.Fatal(err)
				}
				want := append([]string{}, original...)
				if cli == "claude" {
					if model != "" {
						want = append(want, "--model", model)
					}
					want = append(want, "--settings", filepath.Join(f.Store.Home, "stores", f.Store.Key, "hooks", "claude.json"), "--add-dir", filepath.Join(f.Store.Home, "worktrees", f.Store.Key))
				}
				if cli == "codex" {
					if model != "" {
						want = append(want, "-m", model)
					}
					want = append(want, "--dangerously-bypass-hook-trust", "-c", "check_for_update_on_startup=false")
				}
				if !reflect.DeepEqual(req.Argv, want) || !reflect.DeepEqual(a.CLI, original) || a.Env["JAX_AGENT"] != "wrong" {
					t.Fatalf("argv=%v want=%v", req.Argv, want)
				}
				if req.Name != "jax-"+f.Store.Key+"-worker-1-g2" || req.Cwd != filepath.Join(home, "repo") || req.Headless || req.Env["JAX_AGENT"] != a.Name || req.Env["JAX_KEY"] != f.Store.Key || req.Env["JAX_HOME"] != f.Store.Home || req.Env["KEEP"] != "value" {
					t.Fatalf("request=%+v", req)
				}
				if cli != "echo" {
					file := filepath.Join(env["CLAUDE_CONFIG_DIR"], ".claude.json")
					if cli == "codex" {
						file = filepath.Join(env["CODEX_HOME"], "config.toml")
					}
					if _, err := os.Stat(file); err != nil {
						t.Fatal("agent config env ignored", err)
					}
					data, err := os.ReadFile(filepath.Join(f.Store.Home, "trust.json"))
					if err != nil || !strings.Contains(string(data), "worker-1") || !strings.Contains(string(data), "worktrees") {
						t.Fatalf("trust=%s %v", data, err)
					}
				}
			})
		}
	}
}
func TestSpawnRequestPromptSuggestions(t *testing.T) {
	const key = "CLAUDE_CODE_ENABLE_PROMPT_SUGGESTION"
	for _, cli := range []string{"claude", "codex", "echo"} {
		for _, configured := range []bool{false, true} {
			name := "unset"
			if configured {
				name = "enabled"
			}
			t.Run(cli+"/"+name, func(t *testing.T) {
				env := isolatedCLIConfig(t)
				if configured {
					env[key] = "true"
				}
				f := assignedFixture(t)
				req, err := f.spawnRequest(AgentConfig{Name: "worker-1", CLI: []string{"/bin/" + cli}, Env: env}, 0, t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				want, present := env[key]
				if cli == "claude" {
					want, present = "false", true
				}
				if got, ok := req.Env[key]; got != want || ok != present {
					t.Fatalf("%s=%q (present=%t), want %q (present=%t)", key, got, ok, want, present)
				}
				if got, ok := env[key]; ok != configured || (configured && got != "true") {
					t.Fatalf("agent env mutated: %v", env)
				}
			})
		}
	}
}

func TestPassTrustBeforeSpawnAndFailureLog(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "parse failure"}[broken], func(t *testing.T) {
			env := isolatedCLIConfig(t)
			f := sessionRuntime(t, remoteFactory(t))
			f.Config.Agents[0].CLI = []string{"codex", "--user-permission"}
			f.Config.Agents[0].Model = "chosen"
			f.Config.Agents[0].Env = env
			file := filepath.Join(env["CODEX_HOME"], "config.toml")
			if broken {
				if err := os.WriteFile(file, []byte("broken = ["), 0600); err != nil {
					t.Fatal(err)
				}
			}
			calls := filepath.Join(t.TempDir(), "spawn.json")
			dir := t.TempDir()
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("JAX_SPAWN_REQUEST", calls)
			t.Setenv("JAX_EXPECT_CODEX_CONFIG", file)
			script := `#!/bin/sh
 if [ "$1" != spawn ];then cat >/dev/null;printf '{}';exit 0;fi
 test -f "$JAX_EXPECT_CODEX_CONFIG" || exit 1
 cat > "$JAX_SPAWN_REQUEST"
 printf '{"handle":"new"}'
`
			if err := os.WriteFile(filepath.Join(dir, "jax-runtime-session"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			if _, err := f.passAgents(context.Background()); err != nil {
				t.Fatal(err)
			}
			if broken {
				if _, err := os.Stat(calls); !os.IsNotExist(err) {
					t.Fatal("spawn called after trust failure")
				}
				if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='side_effect' AND result LIKE 'failed:%'"); got != "1" {
					t.Fatal(got)
				}
				return
			}
			data, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			var req struct {
				Argv []string
				Env  map[string]string
			}
			if err := json.Unmarshal(data, &req); err != nil {
				t.Fatal(err)
			}
			if req.Env["JAX_KEY"] != f.Store.Key || req.Env["JAX_AGENT"] != "worker-1" || !strings.Contains(strings.Join(req.Argv, " "), "-m chosen --dangerously-bypass-hook-trust -c check_for_update_on_startup=false") {
				t.Fatalf("spawn=%s", data)
			}
			if strings.Contains(string(data), "trust_paths") {
				t.Fatal("backend received trust paths")
			}
		})
	}
}

func TestSpawnJAXHomeIsAbsolute(t *testing.T) {
	f := assignedFixture(t)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(cwd, f.Store.Home)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("JAX_HOME", relative)
	req, err := f.spawnRequest(AgentConfig{Name: "worker-1", CLI: []string{"echo"}}, 0, "/home")
	if err != nil {
		t.Fatal(err)
	}
	if req.Env["JAX_HOME"] != f.Store.Home || !filepath.IsAbs(req.Env["JAX_HOME"]) {
		t.Fatal(req.Env)
	}
}

func TestSpawnRequestPATH(t *testing.T) {
	f := assignedFixture(t)
	bin := filepath.Join(f.Store.Home, "bin")
	for _, tc := range []struct {
		name, path, want string
		inherited        string
		configured       bool
	}{
		{"inherited", "", bin + ":/pass/rex:/pass/git", "/pass/rex:/pass/git", false},
		{"inherited bin already present", "", bin + ":/pass/rex:" + bin, "/pass/rex:" + bin, false},
		{"configured", "/agent/bin", bin + ":/agent/bin", "", true},
		{"already present", "/agent/bin:" + bin + ":/other", "/agent/bin:" + bin + ":/other", "", true},
		{"similar directory", bin + "-other", bin + ":" + bin + "-other", "", true},
		{"empty override", "", bin, "", true},
		{"empty inherited", "", bin, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", tc.inherited)
			env := map[string]string{}
			if tc.configured {
				env["PATH"] = tc.path
			}
			req, err := f.spawnRequest(AgentConfig{Name: "worker-1", CLI: []string{"echo"}, Env: env}, 0, "/home")
			if err != nil {
				t.Fatal(err)
			}
			if req.Env["PATH"] != tc.want {
				t.Fatalf("PATH=%q want %q", req.Env["PATH"], tc.want)
			}
			if path, ok := env["PATH"]; ok != tc.configured || path != tc.path {
				t.Fatalf("config mutated: %v", env)
			}
		})
	}
}
