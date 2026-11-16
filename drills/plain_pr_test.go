package drills

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestImportedSpecWithoutIdeaBranch(t *testing.T) {
	h := newHarness(t)
	h.addTickets()
	h.want("2", "SELECT count(*) FROM ticket")
	if got := h.git(h.repo, "for-each-ref", "--format=%(refname)", "refs/heads/jax/idea-"); got != "" {
		t.Fatal(got)
	}
	if got := h.git(h.repo, "ls-remote", "origin", "refs/heads/jax/idea-*"); got != "" {
		t.Fatal(got)
	}
}

func TestPlainPullRequest(t *testing.T) {
	h := newHarness(t)
	fail := h.write(filepath.Join(h.root, "fail-setup"), "fail")
	setup := filepath.Join(h.home, "bin", "prepare")
	if err := os.MkdirAll(filepath.Dir(setup), 0700); err != nil {
		t.Fatal(err)
	}
	h.write(setup, fmt.Sprintf("#!/bin/sh\nif [ -e %q ]; then echo 'setup needs repair'; exit 1; fi\npwd > .git-prepared\n", fail))
	if err := os.Chmod(setup, 0700); err != nil {
		t.Fatal(err)
	}
	h.editConfig(func(config string) string {
		return "branch='sachin/{ticket}'\npublish_ready=false\nworktree_setup=['prepare']\n" + config
	})
	spec := h.write(filepath.Join(h.root, "approved.md"), "[S-1] Write the requested file.\n")
	tickets := h.write(filepath.Join(h.root, "approved.toml"), "[[ticket]]\nid='T-1'\nbody='Write change.txt'\nowns=['S-1']\n")
	h.run(h.repo, 0, "spec", "freeze", spec, "--tickets", tickets)
	h.want("1", "SELECT count(*) FROM ticket")
	h.want("2", "SELECT max(version) FROM spec")
	h.scenario(`[[agent.worker-1.step]]
on='T-1 assigned'
cd='{worktree T-1 1}'
run=[['sh','-c','test -f .git-prepared'],['jax','whoami'],['jax','req','start','T-1','--claim','1']]
`)
	h.run(h.repo, 0, "up")
	h.expectedSideEffects = "2"
	h.pass()
	h.want("assigned", "SELECT status FROM ticket WHERE id='T-1'")
	h.want("1", "SELECT count(*) FROM item WHERE kind='worktree_setup' AND state='open'")
	h.want("1", "SELECT count(*) FROM outbox WHERE needs_worktree='T-1/c1' AND delivered_at IS NULL AND attempts=0")
	for i := 0; i < 2; i++ {
		if _, err := os.Stat(h.worktree("T-1", 1)); !os.IsNotExist(err) {
			t.Fatalf("failed setup left worktree: %v", err)
		}
		if got := h.git(h.repo, "branch", "--list", "sachin/T-1"); got != "" {
			t.Fatal("failed setup left branch", got)
		}
		if i == 0 {
			h.pass()
		}
	}
	n := h.digest()
	if len(n.Items) != 1 || n.Items[0].Kind != "worktree_setup" || !strings.Contains(n.Items[0].Body, "prepare") || !strings.Contains(n.Items[0].Body, "setup needs repair") {
		t.Fatalf("items=%+v", n.Items)
	}
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	h.pass()
	owner := h.worktree("T-1", 1)
	h.want("in_progress", "SELECT status FROM ticket WHERE id='T-1'")
	h.want("0", "SELECT count(*) FROM item WHERE kind='worktree_setup' AND state='open'")
	h.ran("worker-1", owner, "sh", "-c", "test -f .git-prepared")
	if out := h.run(owner, 0, "whoami"); !strings.Contains(out, "branch=sachin/T-1 ") {
		t.Fatal(out)
	}
	if out := h.run(h.repo, 4, "send", "architect", "Hello"); !strings.Contains(out, "architect") {
		t.Fatal(out)
	}
	if got := h.git(owner, "branch", "--show-current"); got != "sachin/T-1" {
		t.Fatal(got)
	}
	actual, err := filepath.EvalSymlinks(owner)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := os.ReadFile(filepath.Join(owner, ".git-prepared"))
	if err != nil || strings.TrimSpace(string(prepared)) != actual {
		t.Fatalf("setup cwd=%s %v", prepared, err)
	}
	if err := os.Remove(filepath.Join(owner, ".git-prepared")); err != nil {
		t.Fatal(err)
	}
	h.write(filepath.Join(owner, "change.txt"), "Requested change\n")
	h.git(owner, "add", "change.txt")
	head := h.commit(owner, "Implement requested change")
	h.git(owner, "push", "-q", "origin", "HEAD")
	h.exec(owner, false, 0, filepath.Join(h.bin, "gh"), "pr", "create", "--head", "sachin/T-1", "--title", "Implement requested change", "--body", "Requested behavior and validation.", "-R", "fixture/repo")
	state := h.prState()
	if len(state) != 1 {
		t.Fatalf("PRs=%s", state)
	}
	var before map[string]any
	if err := json.Unmarshal(state["1"], &before); err != nil {
		t.Fatal(err)
	}
	// Editing the pattern cannot move a live claim's push watch or cleanup.
	h.editConfig(func(config string) string { return strings.Replace(config, "sachin/{ticket}", "other/{ticket}", 1) })
	h.pass()
	h.want(head, "SELECT last_push_sha FROM assignment WHERE ticket='T-1'")
	h.run(owner, 0, "req", "done", "T-1", "--claim", "1", "--sha", head, "--ref", "1")
	if got := h.review(1, 2, head, "", 0); got != "accepted" {
		t.Fatal(got)
	}
	h.ready(1, head)
	state = h.prState()
	if _, ok := state["statuses"]; ok {
		t.Fatal("published a status")
	}
	var after map[string]any
	if err := json.Unmarshal(state["1"], &after); err != nil {
		t.Fatal(err)
	}
	if after["body"] != before["body"] {
		t.Fatal("changed PR body", after["body"])
	}
	calls, err := os.ReadFile(filepath.Join(h.github, "calls.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(calls), `"edit"`) || strings.Contains(string(calls), `"POST"`) {
		t.Fatal("published forge verdict", string(calls))
	}
	if refs := h.git(h.repo, "ls-remote", "--heads", "origin"); strings.Contains(refs, "refs/heads/jax/") || strings.Count(refs, "refs/heads/sachin/") != 1 {
		t.Fatal(refs)
	}
	if refs := h.git(h.repo, "for-each-ref", "--format=%(refname)", "refs/heads/jax/"); refs != "" {
		t.Fatal(refs)
	}
	if files := h.git(owner, "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD"); files != "change.txt" {
		t.Fatal(files)
	}
	if author := h.git(owner, "show", "-s", "--format=%an <%ae>", "HEAD"); author != "Drill <drill@example.invalid>" {
		t.Fatal(author)
	}
	h.exec(h.repo, false, 0, filepath.Join(h.bin, "gh"), "pr", "merge", "1", "-R", "fixture/repo")
	h.pass()
	h.want("merged", "SELECT status FROM ticket WHERE id='T-1'")
	if _, err := os.Stat(owner); !os.IsNotExist(err) {
		t.Fatalf("merged worktree retained: %v", err)
	}
	h.want("0", "SELECT count(*) FROM log WHERE kind='violation'")
}
