package main

import (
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
			out := f.run(t, "", 0, "forge", "check", name, f.repo)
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
			}
		})
	}
}
func TestForgeCheckFailure(t *testing.T) {
	f := passFixture(t)
	out := f.run(t, "", 1, "forge", "check", "git", filepath.Join(t.TempDir(), "missing"))
	if !strings.Contains(out, "FAIL") {
		t.Fatalf("missing failure assertion: %s", out)
	}
	f.run(t, "", 1, "forge", "check", "unknown", f.repo)
}
