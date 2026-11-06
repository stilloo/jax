package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/gh"
)

func TestFakeGH(t *testing.T) {
	bin := t.TempDir()
	if out, err := exec.Command("go", "build", "-o", filepath.Join(bin, "gh"), ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := t.TempDir()
	repo := t.TempDir()
	remote := t.TempDir()
	git := func(where string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", where}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git: %v %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(remote, "init", "--bare", "-q")
	git(repo, "init", "-q")
	git(repo, "remote", "add", "origin", remote)
	commit := func() {
		git(repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "change")
		git(repo, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
	}
	commit()
	t.Setenv("JAX_FAKE_GH", dir)
	t.Setenv("JAX_FAKE_GH_REMOTE", remote)
	if err := os.WriteFile(filepath.Join(dir, "prs.json"), []byte(`{"17":{"branch":"jax/T-1-c1","state":"OPEN","body":"before","checks":"SUCCESS","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	first, err := gh.View(context.Background(), filepath.Join(repo, ".git"), 17)
	if err != nil || first.HeadRefOID != git(repo, "rev-parse", "HEAD") || len(first.StatusCheckRollup) != 1 || first.StatusCheckRollup[0].Conclusion != "SUCCESS" || first.Mergeable != "MERGEABLE" {
		t.Fatalf("view=%+v %v", first, err)
	}
	commit()
	second, err := gh.View(context.Background(), filepath.Join(repo, ".git"), 17)
	if err != nil || first.HeadRefOID == second.HeadRefOID {
		t.Fatalf("head was not live: %+v %v", second, err)
	}
	if err := gh.Edit(context.Background(), filepath.Join(repo, ".git"), 17, "after\nbody"); err != nil {
		t.Fatal(err)
	}
	if err := gh.Status(context.Background(), filepath.Join(repo, ".git"), second.HeadRefOID, "success", "ready"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "prs.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]json.RawMessage
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	var pr struct{ Body string }
	json.Unmarshal(state["17"], &pr)
	var statuses []map[string]string
	json.Unmarshal(state["statuses"], &statuses)
	if pr.Body != "after\nbody" || len(statuses) != 1 || statuses[0]["state"] != "success" || statuses[0]["context"] != "jax/ready" || statuses[0]["endpoint"] != "repos/{owner}/{repo}/statuses/"+second.HeadRefOID {
		t.Fatalf("state=%s", data)
	}
	if _, err := gh.View(context.Background(), filepath.Join(repo, ".git"), 999); err == nil {
		t.Fatal("unknown PR accepted")
	}
}
