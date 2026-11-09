package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
	base := git(repo, "rev-parse", "HEAD")
	target := git(remote, "symbolic-ref", "HEAD")
	git(repo, "push", "-q", "origin", base+":"+target)
	t.Setenv("JAX_FAKE_GH", dir)
	t.Setenv("JAX_FAKE_GH_REMOTE", remote)
	if err := os.WriteFile(filepath.Join(dir, "prs.json"), []byte(`{"17":{"branch":"jax/T-1-c1","state":"OPEN","body":"before","checks":"SUCCESS","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	type pull struct {
		HeadRefOID        string `json:"headRefOid"`
		Mergeable         string
		StatusCheckRollup []struct{ Conclusion string }
	}
	call := func(resp any, args ...string) error {
		raw, err := exec.Command("gh", args...).CombinedOutput()
		if err == nil && resp != nil {
			err = json.Unmarshal(raw, resp)
		}
		return err
	}
	var first pull
	err := call(&first, "pr", "view", "17", "--json", "state,headRefOid,statusCheckRollup,mergeable", "-R", "fixture/repo")
	if err != nil || first.HeadRefOID != git(repo, "rev-parse", "HEAD") || len(first.StatusCheckRollup) != 1 || first.StatusCheckRollup[0].Conclusion != "SUCCESS" || first.Mergeable != "MERGEABLE" {
		t.Fatalf("view=%+v %v", first, err)
	}
	commit()
	var second pull
	err = call(&second, "pr", "view", "17", "--json", "headRefOid", "-R", "fixture/repo")
	if err != nil || first.HeadRefOID == second.HeadRefOID {
		t.Fatalf("head was not live: %+v %v", second, err)
	}
	if err := call(nil, "pr", "edit", "17", "--body", "after\nbody", "-R", "fixture/repo"); err != nil {
		t.Fatal(err)
	}
	if err := call(nil, "api", "-X", "POST", "repos/fixture/repo/statuses/"+second.HeadRefOID, "-f", "state=success", "-f", "context=jax/ready", "-f", "description=ready"); err != nil {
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
	if pr.Body != "after\nbody" || len(statuses) != 1 || statuses[0]["state"] != "success" || statuses[0]["context"] != "jax/ready" || statuses[0]["endpoint"] != "repos/fixture/repo/statuses/"+second.HeadRefOID {
		t.Fatalf("state=%s", data)
	}
	if err := call(&second, "pr", "view", "999", "--json", "headRefOid", "-R", "fixture/repo"); err == nil {
		t.Fatal("unknown PR accepted")
	}
	if err := call(nil, "pr", "merge", "17", "--squash", "-R", "fixture/repo"); err != nil {
		t.Fatal(err)
	}
	var merged struct {
		State, HeadRefOID string
		MergeCommit       struct{ OID string }
	}
	if err := call(&merged, "pr", "view", "17", "--json", "state,headRefOid,mergeCommit", "-R", "fixture/repo"); err != nil || merged.State != "MERGED" || merged.HeadRefOID != second.HeadRefOID || merged.MergeCommit.OID == second.HeadRefOID || merged.MergeCommit.OID != git(remote, "rev-parse", target) {
		t.Fatalf("squash=%+v err=%v", merged, err)
	}
	var comparison struct{ Status string }
	if err := call(&comparison, "api", "repos/fixture/repo/compare/"+second.HeadRefOID+"..."+merged.MergeCommit.OID); err != nil || comparison.Status != "diverged" {
		t.Fatalf("squash ancestry=%+v err=%v", comparison, err)
	}
	commit()
	if err := call(&merged, "pr", "view", "17", "--json", "headRefOid,mergeCommit", "-R", "fixture/repo"); err != nil || merged.HeadRefOID != second.HeadRefOID {
		t.Fatalf("merged head changed after a branch push: %+v err=%v", merged, err)
	}
	if err := call(nil, "pr", "create", "--head", "jax/T-1-c1", "-R", "fixture/repo"); err != nil {
		t.Fatal(err)
	}
	if err := call(nil, "pr", "merge", "18", "--merge", "-R", "fixture/repo"); err != nil {
		t.Fatal(err)
	}
	if err := call(&merged, "pr", "view", "18", "--json", "state,headRefOid,mergeCommit", "-R", "fixture/repo"); err != nil || merged.State != "MERGED" || merged.MergeCommit.OID != merged.HeadRefOID || merged.HeadRefOID != git(repo, "rev-parse", "HEAD") {
		t.Fatalf("ordinary merge=%+v err=%v", merged, err)
	}
}
