package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/contract"
	"github.com/stilloo/jax/internal/store"
)

func ensureTestOrigin(t *testing.T, f Factory) {
	t.Helper()
	if _, err := repoGit(context.Background(), f.Store.RepoPath, "remote", "get-url", "origin"); err == nil {
		return
	}
	origin := t.TempDir()
	gitSpec(t, origin, "init", "--bare", "-q")
	repo := filepath.Dir(f.Store.RepoPath)
	gitSpec(t, repo, "remote", "add", "origin", origin)
	gitSpec(t, repo, "push", "-qu", "origin", "HEAD")
	gitSpec(t, origin, "symbolic-ref", "HEAD", "refs/heads/"+gitSpec(t, repo, "symbolic-ref", "--short", "HEAD"))
}

func spawnRequests(t *testing.T) []contract.SpawnReq {
	t.Helper()
	var requests []contract.SpawnReq
	for _, line := range strings.Split(readFile(t, os.Getenv("JAX_LIVE_CALLS")), "\n") {
		if !strings.HasPrefix(line, "spawn ") {
			continue
		}
		var request contract.SpawnReq
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "spawn ")), &request); err != nil {
			t.Fatal(err)
		}
		requests = append(requests, request)
	}
	return requests
}

func TestAgentCheckoutSpawnAndRespawn(t *testing.T) {
	for _, state := range []string{"clean", "idea branch", "branch without commits", "dirty", "untracked", "local commits", "diverged", "detached", "existing clone"} {
		t.Run(state, func(t *testing.T) {
			f := liveRuntime(t, remoteFactory(t))
			home := filepath.Join(f.Store.Home, "homes", f.Store.Key, "worker-1")
			checkout := filepath.Join(home, "repo")
			repo := filepath.Dir(f.Store.RepoPath)
			if state == "dirty" {
				writeFile(t, filepath.Join(repo, "tracked"), []byte("before"))
				gitSpec(t, repo, "add", "tracked")
				commitSpec(t, repo)
				gitSpec(t, repo, "push", "origin", "HEAD")
			}
			if state == "existing clone" {
				writeFile(t, filepath.Join(home, "queue.md"), []byte("keep"))
				gitSpec(t, home, "clone", gitSpec(t, repo, "remote", "get-url", "origin"), checkout)
				gitSpec(t, checkout, "switch", "-c", "jax/idea-existing")
				gitSpec(t, checkout, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "agent work")
			}
			agentsPass(t, f)
			requests := spawnRequests(t)
			if len(requests) != 1 || requests[0].Cwd != checkout {
				t.Fatalf("spawn=%+v", requests)
			}
			if got := gitSpec(t, checkout, "remote", "get-url", "origin"); got != gitSpec(t, repo, "remote", "get-url", "origin") {
				t.Fatal(got)
			}
			if state == "existing clone" && readFile(t, filepath.Join(home, "queue.md")) != "keep" {
				t.Fatal("home changed")
			}
			if _, err := os.Stat(filepath.Join(checkout, ".codex", "hooks.json")); err != nil {
				t.Fatal(err)
			}
			if got := gitSpec(t, checkout, "status", "--porcelain"); got != "" {
				t.Fatalf("hook not ignored: %s", got)
			}
			if got := gitSpec(t, checkout, "check-ignore", ".codex/hooks.json"); got != ".codex/hooks.json" {
				t.Fatal(got)
			}
			// Path identity must win over an inherited agent environment.
			reopened, err := store.Open(checkout)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			actor, err := ResolveActor(context.Background(), reopened, checkout, "dispatcher", f.Config)
			if err != nil || actor.Name != "worker-1" || actor.Role != "worker" || reopened.Key != f.Store.Key {
				t.Fatalf("identity=%+v %v", actor, err)
			}
			switch state {
			case "idea branch":
				gitSpec(t, checkout, "switch", "-c", "jax/idea-new")
				gitSpec(t, checkout, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "agent work")
			case "branch without commits":
				gitSpec(t, checkout, "switch", "-c", "jax/idea-unstarted")
			case "dirty":
				writeFile(t, filepath.Join(checkout, "tracked"), []byte("dirty"))
			case "untracked":
				writeFile(t, filepath.Join(checkout, "notes"), []byte("keep"))
			case "local commits", "diverged":
				gitSpec(t, checkout, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "agent work")
			case "detached":
				gitSpec(t, checkout, "checkout", "--detach")
			}
			before := gitSpec(t, checkout, "rev-parse", "HEAD")
			if state == "diverged" {
				writeFile(t, filepath.Join(repo, "new"), []byte("new"))
				gitSpec(t, repo, "add", "new")
			}
			commitSpec(t, repo)
			gitSpec(t, repo, "push", "origin", "HEAD")
			tip := gitSpec(t, repo, "rev-parse", "HEAD")
			t.Setenv("JAX_LIVE_STATE", "exited")
			agentsPass(t, f)
			requests = spawnRequests(t)
			if len(requests) != 2 || requests[1].Cwd != checkout {
				t.Fatalf("respawn=%+v", requests)
			}
			want := before
			if state == "clean" {
				want = tip
			}
			if got := gitSpec(t, checkout, "rev-parse", "HEAD"); got != want {
				t.Fatalf("checkout=%s want=%s", got, want)
			}
			if got := gitSpec(t, checkout, "rev-parse", "origin/"+gitSpec(t, repo, "symbolic-ref", "--short", "HEAD")); got != tip {
				t.Fatalf("not fetched: %s want %s", got, tip)
			}
			if state == "dirty" && readFile(t, filepath.Join(checkout, "tracked")) != "dirty" {
				t.Fatal("dirty work lost")
			}
		})
	}
}

func TestCheckoutFailureBlocksSpawnAndRetries(t *testing.T) {
	for _, operation := range []string{"clone", "fetch"} {
		t.Run(operation, func(t *testing.T) {
			f := liveRuntime(t, remoteFactory(t))
			repo := filepath.Dir(f.Store.RepoPath)
			origin := gitSpec(t, repo, "remote", "get-url", "origin")
			checkout := filepath.Join(f.Store.Home, "homes", f.Store.Key, "worker-1", "repo")
			if operation == "fetch" {
				agentsPass(t, f)
				t.Setenv("JAX_LIVE_STATE", "exited")
			}
			target := repo
			if operation == "fetch" {
				target = checkout
			}
			gitSpec(t, target, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing.git"))
			before := calls(t, "spawn")
			warnings, err := f.passAgents(context.Background())
			if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0].Error(), "agent checkout worker-1") {
				t.Fatalf("warnings=%v error=%v", warnings, err)
			}
			if calls(t, "spawn") != before {
				t.Fatal("spawned without checkout")
			}
			wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='side_effect' AND detail='agent checkout worker-1' AND result LIKE 'failed:%'")
			gitSpec(t, target, "remote", "set-url", "origin", origin)
			agentsPass(t, f)
			if calls(t, "spawn") != before+1 {
				t.Fatal("checkout not retried")
			}
		})
	}
}

func TestCheckoutResolvesRelativeOrigin(t *testing.T) {
	f := liveRuntime(t, remoteFactory(t))
	repo := filepath.Dir(f.Store.RepoPath)
	origin := gitSpec(t, repo, "remote", "get-url", "origin")
	relative, err := filepath.Rel(repo, origin)
	if err != nil {
		t.Fatal(err)
	}
	gitSpec(t, repo, "remote", "set-url", "origin", relative)
	agentsPass(t, f)
	requests := spawnRequests(t)
	if len(requests) != 1 {
		t.Fatal(requests)
	}
	if got := gitSpec(t, requests[0].Cwd, "rev-parse", "HEAD"); got != gitSpec(t, repo, "rev-parse", "HEAD") {
		t.Fatal(got)
	}
}
