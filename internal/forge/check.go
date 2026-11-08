package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/stilloo/jax/contract"
)

var checkRepo = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)

func SafeCheckRepo(repo string) bool {
	_, name, _ := strings.Cut(repo, "/")
	return checkRepo.MatchString(repo) && strings.Contains(name, "jax-forge-check")
}

// Check exercises the forge using a dedicated repository.
func Check(ctx context.Context, name, repository string, env map[string]string, out io.Writer) (err error) {
	defer func() {
		if err != nil {
			fmt.Fprintln(out, "FAIL", strings.Join(strings.Fields(err.Error()), " "))
		}
	}()
	if name != "git" && name != "github" {
		return fmt.Errorf("unknown forge: %s", name)
	}
	if name == "github" && !SafeCheckRepo(repository) {
		return fmt.Errorf("github check requires --repo owner/name containing jax-forge-check")
	}
	if name == "github" {
		defer fmt.Fprintf(out, "Cleanup: gh repo delete %s --yes\n", repository)
	}
	scratch, err := os.MkdirTemp("", "jax-forge-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	command := func(dir, binary string, args ...string) (string, error) {
		callCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(callCtx, binary, args...)
		cmd.Dir = dir
		cmd.WaitDelay = time.Second
		cmd.Env = os.Environ()
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		raw, err := cmd.CombinedOutput()
		if callCtx.Err() != nil {
			return "", callCtx.Err()
		}
		if err != nil {
			return "", fmt.Errorf("%s %s: %w: %s", binary, args[0], err, raw)
		}
		return strings.TrimSpace(string(raw)), nil
	}
	clone := filepath.Join(scratch, "clone")
	gh := func(args ...string) (string, error) {
		dir := scratch
		if args[0] == "pr" {
			dir = clone
			args = append(args, "-R", repository)
		}
		return command(dir, "gh", args...)
	}
	if name == "github" {
		if _, err = gh("repo", "clone", repository, clone); err != nil {
			if _, err = gh("repo", "create", repository, "--private"); err != nil {
				return err
			}
			if _, err = gh("repo", "clone", repository, clone); err != nil {
				return err
			}
		}
	} else {
		origin := filepath.Join(scratch, "origin.git")
		if _, err = command(scratch, "git", "init", "--bare", "--initial-branch=main", "-q", origin); err != nil {
			return err
		}
		if _, err = command(scratch, "git", "clone", "-q", origin, clone); err != nil {
			return err
		}
	}
	git := func(args ...string) (string, error) { return command(clone, "git", args...) }
	commit := func() error {
		_, err := git("-c", "user.name=jax forge check", "-c", "user.email=jax@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "Check forge contract")
		return err
	}
	if _, err = git("rev-parse", "--verify", "HEAD"); err != nil {
		if _, err = git("symbolic-ref", "HEAD", "refs/heads/main"); err != nil {
			return err
		}
		if err = commit(); err != nil {
			return err
		}
		if _, err = git("push", "-qu", "origin", "HEAD:refs/heads/main"); err != nil {
			return err
		}
	}
	if _, err = git("fetch", "-q", "--prune", "origin"); err != nil {
		return err
	}
	if _, err = git("remote", "set-head", "origin", "-a"); err != nil {
		return err
	}
	target, err := git("symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err != nil {
		return err
	}
	defaultBranch := strings.TrimPrefix(target, "origin/")
	repo, err := git("rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	prefix := fmt.Sprintf("jax-check-%d", time.Now().UnixNano())
	var branches, prs []string
	defer func() {
		for _, ref := range prs {
			gh("pr", "close", ref, "--delete-branch")
		}
		for _, branch := range branches {
			git("push", "-q", "origin", ":refs/heads/"+branch)
		}
	}()
	assert := func(ok bool, label string) error {
		if !ok {
			return fmt.Errorf("%s", label)
		}
		fmt.Fprintln(out, "PASS", label)
		return nil
	}
	create := func(branch string) (ref, head, base string, err error) {
		base, err = git("rev-parse", target)
		if err != nil {
			return
		}
		_, err = git("checkout", "-qb", branch, target)
		if err != nil {
			return
		}
		branches = append(branches, branch)
		if err = os.WriteFile(filepath.Join(clone, "jax-forge-check.txt"), []byte(branch+"\n"), 0600); err != nil {
			return
		}
		if _, err = git("add", "--", "jax-forge-check.txt"); err != nil {
			return
		}
		err = commit()
		if err != nil {
			return
		}
		head, err = git("rev-parse", "HEAD")
		if err != nil {
			return
		}
		_, err = git("push", "-qu", "origin", "HEAD:refs/heads/"+branch)
		if err != nil {
			return
		}
		ref = branch
		if name == "github" {
			var link string
			link, err = gh("pr", "create", "--fill", "--head", branch, "--base", defaultBranch)
			if err == nil {
				ref = link[strings.LastIndex(link, "/")+1:]
				prs = append(prs, ref)
			}
		}
		return
	}
	ref, head, base, err := create(prefix)
	if err != nil {
		return err
	}
	landedReq := contract.ForgeLandedReq{Repo: repo, Ref: ref, Head: head, Base: base}
	var landed contract.ForgeLandedResp
	Call(ctx, name, env, "landed", landedReq, &landed)
	if err = assert(landed.State == "open" && landed.Head == head, "open head"); err != nil {
		return err
	}
	var checks contract.ForgeChecksResp
	Call(ctx, name, env, "checks", contract.ForgeChecksReq{Repo: repo, Ref: ref, Head: head}, &checks)
	if err = assert(slices.Contains([]string{"green", "red", "pending", "unknown"}, checks.State), "checks state"); err != nil {
		return err
	}
	for n := 0; n < 2; n++ {
		if err = Call(ctx, name, env, "verdict", contract.ForgeVerdictReq{Repo: repo, Ref: ref, Head: head, Ticket: "forge-check", SpecVersion: 1, Result: "pass", Text: "all checks pass"}, &struct{}{}); err != nil {
			return err
		}
	}
	if name == "github" {
		body, e := gh("pr", "view", ref, "--json", "body")
		if e != nil {
			return e
		}
		var p struct{ Body string }
		if err = json.Unmarshal([]byte(body), &p); err != nil {
			return err
		}
		count := 0
		for _, line := range strings.Split(strings.ReplaceAll(p.Body, "\r\n", "\n"), "\n") {
			if line == "Produced by jax, ticket forge-check, spec v1" {
				count++
			}
		}
		if count != 1 {
			return fmt.Errorf("verdict provenance count = %d", count)
		}
	}
	fmt.Fprintln(out, "PASS verdict idempotent")
	if name == "github" {
		_, err = gh("pr", "merge", ref, "--squash", "--delete-branch")
	} else {
		if _, err = git("checkout", "-B", defaultBranch, target); err == nil {
			if _, err = git("merge", "--ff-only", head); err == nil {
				_, err = git("push", "-q", "origin", "HEAD:refs/heads/"+defaultBranch)
			}
		}
	}
	if err != nil {
		return err
	}
	Call(ctx, name, env, "landed", landedReq, &landed)
	if err = assert(landed.State == "landed", "landed"); err != nil {
		return err
	}
	if _, err = git("fetch", "-q", "origin"); err != nil {
		return err
	}
	ref, head, base, err = create(prefix + "-closed")
	if err != nil {
		return err
	}
	if name == "github" {
		_, err = gh("pr", "close", ref, "--delete-branch")
	} else {
		_, err = git("push", "-q", "origin", ":refs/heads/"+ref)
	}
	if err != nil {
		return err
	}
	Call(ctx, name, env, "landed", contract.ForgeLandedReq{Repo: repo, Ref: ref, Head: head, Base: base}, &landed)
	return assert(landed.State == "closed", "closed")
}
