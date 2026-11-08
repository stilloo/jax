package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/stilloo/jax/contract"
)

// Check exercises the forge in a disposable clone against the target's origin.
func Check(ctx context.Context, name, cloneDir string, env map[string]string, out io.Writer) (err error) {
	defer func() {
		if err != nil {
			fmt.Fprintln(out, "FAIL", strings.Join(strings.Fields(err.Error()), " "))
		}
	}()
	if name != "git" && name != "github" {
		return fmt.Errorf("unknown forge: %s", name)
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
	cloneDir, err = filepath.Abs(cloneDir)
	if err != nil {
		return err
	}
	origin, err := command(cloneDir, "git", "remote", "get-url", "origin")
	if err != nil {
		return err
	}
	clone := filepath.Join(scratch, "clone")
	if _, err = command(scratch, "git", "clone", "--no-local", "-q", cloneDir, clone); err != nil {
		return err
	}
	git := func(args ...string) (string, error) { return command(clone, "git", args...) }
	if _, err = git("remote", "set-url", "origin", origin); err != nil {
		return err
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
	owner := ""
	if name == "github" {
		path := origin
		if strings.Contains(path, "://") {
			u, e := url.Parse(path)
			if e != nil {
				return e
			}
			path = u.Path
		} else {
			_, path, _ = strings.Cut(path, ":")
		}
		owner = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
		if parts := strings.Split(owner, "/"); len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return fmt.Errorf("cannot derive owner/repo from origin")
		}
	}
	gh := func(args ...string) (string, error) { return command(clone, "gh", append(args, "-R", owner)...) }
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
		_, err = git("-c", "user.name=jax forge check", "-c", "user.email=jax@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "Check forge contract")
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
