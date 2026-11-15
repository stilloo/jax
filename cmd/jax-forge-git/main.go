package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/stilloo/jax/contract"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdin, os.Stdout); err != nil {
		json.NewEncoder(os.Stdout).Encode(contract.ErrorResp{Error: contract.Error{Code: "forge", Message: err.Error()}})
		os.Exit(1)
	}
}
func git(ctx context.Context, repo string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir=" + repo}, args...)...)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}
func exitCode(err error) int {
	var e *exec.ExitError
	if errors.As(err, &e) {
		return e.ExitCode()
	}
	return -1
}
func run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: jax-forge-git <capabilities|landed|checks|verdict|merge>")
	}
	op := args[0]
	if op == "capabilities" {
		return json.NewEncoder(out).Encode(map[string]any{"contract": contract.Version, "ops": []string{"capabilities", "landed", "checks", "verdict", "merge"}})
	}
	var req struct {
		contract.ForgeVerdictReq
		Base string `json:"base"`
	}
	if err := json.NewDecoder(in).Decode(&req); err != nil {
		return err
	}
	if !filepath.IsAbs(req.Repo) || req.Ref == "" {
		return fmt.Errorf("repo must be absolute and ref is required")
	}
	var response any
	switch op {
	case "checks":
		response = contract.ForgeChecksResp{State: "green", Detail: "no checks"}
	case "verdict":
		if req.Head == "" || req.Ticket == "" || req.SpecVersion < 1 || (req.Result != "pass" && req.Result != "fail") {
			return fmt.Errorf("verdict requires head, ticket, spec_version and pass/fail result")
		}
		response = struct{}{}
	case "merge":
		if req.Head == "" {
			return fmt.Errorf("merge requires head")
		}
		result, err := merge(ctx, contract.ForgeMergeReq{Repo: req.Repo, Ref: req.Ref, Head: req.Head})
		if err != nil {
			result = contract.ForgeMergeResp{State: "unknown", Detail: err.Error()}
		}
		response = result
	case "landed":
		result := contract.ForgeLandedResp{State: "unknown", Head: req.Head}
		state, err := landed(ctx, contract.ForgeLandedReq{Repo: req.Repo, Ref: req.Ref, Head: req.Head, Base: req.Base})
		if err != nil {
			result.Detail = err.Error()
		} else {
			result = state
		}
		response = result
	default:
		return fmt.Errorf("unsupported forge op: %s", op)
	}
	return json.NewEncoder(out).Encode(response)
}
func landed(ctx context.Context, req contract.ForgeLandedReq) (contract.ForgeLandedResp, error) {
	result := contract.ForgeLandedResp{State: "open", Head: req.Head}
	if _, err := git(ctx, req.Repo, "fetch", "--prune", "origin"); err != nil {
		return result, err
	}
	target, err := git(ctx, req.Repo, "symbolic-ref", "refs/remotes/origin/HEAD")
	if err != nil {
		target = "origin/main"
	}
	tip, err := git(ctx, req.Repo, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+req.Ref+"^{commit}")
	if err != nil && exitCode(err) != 1 {
		return result, err
	}
	if tip != "" {
		result.Head = tip
	}
	head := req.Head
	if req.Head == "" {
		if tip != req.Base {
			head = tip
		}
	}
	if head != "" {
		_, err := git(ctx, req.Repo, "merge-base", "--is-ancestor", "--", head, target)
		if err == nil {
			result.State, result.Head = "landed", head
			return result, nil
		}
		if exitCode(err) != 1 {
			return result, err
		}
	}
	if tip == "" {
		result.Detail = "not pushed"
		if req.Head != "" {
			result.State = "closed"
		}
	}
	return result, nil
}

// merge fast-forwards the remote default branch to the reviewed head. It
// refuses when the ref no longer points at that head, or when the default
// branch has moved on so a merge commit would be needed: both are the
// human's to resolve. The push itself refuses a branch that moved meanwhile.
func merge(ctx context.Context, req contract.ForgeMergeReq) (contract.ForgeMergeResp, error) {
	// Validation and the push both use origin's fetch URL, so a configured
	// pushurl cannot send the merge to a repository that was never checked.
	url, err := git(ctx, req.Repo, "remote", "get-url", "origin")
	if err != nil {
		return contract.ForgeMergeResp{}, err
	}
	if _, err := git(ctx, req.Repo, "fetch", "--prune", "origin"); err != nil {
		return contract.ForgeMergeResp{}, err
	}
	// The default branch is read from the remote now, not from the clone's
	// cached origin/HEAD, which goes stale when the remote default changes.
	symref, err := git(ctx, req.Repo, "ls-remote", "--symref", "--", url, "HEAD")
	if err != nil {
		return contract.ForgeMergeResp{}, err
	}
	branch := ""
	for _, line := range strings.Split(symref, "\n") {
		if rest, ok := strings.CutPrefix(line, "ref: refs/heads/"); ok {
			branch, _, _ = strings.Cut(rest, "\t")
		}
	}
	if branch == "" {
		return contract.ForgeMergeResp{State: "refused", Detail: "remote has no default branch"}, nil
	}
	target := "refs/remotes/origin/" + branch
	tip, err := git(ctx, req.Repo, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+req.Ref+"^{commit}")
	if err != nil && exitCode(err) != 1 {
		return contract.ForgeMergeResp{}, err
	}
	if tip != req.Head {
		return contract.ForgeMergeResp{State: "refused", Detail: "ref " + req.Ref + " is not at the reviewed head"}, nil
	}
	if _, err := git(ctx, req.Repo, "merge-base", "--is-ancestor", "--", target, req.Head); err != nil {
		if exitCode(err) != 1 {
			return contract.ForgeMergeResp{}, err
		}
		return contract.ForgeMergeResp{State: "refused", Detail: branch + " has moved; not a fast-forward"}, nil
	}
	if _, err := git(ctx, req.Repo, "push", "--porcelain", "--", url, req.Head+":refs/heads/"+branch); err != nil {
		// Only the remote's own rejection is a decided refusal; a transport
		// failure stays unknown so a later pass tries again.
		if detail := err.Error(); strings.Contains(detail, "[rejected]") || strings.Contains(detail, "[remote rejected]") {
			return contract.ForgeMergeResp{State: "refused", Detail: strings.Join(strings.Fields(detail), " ")}, nil
		}
		return contract.ForgeMergeResp{}, err
	}
	return contract.ForgeMergeResp{State: "merged"}, nil
}
