package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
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
func command(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = time.Second
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return out.Bytes(), nil
}
func repository(origin string) (repo, host string, err error) {
	var path string
	if strings.Contains(origin, "://") {
		u, e := url.Parse(origin)
		if e != nil {
			return "", "", e
		}
		if u.Scheme != "https" && u.Scheme != "ssh" {
			return "", "", fmt.Errorf("unsupported origin %q", origin)
		}
		host, path = u.Host, u.Path
	} else if h, p, ok := strings.Cut(origin, ":"); ok && !strings.Contains(h, "/") {
		host, path = h, p
		if i := strings.LastIndex(host, "@"); i >= 0 {
			host = host[i+1:]
		}
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	parts := strings.Split(path, "/")
	if host == "" || len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("cannot derive owner/repo from origin %q", origin)
	}
	return path, host, nil
}

type pull struct {
	State, Body, Mergeable string
	MergeCommit            struct{ OID string }
	Head                   string                                                `json:"headRefOid"`
	Checks                 []struct{ Status, Conclusion, State, Context string } `json:"statusCheckRollup"`
}

func checks(p pull) contract.ForgeChecksResp {
	state, detail := "green", "CI green and mergeable"
	pending := false
	for _, c := range p.Checks {
		if c.Context == "jax/ready" {
			continue
		}
		if c.Status != "" || c.Conclusion != "" {
			if c.Status != "COMPLETED" {
				pending = true
				continue
			}
			if c.Conclusion != "SUCCESS" && c.Conclusion != "NEUTRAL" && c.Conclusion != "SKIPPED" {
				return contract.ForgeChecksResp{State: "red", Detail: "CI is not green"}
			}
		} else {
			switch c.State {
			case "SUCCESS":
			case "FAILURE", "ERROR":
				return contract.ForgeChecksResp{State: "red", Detail: "CI is not green"}
			default:
				pending = true
			}
		}
	}
	if p.Mergeable == "CONFLICTING" {
		state, detail = "red", "ref is not mergeable"
	} else if p.Mergeable != "MERGEABLE" {
		state, detail = "unknown", "mergeability unknown"
	} else if pending {
		state, detail = "pending", "CI pending"
	}
	return contract.ForgeChecksResp{State: state, Detail: detail}
}
func run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: jax-forge-github <capabilities|landed|checks|verdict>")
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
	if op != "landed" && op != "checks" && op != "verdict" {
		return fmt.Errorf("unsupported forge op: %s", op)
	}
	if op == "verdict" && (req.Head == "" || req.Ticket == "" || req.SpecVersion < 1 || (req.Result != "pass" && req.Result != "fail")) {
		return fmt.Errorf("verdict requires head, ticket, spec_version and pass/fail result")
	}
	var response any
	err := func() error {
		raw, err := command(ctx, "git", "--git-dir="+req.Repo, "remote", "get-url", "origin")
		if err != nil {
			return err
		}
		repo, host, err := repository(strings.TrimSpace(string(raw)))
		if err != nil {
			return err
		}
		gh := func(resp any, args ...string) error {
			if args[0] != "api" {
				selection := repo
				if host != "github.com" {
					selection = host + "/" + repo
				}
				args = append(args, "-R", selection)
			} else if host != "github.com" {
				args = append(args, "--hostname", host)
			}
			raw, err := command(ctx, "gh", args...)
			if err == nil && resp != nil {
				err = json.Unmarshal(raw, resp)
			}
			return err
		}
		var p pull
		switch op {
		case "landed":
			if err := gh(&p, "pr", "view", req.Ref, "--json", "state,headRefOid,mergeCommit"); err != nil {
				return err
			}
			state := map[string]string{"OPEN": "open", "MERGED": "landed", "CLOSED": "closed"}[p.State]
			if state == "" {
				return fmt.Errorf("unknown PR state %q", p.State)
			}
			if state == "landed" && req.Head != "" && req.Head != p.Head {
				if p.MergeCommit.OID == "" {
					return fmt.Errorf("merged PR has no merge commit")
				}
				var comparison struct{ Status string }
				if err := gh(&comparison, "api", "repos/"+repo+"/compare/"+req.Head+"..."+p.MergeCommit.OID); err != nil {
					return err
				}
				state = "open"
				if comparison.Status == "ahead" || comparison.Status == "identical" {
					state, p.Head = "landed", req.Head
				} else if comparison.Status != "behind" && comparison.Status != "diverged" {
					return fmt.Errorf("unknown comparison status %q", comparison.Status)
				}
			}
			response = contract.ForgeLandedResp{State: state, Head: p.Head}
		case "checks":
			if err := gh(&p, "pr", "view", req.Ref, "--json", "statusCheckRollup,mergeable"); err != nil {
				return err
			}
			response = checks(p)
		case "verdict":
			state := "failure"
			if req.Result == "pass" {
				state = "success"
			}
			if err := gh(nil, "api", "-X", "POST", "repos/"+repo+"/statuses/"+req.Head, "-f", "state="+state, "-f", "context=jax/ready", "-f", "description="+req.Text); err != nil {
				return err
			}
			if err := gh(&p, "pr", "view", req.Ref, "--json", "body"); err != nil {
				return err
			}
			line := fmt.Sprintf("Produced by jax, ticket %s, spec v%d", req.Ticket, req.SpecVersion)
			if !strings.Contains("\n"+strings.ReplaceAll(p.Body, "\r\n", "\n")+"\n", "\n"+line+"\n") {
				if err := gh(nil, "pr", "edit", req.Ref, "--body", p.Body+"\n\n"+line); err != nil {
					return err
				}
			}
			response = struct{}{}
		}
		return nil
	}()
	if err != nil {
		if op == "verdict" {
			return err
		}
		if op == "landed" {
			response = contract.ForgeLandedResp{State: "unknown", Head: req.Head, Detail: err.Error()}
		} else {
			response = contract.ForgeChecksResp{State: "unknown", Detail: err.Error()}
		}
	}
	return json.NewEncoder(out).Encode(response)
}
