package core

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestTrackedRepositoryHooksPreservedAndRefreshed(t *testing.T) {
	for _, isolate := range []bool{false, true} {
		t.Run(fmt.Sprint(isolate), func(t *testing.T) {
			isolatedCLIConfig(t)
			f := liveRuntime(t, remoteFactory(t))
			f.Config.IsolateUserConfig = isolate
			f.Config.Agents[0].CLI = []string{filepath.Join(t.TempDir(), "codex")}
			repo := filepath.Dir(f.Store.RepoPath)
			file := filepath.Join(repo, ".codex", "hooks.json")
			config := func(version string) string {
				return fmt.Sprintf(`{"note":"repo","hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"repo-start-%s"}]}],"Custom":[{"hooks":[{"type":"command","command":"repo-custom"}]}]}}`+"\n", version)
			}
			publish := func(version string) {
				t.Helper()
				writeFile(t, file, []byte(config(version)))
				gitSpec(t, repo, "add", "-f", "--", ".codex/hooks.json")
				commitSpec(t, repo)
				gitSpec(t, repo, "push", "origin", "HEAD")
			}
			check := func(version string) {
				t.Helper()
				checkout := filepath.Join(f.Store.Home, "homes", f.Store.Key, "worker-1", "repo")
				text := readFile(t, filepath.Join(checkout, ".codex", "hooks.json"))
				if isolate {
					if text != config(version) {
						t.Fatalf("repository hooks changed: %s", text)
					}
					profileHooks := readFile(t, filepath.Join(f.Store.Home, "profiles", "codex", "hooks.json"))
					if strings.Count(profileHooks, "__hook start") != 1 {
						t.Fatalf("profile hooks=%s", profileHooks)
					}
					if flag := gitSpec(t, checkout, "ls-files", "-v", "--", ".codex/hooks.json"); !strings.HasPrefix(flag, "H ") {
						t.Fatal(flag)
					}
				} else {
					if !strings.Contains(text, "repo-start-"+version) || !strings.Contains(text, "repo-custom") || !strings.Contains(text, `"note": "repo"`) || strings.Count(text, "__hook start") != 1 {
						t.Fatalf("merged hooks=%s", text)
					}
					if flag := gitSpec(t, checkout, "ls-files", "-v", "--", ".codex/hooks.json"); !strings.HasPrefix(flag, "S ") {
						t.Fatal(flag)
					}
				}
				if status := gitSpec(t, checkout, "status", "--porcelain"); status != "" {
					t.Fatal(status)
				}
				gitSpec(t, checkout, "diff", "--cached", "--exit-code")
				if head := gitSpec(t, checkout, "rev-parse", "HEAD"); head != gitSpec(t, repo, "rev-parse", "HEAD") {
					t.Fatal("checkout failed to fast-forward", head)
				}
			}
			publish("one")
			agentsPass(t, f)
			check("one")
			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			wrapper := filepath.Join(t.TempDir(), "git")
			script := `#!/bin/sh
if [ "$3" = merge ] && [ "$2" = "$JAX_TEST_HOOK_CHECKOUT" ]; then
 flag=$("$JAX_TEST_REAL_GIT" -C "$2" ls-files -v -- .codex/hooks.json) || exit 93
 case "$flag" in 'H '*) ;; *) exit 94;; esac
 "$JAX_TEST_REAL_GIT" -C "$2" diff --quiet -- .codex/hooks.json || exit 95
fi
exec "$JAX_TEST_REAL_GIT" "$@"
`
			if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("JAX_TEST_REAL_GIT", realGit)
			t.Setenv("JAX_TEST_HOOK_CHECKOUT", filepath.Join(f.Store.Home, "homes", f.Store.Key, "worker-1", "repo"))
			t.Setenv("PATH", filepath.Dir(wrapper)+string(os.PathListSeparator)+os.Getenv("PATH"))
			publish("two")
			t.Setenv("JAX_LIVE_STATE", "exited")
			agentsPass(t, f)
			check("two")
			agentsPass(t, f)
			check("two")
			if calls(t, "spawn") != 3 {
				t.Fatal("spawn was blocked")
			}
			wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='side_effect'")
		})
	}
}
