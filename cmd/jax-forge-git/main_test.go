package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/contract"
)

func gitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
func commitTest(t *testing.T, dir string) string {
	t.Helper()
	gitTest(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "change")
	return gitTest(t, dir, "rev-parse", "HEAD")
}
func landedTest(t *testing.T, req contract.ForgeLandedReq) contract.ForgeLandedResp {
	t.Helper()
	data, _ := json.Marshal(req)
	var out bytes.Buffer
	if err := run(context.Background(), []string{"landed"}, bytes.NewReader(data), &out); err != nil {
		t.Fatal(err)
	}
	var result contract.ForgeLandedResp
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}
func TestGitLanding(t *testing.T) {
	origin, repo := t.TempDir(), t.TempDir()
	gitTest(t, origin, "init", "--bare", "--initial-branch=main", "-q")
	gitTest(t, repo, "init", "--initial-branch=main", "-q")
	gitTest(t, repo, "remote", "add", "origin", origin)
	base := commitTest(t, repo)
	gitTest(t, repo, "push", "-q", "origin", "HEAD:refs/heads/main")
	req := contract.ForgeLandedReq{Repo: filepath.Join(repo, ".git"), Ref: "feature", Base: base}
	if got := landedTest(t, req); got.State != "open" || got.Detail != "not pushed" {
		t.Fatalf("not pushed=%+v", got)
	}
	gitTest(t, repo, "push", "-q", "origin", base+":refs/heads/feature")
	if got := landedTest(t, req); got.State != "open" || got.Head != base {
		t.Fatalf("implicit base tip is not new work=%+v", got)
	}
	gitTest(t, repo, "checkout", "-qb", "feature")
	head := commitTest(t, repo)
	gitTest(t, repo, "push", "-q", "origin", "HEAD:refs/heads/feature")
	req.Head = head
	if got := landedTest(t, req); got.State != "open" || got.Head != head {
		t.Fatalf("open=%+v", got)
	}
	gitTest(t, repo, "push", "-q", "origin", head+":refs/heads/main")
	if got := landedTest(t, req); got.State != "landed" || got.Head != head {
		t.Fatalf("landed=%+v", got)
	}
	gitTest(t, repo, "push", "-q", "origin", "--delete", "feature")
	if got := landedTest(t, req); got.State != "landed" || got.Head != head {
		t.Fatalf("deleted landed head=%+v", got)
	}
	req.Base = head
	if got := landedTest(t, req); got.State != "landed" {
		t.Fatalf("explicit base head landed=%+v", got)
	}
	gitTest(t, repo, "checkout", "-qb", "unmerged")
	unmerged := commitTest(t, repo)
	gitTest(t, repo, "push", "-q", "origin", "HEAD:refs/heads/unmerged")
	gitTest(t, origin, "update-ref", "-d", "refs/heads/unmerged")
	req.Ref, req.Head = "unmerged", unmerged
	if got := landedTest(t, req); got.State != "closed" {
		t.Fatalf("deleted unmerged=%+v", got)
	}
	req.Head = "missing-object"
	if got := landedTest(t, req); got.State != "unknown" || got.Detail == "" {
		t.Fatalf("uninterpretable head=%+v", got)
	}
}
func TestGitRequestedHeadAncestry(t *testing.T) {
	origin, repo := t.TempDir(), t.TempDir()
	gitTest(t, origin, "init", "--bare", "--initial-branch=trunk", "-q")
	gitTest(t, repo, "init", "-q")
	gitTest(t, repo, "remote", "add", "origin", origin)
	base := commitTest(t, repo)
	gitTest(t, repo, "push", "-q", "origin", "HEAD:refs/heads/trunk")
	gitTest(t, repo, "fetch", "-q", "origin")
	gitTest(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/trunk")
	old := commitTest(t, repo)
	gitTest(t, repo, "push", "-q", "origin", old+":refs/heads/feature")
	tip := commitTest(t, repo)
	gitTest(t, repo, "push", "-q", "origin", tip+":refs/heads/feature", tip+":refs/heads/trunk")
	req := contract.ForgeLandedReq{Repo: filepath.Join(repo, ".git"), Ref: "feature", Head: old, Base: base}
	if got := landedTest(t, req); got.State != "landed" || got.Head != old {
		t.Fatalf("landed requested head=%+v want %s", got, old)
	}
	gitTest(t, repo, "checkout", "-q", "--detach", base)
	gitTest(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "unrelated work")
	unrelated := gitTest(t, repo, "rev-parse", "HEAD")
	req.Head = unrelated
	if got := landedTest(t, req); got.State != "open" || got.Head != tip {
		t.Fatalf("unrelated requested head=%+v", got)
	}
	req.Head = ""
	if got := landedTest(t, req); got.State != "landed" || got.Head != tip {
		t.Fatalf("no head uses tip=%+v", got)
	}
}
func TestGitProtocol(t *testing.T) {
	for _, op := range []string{"checks", "verdict", "capabilities"} {
		req := contract.ForgeVerdictReq{Repo: t.TempDir(), Ref: "feature", Head: "head", Ticket: "T-1", SpecVersion: 1, Result: "pass"}
		data, _ := json.Marshal(req)
		var out bytes.Buffer
		if err := run(context.Background(), []string{op}, bytes.NewReader(data), &out); err != nil {
			t.Fatal(err)
		}
		var obj map[string]any
		if err := json.Unmarshal(out.Bytes(), &obj); err != nil {
			t.Fatal(err)
		}
		if op == "checks" && (obj["state"] != "green" || obj["detail"] != "no checks") {
			t.Fatalf("checks=%s", &out)
		}
		if op == "verdict" && len(obj) != 0 {
			t.Fatalf("verdict=%s", &out)
		}
	}
	for _, text := range []string{"bad", "{}", `{"repo":"relative","ref":"feature"}`} {
		if err := run(context.Background(), []string{"landed"}, strings.NewReader(text), &bytes.Buffer{}); err == nil {
			t.Fatalf("malformed accepted: %s", text)
		}
	}
	req := contract.ForgeLandedReq{Repo: t.TempDir(), Ref: "feature"}
	if got := landedTest(t, req); got.State != "unknown" || got.Detail == "" {
		t.Fatalf("fetch failure=%+v", got)
	}
}

func TestVerdictValidation(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "jax-forge-git")
	if raw, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, raw)
	}
	for _, field := range []string{"result", "head", "ref", "ticket", "spec_version", "repo"} {
		t.Run(field, func(t *testing.T) {
			req := contract.ForgeVerdictReq{Repo: t.TempDir(), Ref: "feature", Head: "abc", Ticket: "T-1", SpecVersion: 1, Result: "pass"}
			switch field {
			case "result":
				req.Result = "invalid"
			case "head":
				req.Head = ""
			case "ref":
				req.Ref = ""
			case "ticket":
				req.Ticket = ""
			case "spec_version":
				req.SpecVersion = 0
			case "repo":
				req.Repo = "relative"
			}
			data, _ := json.Marshal(req)
			cmd := exec.Command(bin, "verdict")
			cmd.Stdin = bytes.NewReader(data)
			raw, err := cmd.Output()
			var response contract.ErrorResp
			if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 1 || json.Unmarshal(raw, &response) != nil || response.Error.Code != "forge" {
				t.Fatalf("exit=%v body=%s", err, raw)
			}
			expected := "verdict requires head"
			if field == "ref" {
				expected = "ref is required"
			}
			if field == "repo" {
				expected = "repo must be absolute"
			}
			if !strings.Contains(response.Error.Message, expected) {
				t.Fatalf("wrong validation error: %s", raw)
			}
		})
	}
}

func mergeTest(t *testing.T, req contract.ForgeMergeReq) contract.ForgeMergeResp {
	t.Helper()
	data, _ := json.Marshal(req)
	var out bytes.Buffer
	if err := run(context.Background(), []string{"merge"}, bytes.NewReader(data), &out); err != nil {
		t.Fatal(err)
	}
	var result contract.ForgeMergeResp
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

// TestGitMerge fast-forwards main to a reviewed head and refuses a moved
// ref or a moved main, leaving main untouched.
func TestGitMerge(t *testing.T) {
	origin, repo := t.TempDir(), t.TempDir()
	gitTest(t, origin, "init", "--bare", "--initial-branch=main", "-q")
	gitTest(t, repo, "init", "--initial-branch=main", "-q")
	gitTest(t, repo, "remote", "add", "origin", origin)
	base := commitTest(t, repo)
	gitTest(t, repo, "push", "-q", "origin", "HEAD:refs/heads/main")
	gitTest(t, repo, "checkout", "-qb", "feature")
	reviewed := commitTest(t, repo)
	gitTest(t, repo, "push", "-q", "origin", "HEAD:refs/heads/feature")
	gitDir := filepath.Join(repo, ".git")
	mainAt := func() string { return gitTest(t, origin, "rev-parse", "refs/heads/main") }

	gitTest(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "unreviewed follow-up")
	gitTest(t, repo, "push", "-q", "origin", "HEAD:refs/heads/feature")
	if got := mergeTest(t, contract.ForgeMergeReq{Repo: gitDir, Ref: "feature", Head: reviewed}); got.State != "refused" || mainAt() != base {
		t.Fatalf("moved ref=%+v main=%s", got, mainAt())
	}
	gitTest(t, repo, "push", "-q", "--force", "origin", reviewed+":refs/heads/feature")

	gitTest(t, repo, "checkout", "-q", "--detach", base)
	gitTest(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "other work on main")
	other := gitTest(t, repo, "rev-parse", "HEAD")
	gitTest(t, repo, "push", "-q", "origin", other+":refs/heads/main")
	if got := mergeTest(t, contract.ForgeMergeReq{Repo: gitDir, Ref: "feature", Head: reviewed}); got.State != "refused" || !strings.Contains(got.Detail, "fast-forward") || mainAt() != other {
		t.Fatalf("moved main=%+v main=%s", got, mainAt())
	}
	gitTest(t, repo, "push", "-q", "--force", "origin", base+":refs/heads/main")

	// The clone still caches main as origin's default and pushes to a decoy,
	// while the remote's default branch is now trunk.
	gitTest(t, repo, "fetch", "-q", "origin")
	gitTest(t, repo, "remote", "set-head", "origin", "main")
	gitTest(t, repo, "push", "-q", "origin", base+":refs/heads/trunk")
	gitTest(t, origin, "symbolic-ref", "HEAD", "refs/heads/trunk")
	decoy := t.TempDir()
	gitTest(t, decoy, "init", "--bare", "-q")
	gitTest(t, repo, "config", "remote.origin.pushurl", decoy)
	if got := mergeTest(t, contract.ForgeMergeReq{Repo: gitDir, Ref: "feature", Head: reviewed}); got.State != "merged" || mainAt() != base {
		t.Fatalf("merge=%+v main=%s want %s", got, mainAt(), base)
	}
	if got := gitTest(t, origin, "rev-parse", "refs/heads/trunk"); got != reviewed {
		t.Fatalf("trunk=%s want %s", got, reviewed)
	}
	if got := gitTest(t, decoy, "for-each-ref"); got != "" {
		t.Fatalf("merge pushed to pushurl: %s", got)
	}
}
