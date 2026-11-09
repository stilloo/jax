package core

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stilloo/jax/contract"
)

func TestGitHubSquashMergeGate(t *testing.T) {
	bin := readyBinary(t)
	for _, kind := range []string{"merged-head", "unrelated-gate"} {
		t.Run(kind, func(t *testing.T) {
			f, _, _ := readyFixture(t, bin)
			repo := filepath.Dir(f.Store.RepoPath)
			base := gitSpec(t, repo, "rev-parse", "HEAD")
			gated := mergeCommit(t, repo, "commit", "--allow-empty", "-qm", "reviewed PR work")
			gitSpec(t, repo, "push", "-q", "origin", gated+":refs/heads/jax/T-1-c1")
			request(t, f, "done", RequestArgs{Claim: 1, Ref: "17", SHA: gated}, 0)
			runReady(t, f, 0)
			if kind == "unrelated-gate" {
				gitSpec(t, repo, "checkout", "-q", "--detach", base)
				mergeCommit(t, repo, "commit", "--allow-empty", "-qm", "unreviewed replacement")
				gitSpec(t, repo, "push", "-q", "--force", "origin", "HEAD:refs/heads/jax/T-1-c1")
			}
			if raw, err := exec.Command(bin, "pr", "merge", "17", "--squash", "--delete-branch", "-R", "fixture/repo").CombinedOutput(); err != nil {
				t.Fatalf("squash merge: %v %s", err, raw)
			}
			gitSpec(t, repo, "fetch", "-q", "origin")
			if raw, err := exec.Command("git", "-C", repo, "merge-base", "--is-ancestor", gated, "origin/main").CombinedOutput(); err == nil {
				t.Fatalf("fixture preserved the gated head's ancestry: %s", raw)
			} else if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
				t.Fatalf("ancestry check: %v %s", err, raw)
			}
			for _, backend := range []string{"github", "git"} {
				f.Config.Forge = backend
				ref := "17"
				if backend == "git" {
					ref = "jax/T-1-c1"
				}
				var got contract.ForgeLandedResp
				if err := f.forge(context.Background(), "landed", contract.ForgeLandedReq{Repo: f.Store.RepoPath, Ref: ref, Head: gated, Base: base}, &got); err != nil {
					t.Fatal(err)
				}
				want := "open"
				if backend == "git" {
					want = "closed"
				} else if kind == "merged-head" {
					want = "landed"
				}
				if got.State != want {
					t.Errorf("%s %s: %+v want %s", kind, backend, got, want)
				}
			}
			f.Config.Forge = "github"
			for n := 0; n < 2; n++ {
				if err := f.passMerges(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			wantViolations := "0"
			if kind == "unrelated-gate" {
				wantViolations = "1"
			}
			wantState(t, f, "merged", "SELECT status FROM ticket WHERE id='T-1'")
			wantState(t, f, gated, "SELECT head FROM assignment WHERE ticket='T-1'")
			wantState(t, f, gated, "SELECT done_head_sha FROM ticket WHERE id='T-1'")
			wantState(t, f, wantViolations, "SELECT count(*) FROM log WHERE result='merged_ungated'")
			wantState(t, f, wantViolations, "SELECT count(*) FROM item WHERE kind='merged_ungated'")
		})
	}
}
