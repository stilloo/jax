package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stilloo/jax/contract"
)

func fixture(t *testing.T) (string, string) {
	t.Helper()
	bin := t.TempDir()
	if out, err := exec.Command("go", "build", "-o", filepath.Join(bin, "gh"), "../../drills/fakegh").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir, repo := t.TempDir(), t.TempDir()
	for _, args := range [][]string{{"init", "-q", repo}, {"-C", repo, "remote", "add", "origin", "git@github.com:owner/project.git"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	t.Setenv("JAX_FAKE_GH", dir)
	t.Setenv("GH_CONFIG_DIR", filepath.Join(dir, "config"))
	return filepath.Join(repo, ".git"), dir
}
func seed(t *testing.T, dir string, pr map[string]any) {
	t.Helper()
	if pr["headRefOid"] == nil {
		pr["headRefOid"] = "abc"
	}
	data, _ := json.Marshal(map[string]any{"17": pr})
	if err := os.WriteFile(filepath.Join(dir, "prs.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}
func invoke(t *testing.T, op string, req, resp any) error {
	t.Helper()
	data, _ := json.Marshal(req)
	var out bytes.Buffer
	err := run(context.Background(), []string{op}, bytes.NewReader(data), &out)
	if err == nil {
		err = json.Unmarshal(out.Bytes(), resp)
	}
	return err
}
func TestReadMappings(t *testing.T) {
	repo, dir := fixture(t)
	for state, want := range map[string]string{"OPEN": "open", "MERGED": "landed", "CLOSED": "closed"} {
		seed(t, dir, map[string]any{"state": state, "headRefOid": "abc"})
		var r contract.ForgeLandedResp
		if err := invoke(t, "landed", contract.ForgeLandedReq{Repo: repo, Ref: "17"}, &r); err != nil || r.State != want || r.Head != "abc" {
			t.Fatalf("%+v %v", r, err)
		}
	}
	for _, tc := range []struct{ name, status, conclusion, state, context, mergeable, want string }{
		{"success", "COMPLETED", "SUCCESS", "", "", "MERGEABLE", "green"},
		{"neutral", "COMPLETED", "NEUTRAL", "", "", "MERGEABLE", "green"},
		{"skipped", "COMPLETED", "SKIPPED", "", "", "MERGEABLE", "green"},
		{"failure", "COMPLETED", "FAILURE", "", "", "MERGEABLE", "red"},
		{"error", "COMPLETED", "ERROR", "", "", "MERGEABLE", "red"},
		{"cancel", "COMPLETED", "CANCELLED", "", "", "MERGEABLE", "red"},
		{"timeout", "COMPLETED", "TIMED_OUT", "", "", "MERGEABLE", "red"},
		{"running", "IN_PROGRESS", "SUCCESS", "", "", "MERGEABLE", "pending"},
		{"queued", "QUEUED", "", "", "", "MERGEABLE", "pending"},
		{"status-success", "", "", "SUCCESS", "", "MERGEABLE", "green"},
		{"status-failure", "", "", "FAILURE", "", "MERGEABLE", "red"},
		{"status-error", "", "", "ERROR", "", "MERGEABLE", "red"},
		{"status-pending", "", "", "PENDING", "", "MERGEABLE", "pending"},
		{"own", "", "", "FAILURE", "jax/ready", "MERGEABLE", "green"},
		{"unknown", "COMPLETED", "SUCCESS", "", "", "UNKNOWN", "unknown"},
		{"conflict", "COMPLETED", "SUCCESS", "", "", "CONFLICTING", "red"},
		{"conflict-pending", "QUEUED", "", "", "", "CONFLICTING", "red"},
		{"red-unknown", "COMPLETED", "FAILURE", "", "", "UNKNOWN", "red"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seed(t, dir, map[string]any{"mergeable": tc.mergeable, "statusCheckRollup": []any{map[string]string{"status": tc.status, "conclusion": tc.conclusion, "state": tc.state, "context": tc.context}}})
			var r contract.ForgeChecksResp
			if err := invoke(t, "checks", contract.ForgeChecksReq{Repo: repo, Ref: "17", Head: "abc"}, &r); err != nil || r.State != tc.want {
				t.Fatalf("%+v %v", r, err)
			}
		})
	}
	for _, op := range []string{"landed", "checks"} {
		seed(t, dir, map[string]any{})
		var r map[string]any
		if err := invoke(t, op, contract.ForgeLandedReq{Repo: repo, Ref: "404"}, &r); err != nil || r["state"] != "unknown" || r["detail"] == "" {
			t.Fatalf("%+v %v", r, err)
		}
	}
}
func TestVerdictProvenanceAndRepository(t *testing.T) {
	repo, dir := fixture(t)
	for _, body := range []string{"Original", "Original\r\nProduced by jax, ticket T-1, spec v2\r\nTail"} {
		seed(t, dir, map[string]any{"body": body})
		req := contract.ForgeVerdictReq{Repo: repo, Ref: "17", Head: "abc", Ticket: "T-1", SpecVersion: 2, Result: "pass", Text: "all checks pass"}
		for i := 0; i < 2; i++ {
			var r map[string]any
			if err := invoke(t, "verdict", req, &r); err != nil {
				t.Fatal(err)
			}
		}
		data, _ := os.ReadFile(filepath.Join(dir, "prs.json"))
		var saved struct {
			PR       struct{ Body string } `json:"17"`
			Statuses []map[string]string
		}
		if err := json.Unmarshal(data, &saved); err != nil {
			t.Fatal(err)
		}
		if strings.Count(saved.PR.Body, "Produced by jax, ticket T-1, spec v2") != 1 || len(saved.Statuses) != 2 || saved.Statuses[0]["endpoint"] != "repos/owner/project/statuses/abc" || saved.Statuses[0]["context"] != "jax/ready" || saved.Statuses[0]["state"] != "success" {
			t.Fatalf("%s", data)
		}
		if strings.Contains(body, "\r") && saved.PR.Body != body {
			t.Fatalf("changed CRLF body %q", saved.PR.Body)
		}
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls.jsonl"))
	for _, line := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
		var c struct {
			Args   []string
			Repo   string
			Config string `json:"gh_config_dir"`
		}
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatal(err)
		}
		if c.Config != os.Getenv("GH_CONFIG_DIR") {
			t.Fatalf("env lost: %s", line)
		}
		if c.Args[0] == "api" {
			if c.Repo != "" {
				t.Fatalf("api received -R: %s", line)
			}
		} else if c.Repo != "owner/project" {
			t.Fatalf("repository missing: %s", line)
		}
	}
	var r map[string]any
	if err := invoke(t, "verdict", contract.ForgeVerdictReq{Repo: repo, Ref: "404", Head: "abc", Ticket: "T", SpecVersion: 1, Result: "fail"}, &r); err == nil {
		t.Fatal("verdict error swallowed")
	}
}
func TestRepositoryURLsAndMalformed(t *testing.T) {
	for url, want := range map[string]string{"https://github.com/owner/repo.git": "owner/repo", "ssh://git@github.com/owner/repo.git": "owner/repo", "git@github.com:owner/repo.git": "owner/repo"} {
		got, _, err := repository(url)
		if err != nil || got != want {
			t.Fatalf("%s %s %v", url, got, err)
		}
	}
	if _, _, err := repository("/tmp/repo"); err == nil {
		t.Fatal("local origin accepted")
	}
	for _, input := range []string{"{", `{"repo":"relative","ref":"17"}`, `{"repo":"/tmp"}`} {
		if err := run(context.Background(), []string{"landed"}, strings.NewReader(input), &bytes.Buffer{}); err == nil {
			t.Fatalf("accepted %s", input)
		}
	}
}

func TestReadCommandFailures(t *testing.T) {
	repo, _ := fixture(t)
	bin := t.TempDir()
	script := `#!/bin/sh
case "$JAX_TEST_GH_MODE" in
bad) printf nope;;
fail) printf refused >&2;exit 1;;
sleep) exec sleep 3;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, mode := range []string{"bad", "fail", "sleep"} {
		t.Setenv("JAX_TEST_GH_MODE", mode)
		for _, op := range []string{"landed", "checks", "verdict"} {
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
			data, _ := json.Marshal(contract.ForgeVerdictReq{Repo: repo, Ref: "17", Head: "abc", Ticket: "T-1", SpecVersion: 1, Result: "fail"})
			var out bytes.Buffer
			err := run(ctx, []string{op}, bytes.NewReader(data), &out)
			cancel()
			if op == "verdict" {
				if mode != "bad" && err == nil {
					t.Fatal("verdict failure swallowed")
				}
				continue
			}
			var r struct{ State, Detail string }
			if err != nil || json.Unmarshal(out.Bytes(), &r) != nil || r.State != "unknown" || r.Detail == "" {
				t.Fatalf("%s %s %s %v", mode, op, &out, err)
			}
		}
	}
}

func TestVerdictFailureStatus(t *testing.T) {
	repo, dir := fixture(t)
	seed(t, dir, map[string]any{"body": ""})
	var response struct{}
	if err := invoke(t, "verdict", contract.ForgeVerdictReq{Repo: repo, Ref: "17", Head: "abc", Ticket: "T-1", SpecVersion: 1, Result: "fail", Text: "CI red"}, &response); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "prs.json"))
	var state struct{ Statuses []map[string]string }
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	if len(state.Statuses) != 1 || state.Statuses[0]["state"] != "failure" || state.Statuses[0]["description"] != "CI red" {
		t.Fatalf("%s", data)
	}
}

func TestCompletedExceptionalConclusions(t *testing.T) {
	repo, dir := fixture(t)
	for _, conclusion := range []string{"STARTUP_FAILURE", "ACTION_REQUIRED", "STALE", ""} {
		t.Run(conclusion, func(t *testing.T) {
			seed(t, dir, map[string]any{"mergeable": "MERGEABLE", "statusCheckRollup": []any{map[string]string{"status": "COMPLETED", "conclusion": conclusion}}})
			var response contract.ForgeChecksResp
			if err := invoke(t, "checks", contract.ForgeChecksReq{Repo: repo, Ref: "17", Head: "abc"}, &response); err != nil || response.State != "red" {
				t.Fatalf("%+v %v", response, err)
			}
		})
	}
}
func TestHostRouting(t *testing.T) {
	repo, dir := fixture(t)
	for _, tc := range []struct{ url, host, selection string }{
		{"https://github.com/o/r.git", "github.com", "o/r"},
		{"ssh://git@github.com/o/r.git", "github.com", "o/r"},
		{"github-work:o/r.git", "github-work", "github-work/o/r"},
		{"https://git.enterprise.test/o/r.git", "git.enterprise.test", "git.enterprise.test/o/r"},
	} {
		t.Run(tc.url, func(t *testing.T) {
			if raw, err := exec.Command("git", "--git-dir="+repo, "remote", "set-url", "origin", tc.url).CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, raw)
			}
			seed(t, dir, map[string]any{"state": "OPEN", "body": "", "headRefOid": "abc"})
			os.Remove(filepath.Join(dir, "calls.jsonl"))
			var response contract.ForgeLandedResp
			if err := invoke(t, "landed", contract.ForgeLandedReq{Repo: repo, Ref: "17"}, &response); err != nil || response.State != "open" {
				t.Fatalf("%+v %v", response, err)
			}
			var verdict struct{}
			if err := invoke(t, "verdict", contract.ForgeVerdictReq{Repo: repo, Ref: "17", Head: "abc", Ticket: "T-1", SpecVersion: 1, Result: "pass"}, &verdict); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, "calls.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				var c struct {
					Args []string
					Repo string
				}
				if err := json.Unmarshal([]byte(line), &c); err != nil {
					t.Fatal(err)
				}
				if c.Args[0] == "api" {
					if c.Repo != "" || !strings.Contains(strings.Join(c.Args, " "), "repos/o/r/statuses/abc") {
						t.Fatal(line)
					}
					host := ""
					for i := 0; i+1 < len(c.Args); i++ {
						if c.Args[i] == "--hostname" {
							host = c.Args[i+1]
						}
					}
					if tc.host != "github.com" && host != tc.host {
						t.Fatal("hostname missing: " + line)
					}
				} else if c.Repo != tc.selection {
					t.Fatal("wrong repository: " + line)
				}
			}
		})
	}
}
func TestVerdictValidation(t *testing.T) {
	for _, field := range []string{"result", "head", "ref", "ticket", "spec_version", "repo"} {
		t.Run(field, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "jax-forge-github")
			if raw, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, raw)
			}
			req := contract.ForgeVerdictReq{Repo: t.TempDir(), Ref: "17", Head: "abc", Ticket: "T-1", SpecVersion: 1, Result: "pass"}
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

func TestRequestedHeadAncestry(t *testing.T) {
	repo, dir := fixture(t)
	t.Setenv("JAX_FAKE_GH_REMOTE", repo)
	git := func(args ...string) string {
		t.Helper()
		raw, err := exec.Command("git", append([]string{"--git-dir=" + repo}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, raw)
		}
		return strings.TrimSpace(string(raw))
	}
	commit := func() string {
		git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "change")
		return git("rev-parse", "HEAD")
	}
	base := commit()
	gated := commit()
	merged := commit()
	git("checkout", "-q", "--detach", base)
	git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "unrelated work")
	unrelated := git("rev-parse", "HEAD")
	pr := map[string]any{"state": "MERGED", "headRefOid": merged, "mergeCommit": map[string]string{"oid": merged}}
	seed(t, dir, pr)
	for _, tc := range []struct{ head, state, returned string }{
		{gated, "landed", gated},
		{merged, "landed", merged},
		{unrelated, "open", merged},
		{"", "landed", merged},
		{"missing", "unknown", "missing"},
	} {
		var got contract.ForgeLandedResp
		if err := invoke(t, "landed", contract.ForgeLandedReq{Repo: repo, Ref: "17", Head: tc.head}, &got); err != nil || got.State != tc.state || got.Head != tc.returned {
			t.Fatalf("head %s: %+v err=%v", tc.head, got, err)
		}
	}
	pr["mergeCommit"] = map[string]string{"oid": ""}
	seed(t, dir, pr)
	var got contract.ForgeLandedResp
	if err := invoke(t, "landed", contract.ForgeLandedReq{Repo: repo, Ref: "17", Head: gated}, &got); err != nil || got.State != "unknown" || !strings.Contains(got.Detail, "merged PR has no merge commit") {
		t.Fatalf("missing merge commit: %+v err=%v", got, err)
	}
}

func TestRequestedHeadComparisonStates(t *testing.T) {
	repo, _ := fixture(t)
	dir := t.TempDir()
	script := `#!/bin/sh
case "$1" in
pr) printf '{"state":"%s","headRefOid":"live","mergeCommit":{"oid":"merged"}}' "$JAX_TEST_PR_STATE";;
api) printf '{"status":"%s"}' "$JAX_TEST_COMPARE_STATE";;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, tc := range []struct{ pr, comparison, head, state, returned string }{
		{"MERGED", "ahead", "gated", "landed", "gated"},
		{"MERGED", "identical", "gated", "landed", "gated"},
		{"MERGED", "behind", "gated", "open", "live"},
		{"MERGED", "diverged", "gated", "open", "live"},
		{"MERGED", "diverged", "live", "landed", "live"},
		{"MERGED", "", "live", "landed", "live"},
		{"MERGED", "", "gated", "unknown", "gated"},
		{"MERGED", "unexpected", "gated", "unknown", "gated"},
		{"MERGED", "", "", "landed", "live"},
		{"OPEN", "", "gated", "open", "live"},
		{"OPEN", "", "live", "open", "live"},
		{"CLOSED", "", "gated", "closed", "live"},
		{"CLOSED", "", "live", "closed", "live"},
	} {
		t.Run(strings.Join([]string{tc.pr, tc.comparison, tc.head}, "/"), func(t *testing.T) {
			t.Setenv("JAX_TEST_PR_STATE", tc.pr)
			t.Setenv("JAX_TEST_COMPARE_STATE", tc.comparison)
			var got contract.ForgeLandedResp
			if err := invoke(t, "landed", contract.ForgeLandedReq{Repo: repo, Ref: "17", Head: tc.head}, &got); err != nil || got.State != tc.state || got.Head != tc.returned {
				t.Fatalf("%+v err=%v", got, err)
			}
		})
	}
}

func TestChecksIgnorePendingReadyStatus(t *testing.T) {
	var p pull
	if err := json.Unmarshal([]byte(`{"mergeable":"MERGEABLE","statusCheckRollup":[{"context":"jax/ready","state":"PENDING"}]}`), &p); err != nil {
		t.Fatal(err)
	}
	if got := checks(p); got.State != "green" {
		t.Fatalf("gate waited for itself: %+v", got)
	}
	if err := json.Unmarshal([]byte(`{"mergeable":"MERGEABLE","statusCheckRollup":[{"context":"jax/ready","state":"SUCCESS"},{"context":"CI","state":"PENDING"}]}`), &p); err != nil {
		t.Fatal(err)
	}
	if got := checks(p); got.State != "pending" {
		t.Fatalf("gate counted its own status as CI: %+v", got)
	}
}
