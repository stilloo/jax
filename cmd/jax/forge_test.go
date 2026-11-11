package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestForgeCheckWithoutStore(t *testing.T) {
	for _, name := range []string{"git", "github"} {
		t.Run(name, func(t *testing.T) {
			f := passFixture(t)
			home := t.TempDir()
			if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("forge_env = {GH_CONFIG_DIR='fixture-account'}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			f.env = append(f.env, "JAX_HOME="+home)
			args := []string{"forge", "check", name}
			if name == "github" {
				args = append(args, "--repo", "fixture/jax-forge-check")
			}
			before := gitCLI(t, f.repo, "ls-remote", "origin")
			out := f.run(t, "", 0, args...)
			if name == "git" && gitCLI(t, f.repo, "ls-remote", "origin") != before {
				t.Fatal("git check touched caller origin")
			}
			if name == "github" && !strings.Contains(out, "gh repo delete fixture/jax-forge-check --yes") {
				t.Fatal("cleanup command missing: " + out)
			}
			for _, label := range []string{"open head", "checks state", "verdict idempotent", "landed", "closed"} {
				if !strings.Contains(out, "PASS "+label) {
					t.Fatalf("missing %s:\n%s", label, out)
				}
			}
			if entries, _ := os.ReadDir(home); len(entries) != 1 {
				t.Fatalf("check opened store: %v", entries)
			}
			if got := gitCLI(t, f.repo, "ls-remote", "--heads", "origin", "jax-check-*"); got != "" {
				t.Fatalf("scratch branches leaked: %s", got)
			}
			if name == "github" {
				var dir string
				for _, entry := range f.env {
					if strings.HasPrefix(entry, "JAX_FAKE_GH=") {
						dir = strings.TrimPrefix(entry, "JAX_FAKE_GH=")
					}
				}
				data, err := os.ReadFile(filepath.Join(dir, "prs.json"))
				if err != nil {
					t.Fatal(err)
				}
				var state map[string]json.RawMessage
				if err := json.Unmarshal(data, &state); err != nil {
					t.Fatal(err)
				}
				counts := map[string]int{}
				for key, raw := range state {
					if key == "statuses" {
						continue
					}
					var pr struct{ State string }
					if err := json.Unmarshal(raw, &pr); err != nil {
						t.Fatal(err)
					}
					counts[pr.State]++
				}
				if counts["MERGED"] != 1 || counts["CLOSED"] != 1 {
					t.Fatalf("check lifecycle: %s", data)
				}
				calls, err := os.ReadFile(filepath.Join(dir, "calls.jsonl"))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(calls), `"gh_config_dir":"fixture-account"`) {
					t.Fatalf("forge_env lost: %s", calls)
				}
				for _, line := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
					var call struct {
						Args []string
						Cwd  string
					}
					if err := json.Unmarshal([]byte(line), &call); err != nil {
						t.Fatal(err)
					}
					if call.Args[0] == "pr" && (call.Args[1] == "create" || call.Args[1] == "merge" || call.Args[1] == "close") && !strings.HasSuffix(call.Cwd, string(filepath.Separator)+"clone") {
						t.Fatalf("PR command outside check clone: %s", line)
					}
				}
			}
		})
	}
}
func TestForgeCheckRefusesUnsafeRepoBeforeCommands(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	t.Setenv("JAX_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("forge='github'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(dir, "called")
	for _, name := range []string{"gh", "git"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nprintf called > \"$JAX_TEST_COMMANDS\"\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("JAX_TEST_COMMANDS", record)
	for _, repo := range []string{"owner/production", "owner/repo", "jax-forge-check-owner/production", "owner/jax-forge-check/extra", "owner/-jax-forge-check"} {
		var out, stderr bytes.Buffer
		if code := run([]string{"forge", "check", "github", "--repo", repo}, &out, &stderr); code != 2 {
			t.Fatalf("%s: %d %s %s", repo, code, &out, &stderr)
		}
		if _, err := os.Stat(record); !os.IsNotExist(err) {
			t.Fatal("unsafe repo called git or gh")
		}
	}
}
func TestForgeCheckCreatesMissingRepo(t *testing.T) {
	f := passFixture(t)
	f.env = append(f.env, "JAX_FAKE_GH_REPO_ABSENT=1", "JAX_FAKE_GH_REMOTE="+filepath.Join(t.TempDir(), "check.git"))
	f.run(t, "", 0, "forge", "check", "github", "--repo", "fixture/jax-forge-check")
	for _, entry := range f.env {
		if strings.HasPrefix(entry, "JAX_FAKE_GH=") {
			data, err := os.ReadFile(filepath.Join(strings.TrimPrefix(entry, "JAX_FAKE_GH="), "calls.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), `"repo","create","fixture/jax-forge-check","--private"`) {
				t.Fatalf("repo was not created private: %s", data)
			}
		}
	}
}
func TestForgeCheckNegativeAssertions(t *testing.T) {
	f := passFixture(t)
	// jax resolves a forge next to its own executable before PATH, so the
	// wrapper takes the sibling's place and calls the real forge renamed.
	sibling := filepath.Join(filepath.Dir(f.binary), "jax-forge-git")
	real := filepath.Join(t.TempDir(), "jax-forge-git")
	if err := os.Rename(sibling, real); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"landed", "closed"} {
		t.Run(state, func(t *testing.T) {
			script := `#!/bin/sh
request=$(cat)
raw=$(printf '%s\n' "$request" | "$JAX_REAL_FORGE" "$@") || exit $?
case "$raw" in
*\"state\":\"$JAX_FALSE_STATE\"*) printf '{"state":"open","head":"unused"}';;
*) printf '%s' "$raw";;
esac
`
			if err := os.WriteFile(sibling, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			broken := f
			broken.env = append(append([]string{}, f.env...), "JAX_REAL_FORGE="+real, "JAX_FALSE_STATE="+state)
			out := broken.run(t, "", 1, "forge", "check", "git")
			if !strings.Contains(out, "FAIL "+state) {
				t.Fatalf("assertion did not fail: %s", out)
			}
		})
	}
}

func TestDoneEmptyRefCLI(t *testing.T) {
	f, _ := liveCLIFixture(t)
	f.run(t, "", 0, "assign", "T-1", "worker-1")
	f.run(t, "worker-1", 0, "req", "start", "T-1", "--claim", "1")
	out := f.run(t, "worker-1", 3, "req", "done", "T-1", "--claim", "1", "--sha", "head", "--ref", "")
	if !strings.Contains(out, "ref and sha are required") {
		t.Fatal(out)
	}
}
