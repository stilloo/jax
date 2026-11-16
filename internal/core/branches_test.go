package core

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func TestBranchConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("JAX_HOME", home)
	for _, tc := range []struct{ pattern, first, second string }{
		{"", "jax/T-1-c1", "jax/T-1-c2"},
		{"sachin/{ticket}", "sachin/T-1", "sachin/T-1-c2"},
		{"task/{ticket}/{claim}", "task/T-1/1", "task/T-1/2"},
	} {
		writeFile(t, filepath.Join(home, "config.toml"), []byte("branch='"+tc.pattern+"'\npublish_ready=false\nworktree_setup=['prepare','a b']\n"))
		c, err := LoadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if resolveBranch(c.Branch, "T-1", 1) != tc.first || resolveBranch(c.Branch, "T-1", 2) != tc.second || c.publishesReady() || strings.Join(c.WorktreeSetup, "|") != "prepare|a b" {
			t.Fatalf("config=%+v", c)
		}
	}
	for _, pattern := range []string{"task", "{claim}", "{ticket}..bad", "/{ticket}", "{ticket}.lock", "{ticket}/.hidden", "{ticket}/{other}", "{ticket} ", "-{ticket}", "{ticket}@{bad}"} {
		writeFile(t, filepath.Join(home, "config.toml"), []byte("branch='"+pattern+"'\n"))
		if _, err := LoadConfig(); err == nil {
			t.Errorf("accepted %q", pattern)
		}
	}
	for _, text := range []string{"", "publish_ready=true\n"} {
		writeFile(t, filepath.Join(home, "config.toml"), []byte(text))
		c, err := LoadConfig()
		if err != nil || !c.publishesReady() || len(c.WorktreeSetup) != 0 {
			t.Fatalf("defaults=%+v %v", c, err)
		}
	}
	writeFile(t, filepath.Join(home, "config.toml"), []byte("worktree_setup=['']"))
	if _, err := LoadConfig(); err == nil {
		t.Fatal("accepted empty setup command")
	}
}

func TestRecordedBranchSurvivesConfigChange(t *testing.T) {
	f := remoteFactory(t)
	f.Config.Branch = "sachin/{ticket}"
	assignTicket(t, f, "T-1", "worker-1")
	e := store.Effect{Kind: "worktree", Ticket: "T-1", Claim: 1}
	if err := f.createWorktree(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	path := f.Worktree("T-1", 1)
	if got := gitSpec(t, path, "branch", "--show-current"); got != "sachin/T-1" {
		t.Fatal(got)
	}
	f.Config.Branch = "changed/{ticket}"
	request(t, f, "start", RequestArgs{Claim: 1}, 0)
	head := gitSpec(t, path, "rev-parse", "HEAD")
	gitSpec(t, path, "push", "-q", "origin", "HEAD")
	if err := f.passPushes(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, head, "SELECT last_push_sha FROM assignment WHERE ticket='T-1' AND claim=1")
	base, err := f.PrepareAssign(context.Background(), "T-1")
	if err != nil || base.SHA != head {
		t.Fatalf("base=%+v %v", base, err)
	}
	var out bytes.Buffer
	if err := f.Read(context.Background(), Actor{"worker-1", "worker"}, "whoami", "", false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "branch=sachin/T-1 ") {
		t.Fatal(out.String())
	}
	// Recreating a missing tree must keep its saved branch.
	gitSpec(t, filepath.Dir(f.Store.RepoPath), "worktree", "remove", path)
	if err := f.createWorktree(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if got := gitSpec(t, path, "branch", "--show-current"); got != "sachin/T-1" {
		t.Fatal(got)
	}
	assignTicket(t, f, "T-1", "worker-2")
	if err := f.createWorktree(context.Background(), store.Effect{Ticket: "T-1", Claim: 2}); err != nil {
		t.Fatal(err)
	}
	if got := gitSpec(t, f.Worktree("T-1", 2), "branch", "--show-current"); got != "changed/T-1-c2" {
		t.Fatal(got)
	}
}

func TestUnrecordedBranchKeepsOriginalName(t *testing.T) {
	f := remoteFactory(t)
	assignTicket(t, f, "T-1", "worker-1")
	if _, err := f.Store.DB.Exec("DELETE FROM kv WHERE key LIKE 'branch:%'"); err != nil {
		t.Fatal(err)
	}
	f.Config.Branch = "changed/{ticket}"
	name, err := f.TicketBranch(f.Store.DB, "T-1", 1)
	if err != nil || name != "jax/T-1-c1" {
		t.Fatalf("%s %v", name, err)
	}
	if err := f.createWorktree(context.Background(), store.Effect{Ticket: "T-1", Claim: 1}); err != nil {
		t.Fatal(err)
	}
	if got := gitSpec(t, f.Worktree("T-1", 1), "branch", "--show-current"); got != name {
		t.Fatal(got)
	}
	if _, err := os.Stat(f.Worktree("T-1", 1)); err != nil {
		t.Fatal(err)
	}
}
