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
		return fmt.Errorf("usage: jax-forge-git <capabilities|landed|checks|verdict>")
	}
	op := args[0]
	if op == "capabilities" {
		return json.NewEncoder(out).Encode(map[string]any{"contract": contract.Version, "ops": []string{"capabilities", "landed", "checks", "verdict"}})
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
	for _, head := range []string{tip, req.Head} {
		if head == "" || head == req.Base {
			continue
		}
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
