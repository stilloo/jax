package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stilloo/jax/internal/store"
)

func readyBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "gh")
	if out, err := exec.Command("go", "build", "-o", bin, "../../drills/fakegh").CombinedOutput(); err != nil {
		t.Fatalf("build gh: %v %s", err, out)
	}
	for _, name := range []string{"git", "github"} {
		if out, err := exec.Command("go", "build", "-o", filepath.Join(filepath.Dir(bin), "jax-forge-"+name), "../../cmd/jax-forge-"+name).CombinedOutput(); err != nil {
			t.Fatalf("build forge: %v %s", err, out)
		}
	}
	return bin
}
func readyFixture(t *testing.T, bin string) (Factory, string, map[string]any) {
	t.Helper()
	f := remoteFactory(t)
	assignTicket(t, f, "T-1", "worker-1")
	if _, err := f.Store.DB.Exec("UPDATE agent SET family='claude' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	request(t, f, "start", RequestArgs{Claim: 1}, 0)
	head := gitSpec(t, filepath.Dir(f.Store.RepoPath), "rev-parse", "HEAD")
	request(t, f, "done", RequestArgs{Claim: 1, Ref: "17", SHA: head}, 0)
	ticketWrite(t, f, "dispatcher", "review", func(tx *store.Tx) (string, error) {
		return f.Review(tx, Actor{"dispatcher", "dispatcher"}, "T-1", 1, 1, 1, head, reviewText(""))
	}, 0)
	gitSpec(t, filepath.Dir(f.Store.RepoPath), "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
	dir := t.TempDir()
	t.Setenv("JAX_FAKE_GH", dir)
	t.Setenv("JAX_FAKE_GH_REMOTE", gitSpec(t, filepath.Dir(f.Store.RepoPath), "remote", "get-url", "origin"))
	f.Config.Forge = "github"
	gitSpec(t, filepath.Dir(f.Store.RepoPath), "remote", "set-url", "origin", "git@github.invalid:fixture/repo.git")
	ssh, _ := filepath.Abs("../../drills/testdata/ssh")
	t.Setenv("GIT_SSH_COMMAND", "sh "+ssh)
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	old := readySleep
	readySleep = func(time.Duration) {}
	t.Cleanup(func() { readySleep = old })

	t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"))
	pr := map[string]any{"branch": "jax/T-1-c1", "state": "OPEN", "body": "Produced by jax, ticket T-1, spec v1", "checks": "SUCCESS", "mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN"}
	writeReadyPR(t, dir, pr)
	return f, dir, pr
}
func writeReadyPR(t *testing.T, dir string, pr map[string]any) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"17": pr})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "prs.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}
func runReady(t *testing.T, f Factory, want int) (string, string) {
	t.Helper()
	var out, stderr bytes.Buffer
	code, err := f.Ready(context.Background(), Actor{"worker-1", "worker"}, "T-1", &out, &stderr)
	if err != nil || code != want {
		t.Fatalf("ready=%d want %d err=%v\n%s\n%s", code, want, err, &out, &stderr)
	}
	return out.String(), stderr.String()
}
func TestReadyChecks(t *testing.T) {
	bin := readyBinary(t)
	for failed := 0; failed <= 6; failed++ {
		t.Run(fmt.Sprint(failed), func(t *testing.T) {
			f, dir, pr := readyFixture(t, bin)
			switch failed {
			case 1:
				if _, err := f.Store.DB.Exec("UPDATE ticket SET status='assigned' WHERE id='T-1'"); err != nil {
					t.Fatal(err)
				}
			case 2:
				if _, err := f.Store.DB.Exec("UPDATE ticket SET done_head_sha='different' WHERE id='T-1'"); err != nil {
					t.Fatal(err)
				}
			case 3, 4:
				if _, err := f.Store.DB.Exec(`INSERT INTO spec SELECT 2,text,basis_commit,'["T-1"]',reserved,created_at,actor FROM spec WHERE version=1`); err != nil {
					t.Fatal(err)
				}
				if failed == 3 {
					if _, err := f.Store.DB.Exec("UPDATE review_round SET spec_version=2"); err != nil {
						t.Fatal(err)
					}
				} else {
					if _, err := f.Store.DB.Exec("UPDATE ticket SET done_spec_version=2 WHERE id='T-1'"); err != nil {
						t.Fatal(err)
					}
					pr["body"] = "Produced by jax, ticket T-1, spec v2"
				}
			case 5:
				if _, err := f.Store.DB.Exec(`UPDATE review_round SET families='["claude"]'`); err != nil {
					t.Fatal(err)
				}
			case 6:
				pr["checks"] = "FAILURE"
			}
			writeReadyPR(t, dir, pr)
			want := 0
			if failed > 0 {
				want = 3
			}
			out, _ := runReady(t, f, want)
			lines := strings.Split(strings.TrimSpace(out), "\n")
			if len(lines) != 6 {
				t.Fatalf("check lines=%s", out)
			}
			for i, line := range lines {
				prefix := "PASS"
				if i+1 == failed || failed == 1 && i < 5 {
					prefix = "FAIL"
				}
				if failed == 1 && i == 5 {
					prefix = "SKIP"
				}
				if !strings.HasPrefix(line, fmt.Sprintf("%s %d ", prefix, i+1)) {
					t.Fatalf("check %d=%s\n%s", i+1, line, out)
				}
			}
			result := "pass"
			status := "success"
			if failed > 0 {
				result = "fail"
				status = "failure"
			}
			ticketClause := "ticket='T-1' AND claim=1"
			if failed == 1 {
				ticketClause = "ticket IS NULL AND claim IS NULL"
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='gate' AND actor='worker-1' AND "+ticketClause+" AND result=?", result); got != "1" {
				t.Fatalf("gate rows=%s", got)
			}
			var detail struct {
				Ref  string
				Head string
			}
			if err := json.Unmarshal([]byte(specValue(t, f.Store.DB, "SELECT detail FROM log WHERE kind='gate'")), &detail); err != nil || failed != 1 && (detail.Ref != "17" || detail.Head == "") {
				t.Fatalf("gate detail=%+v %v", detail, err)
			}
			data, err := os.ReadFile(filepath.Join(dir, "prs.json"))
			if err != nil {
				t.Fatal(err)
			}
			var state map[string]json.RawMessage
			json.Unmarshal(data, &state)
			var statuses []map[string]string
			json.Unmarshal(state["statuses"], &statuses)
			if failed == 1 {
				if len(statuses) != 0 {
					t.Fatalf("no-ticket verdict: %s", data)
				}
				return
			}
			if len(statuses) != 1 || statuses[0]["state"] != status || statuses[0]["context"] != "jax/ready" {
				t.Fatalf("status=%s", data)
			}
			if failed == 0 && statuses[0]["description"] != "all checks pass" {
				t.Fatalf("status=%s", data)
			}
		})
	}
}
func TestReadyUnknownRetries(t *testing.T) {
	bin := readyBinary(t)
	for _, recover := range []bool{false, true} {
		t.Run(fmt.Sprint(recover), func(t *testing.T) {
			f, dir, pr := readyFixture(t, bin)
			calls := 0
			old := readySleep
			readySleep = func(d time.Duration) {
				calls++
				if d != 5*time.Second {
					t.Errorf("sleep=%v", d)
				}
			}
			t.Cleanup(func() { readySleep = old })
			pr["mergeable"] = "UNKNOWN"
			sequence := []string{"UNKNOWN", "UNKNOWN", "UNKNOWN", "UNKNOWN"}
			want := 3
			if recover {
				sequence = []string{"UNKNOWN", "UNKNOWN", "MERGEABLE"}
				want = 0
			}
			pr["mergeable_sequence"] = sequence
			writeReadyPR(t, dir, pr)
			out, _ := runReady(t, f, want)
			n := 3
			if recover {
				n = 2
			}
			if calls != n {
				t.Fatalf("retry sleeps=%d want %d", calls, n)
			}
			if !recover && !strings.Contains(out, "unknown, retry") {
				t.Fatalf("unknown output=%s", out)
			}
			data, err := os.ReadFile(filepath.Join(dir, "prs.json"))
			if err != nil {
				t.Fatal(err)
			}
			var state map[string]json.RawMessage
			if err := json.Unmarshal(data, &state); err != nil {
				t.Fatal(err)
			}
			var saved struct {
				Sequence []string `json:"mergeable_sequence"`
			}
			if err := json.Unmarshal(state["17"], &saved); err != nil {
				t.Fatal(err)
			}
			if len(saved.Sequence) != 0 {
				t.Fatalf("views not retried: %s", data)
			}
		})
	}
}
func TestReadyProvenanceAndPostFailure(t *testing.T) {
	bin := readyBinary(t)
	f, dir, pr := readyFixture(t, bin)
	pr["body"] = "An original description"
	writeReadyPR(t, dir, pr)
	runReady(t, f, 0)
	runReady(t, f, 0)
	data, err := os.ReadFile(filepath.Join(dir, "prs.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]json.RawMessage
	json.Unmarshal(data, &state)
	var saved struct{ Body string }
	json.Unmarshal(state["17"], &saved)
	if saved.Body != "An original description\n\nProduced by jax, ticket T-1, spec v1" {
		t.Fatalf("provenance=%q", saved.Body)
	}
	shim := t.TempDir()
	script := `#!/bin/sh
if [ "$1" = api ]; then printf 'status refused' >&2; exit 1; fi
exec "$JAX_TEST_READY_GH" "$@"
`
	if err := os.WriteFile(filepath.Join(shim, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JAX_TEST_READY_GH", bin)
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	_, warning := runReady(t, f, 0)
	if !strings.Contains(warning, "warning:") || !strings.Contains(warning, "status refused") {
		t.Fatalf("post warning=%s", warning)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='gate' AND result='pass'"); got != "3" {
		t.Fatalf("gate result changed on post failure=%s", got)
	}
}
func TestReadyNoTicketAndGitHub(t *testing.T) {
	bin := readyBinary(t)
	for _, kind := range []string{"no ticket", "gh failure", "gh failure no ticket", "conflict", "empty rollup", "neutral skipped", "pending", "unknown commits", "no review", "latest continue"} {
		t.Run(kind, func(t *testing.T) {
			f, dir, pr := readyFixture(t, bin)
			want := 3
			switch kind {
			case "no ticket":
				if _, err := f.Store.DB.Exec("UPDATE ticket SET status='assigned' WHERE id='T-1'"); err != nil {
					t.Fatal(err)
				}
			case "gh failure no ticket":
				if _, err := f.Store.DB.Exec("UPDATE ticket SET status='assigned' WHERE id='T-1'"); err != nil {
					t.Fatal(err)
				}
				fallthrough
			case "gh failure":
				if err := os.WriteFile(filepath.Join(dir, "prs.json"), []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			case "conflict":
				pr["mergeable"] = "CONFLICTING"
			case "empty rollup":
				pr["statusCheckRollup"] = []any{}
				want = 0
			case "neutral skipped":
				pr["statusCheckRollup"] = []any{map[string]string{"status": "COMPLETED", "conclusion": "NEUTRAL"}, map[string]string{"status": "COMPLETED", "conclusion": "SKIPPED"}, map[string]string{"state": "SUCCESS"}}
				want = 0
			case "pending":
				pr["statusCheckRollup"] = []any{map[string]string{"status": "IN_PROGRESS"}}
			case "unknown commits":
				if _, err := f.Store.DB.Exec("UPDATE review_round SET head_sha='missing-head'"); err != nil {
					t.Fatal(err)
				}
				want = 0
			case "latest continue":
				if _, err := f.Store.DB.Exec("INSERT INTO review_round SELECT ticket,claim,2,spec_version,head_sha,families,1,'continue',at,actor FROM review_round WHERE round=1"); err != nil {
					t.Fatal(err)
				}
			case "no review":
				if _, err := f.Store.DB.Exec("DELETE FROM review_round"); err != nil {
					t.Fatal(err)
				}
			}
			if !strings.HasPrefix(kind, "gh failure") {
				writeReadyPR(t, dir, pr)
			}
			out, _ := runReady(t, f, want)
			if kind == "no ticket" {
				for i := 2; i <= 5; i++ {
					if !strings.Contains(out, fmt.Sprintf("FAIL %d ", i)) {
						t.Fatalf("missing ticket check=%s", out)
					}
				}
				if !strings.Contains(out, "SKIP 6 checks: no ticket") {
					t.Fatalf("GitHub check skipped=%s", out)
				}
				if specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='gate' AND ticket IS NULL AND claim IS NULL") != "1" {
					t.Fatal("no-ticket gate metadata set")
				}
			}
			if strings.HasPrefix(kind, "gh failure") {
				lines := strings.Split(strings.TrimSpace(out), "\n")
				if len(lines) != 6 || kind == "gh failure" && (!strings.HasPrefix(lines[5], "FAIL 6 checks:") || !strings.Contains(out, "unknown, retry")) || kind == "gh failure no ticket" && lines[5] != "SKIP 6 checks: no ticket" {
					t.Fatalf("missing gh failure reason: %s", out)
				}
				if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='gate' AND result='fail'"); got != "1" {
					t.Fatalf("gh failure gate=%s", got)
				}
				if kind == "gh failure no ticket" && specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='gate' AND ticket IS NULL AND claim IS NULL") != "1" {
					t.Fatal("gh failure without ticket retained metadata")
				}
			}
			if kind == "latest continue" && (!strings.Contains(out, "FAIL 4 ") || !strings.Contains(out, "FAIL 5 ")) {
				t.Fatalf("latest round ignored: %s", out)
			}
			if kind == "unknown commits" && !strings.Contains(out, "commits since review unknown") {
				t.Fatalf("missing commit warning=%s", out)
			}
		})
	}
}

func TestReadyProvenanceCRLF(t *testing.T) {
	bin := readyBinary(t)
	f, dir, pr := readyFixture(t, bin)
	body := "Original description\r\n\r\nProduced by jax, ticket T-1, spec v1\r\nNext line\r\n"
	pr["body"] = body
	writeReadyPR(t, dir, pr)
	runReady(t, f, 0)
	runReady(t, f, 0)
	data, err := os.ReadFile(filepath.Join(dir, "prs.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]json.RawMessage
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	var saved struct{ Body string }
	if err := json.Unmarshal(state["17"], &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Body != body {
		t.Fatalf("CRLF provenance was appended again: %q", saved.Body)
	}
}

func TestReadyCanKeepVerdictLocal(t *testing.T) {
	bin := readyBinary(t)
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			f, dir, pr := readyFixture(t, bin)
			publish := false
			f.Config.PublishReady = &publish
			pr["body"] = "Human PR description\n"
			want := 0
			result := "pass"
			if fail {
				pr["checks"] = "FAILURE"
				want = 3
				result = "fail"
			}
			writeReadyPR(t, dir, pr)
			_, stderr := runReady(t, f, want)
			if stderr != "" {
				t.Fatal(stderr)
			}
			wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='gate' AND result=?", result)
			data, err := os.ReadFile(filepath.Join(dir, "prs.json"))
			if err != nil {
				t.Fatal(err)
			}
			var saved map[string]json.RawMessage
			if err := json.Unmarshal(data, &saved); err != nil {
				t.Fatal(err)
			}
			if _, ok := saved["statuses"]; ok {
				t.Fatal("published local verdict", string(data))
			}
			var got map[string]any
			if err := json.Unmarshal(saved["17"], &got); err != nil {
				t.Fatal(err)
			}
			if got["body"] != pr["body"] {
				t.Fatal("changed PR body", got["body"])
			}
			calls, err := os.ReadFile(filepath.Join(dir, "calls.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(calls), `"edit"`) || strings.Contains(string(calls), `"POST"`) {
				t.Fatal("called forge verdict", string(calls))
			}
		})
	}
}
