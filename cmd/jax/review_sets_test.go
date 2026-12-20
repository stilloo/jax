package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stilloo/jax/internal/store"
)

func initCLIStoreAsHuman(t *testing.T, f cliFixture) {
	t.Helper()
	human := f
	human.env = append(append([]string{}, f.env...), "JAX_KEY=")
	human.run(t, "", 0, "list")
}

func TestReviewCommandsCLI(t *testing.T) {
	f := newCLIFixture(t)
	config := `runtime='fake'
test_clock=true
[[agent]]
name='dispatcher'
role='dispatcher'
[[agent]]
name='worker-1'
role='worker'
[[agent]]
name='claude-r'
role='reviewer'
family='claude'
[[agent]]
name='openai-r'
role='reviewer'
family='openai'
`
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	initCLIStoreAsHuman(t, f)
	db := f.database(t)
	for _, query := range []string{
		`INSERT INTO spec(version,text,basis_commit,affects,reserved,created_at,actor) VALUES(1,'[S-1] test','base','["*"]','[]','now','human')`,
		`INSERT INTO ticket(id,title,body,epoch,owns,status,owner,claim,spec_read,done_ref,done_head_sha,done_spec_version,done_family,updated_at) VALUES('T-1','test','test',1,'["S-1"]','done','worker-1',1,1,'branch','head',1,'claude','now')`,
		`INSERT INTO assignment(ticket,claim,owner,base_sha,at) VALUES('T-1',1,'worker-1','base','now')`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"review", "request", "T-1", "--head", "head", "--round", "1", "--lens", "seams", "--lens", "stress"}
	if got := f.run(t, "dispatcher", 0, args...); !strings.Contains(got, "RS-1 RV-1 RV-2") {
		t.Fatal(got)
	}
	if got := f.run(t, "dispatcher", 0, args...); !strings.Contains(got, "RS-1 RV-1 RV-2") {
		t.Fatal(got)
	}
	if got := cliValue(t, db, "SELECT lens FROM review_request WHERE id='RV-1'"); got != "seams" {
		t.Fatal(got)
	}
	if _, err := db.Exec("UPDATE review_request SET state='assigned',reviewer='claude-r',review_claim=2 WHERE id='RV-1'"); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(f.repo, "verdict.toml")
	if err := os.WriteFile(file, []byte("none=true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "claude-r", 3, "review", "post", "RV-1", "--claim", "1", "--file", file)
	f.run(t, "claude-r", 0, "review", "post", "RV-1", "--claim", "2", "--file", file)
	for _, actor := range []string{"", "dispatcher", "worker-1", "claude-r"} {
		if got := f.run(t, actor, 0, "review", "show", "RV-1"); !strings.Contains(got, "none=true") || !strings.Contains(got, "base: base") {
			t.Fatal(got)
		}
	}
	f.run(t, "dispatcher", 3, "review", "waive", "RS-1", "--family", "openai", "--reason", "offline")
	f.run(t, "", 0, "review", "waive", "RS-1", "--family", "openai", "--reason", "offline")
	file = filepath.Join(f.repo, "record.toml")
	if err := os.WriteFile(file, []byte("families=['claude']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	record := []string{"review", "T-1", "--claim", "1", "--spec-version", "1", "--head", "head", "--round", "1", "--file", file}
	f.run(t, "dispatcher", 0, record...)
	if got := f.run(t, "dispatcher", 0, record...); !strings.Contains(got, "no-op") {
		t.Fatal(got)
	}
	f.run(t, "dispatcher", 0, "review", "request", "T-1", "--head", "head", "--round", "2", "--per-family", "1")
	f.run(t, "", 0, "review", "cancel", "RS-2")
	if got := cliValue(t, db, "SELECT state FROM review_set WHERE id='RS-2'"); got != "cancelled" {
		t.Fatal(got)
	}
}
func TestReviewRequestSubprocessCLI(t *testing.T) {
	f := newCLIFixture(t)
	initCLIStoreAsHuman(t, f)
	if got := f.run(t, "dispatcher", 3, "review", "request", "T-1", "--head", "head", "--round", "1"); !strings.Contains(got, "no reviewers configured") {
		t.Fatal(got)
	}
	if got := f.run(t, "", 3, specReviewCLIArgs("HEAD")...); !strings.Contains(got, "no reviewers configured") {
		t.Fatal(got)
	}
}
func TestReviewSubcommandUsage(t *testing.T) {
	for _, args := range [][]string{
		{"review", "request", "--round", "1"},
		{"review", "request", "T-1", "--round", "1"},
		{"review", "request", "T-1", "--head", "x"},
		{"review", "request", "T-1", "--head", "x", "--spec", "docs/design/x/spec.md", "--round", "1"},
		{"review", "request", "--spec", "docs/design/x/spec.md", "--round", "1"},
		{"review", "post", "RV-1", "--file", "x"},
		{"review", "waive", "RS-1", "--family", "openai"},
		{"review", "cancel"},
	} {
		var out, stderr strings.Builder
		if code := run(args, &out, &stderr); code != ExitUsage {
			t.Fatalf("%v code=%d: %s", args, code, &stderr)
		}
	}
	for _, name := range []string{"request", "post", "show", "waive", "cancel"} {
		var out, stderr strings.Builder
		if code := run([]string{"review", name, "--help"}, &out, &stderr); code != 0 || !strings.Contains(out.String(), "jax review "+name) {
			t.Fatalf("%s %d %s %s", name, code, &out, &stderr)
		}
	}
}

func TestReviewRequestGlobalRIDBeforeSubcommand(t *testing.T) {
	f := newCLIFixture(t)
	initCLIStoreAsHuman(t, f)
	if got := f.run(t, "dispatcher", 3, "review", "--rid", "request-id", "request", "T-1", "--head", "head", "--round", "1"); !strings.Contains(got, "no reviewers configured") {
		t.Fatal(got)
	}
	if got := f.run(t, "dispatcher", 3, "review", "--rid=request-id", "request", "T-1", "--head", "head", "--round", "1"); !strings.Contains(got, "already applied:") {
		t.Fatal(got)
	}
}

func specReviewCLI(t *testing.T) (cliFixture, string) {
	t.Helper()
	f := newCLIFixture(t)
	config := `runtime='fake'
test_clock=true
[[agent]]
name='architect'
role='architect'
[[agent]]
name='c-r'
role='reviewer'
family='claude'
[[agent]]
name='o-r'
role='reviewer'
family='openai'
`
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	remote := t.TempDir()
	reviewGitCLI(t, remote, "init", "--bare", "-q")
	reviewGitCLI(t, f.repo, "remote", "add", "origin", remote)
	reviewGitCLI(t, f.repo, "push", "-q", "origin", "HEAD:refs/heads/jax/idea-idea")
	initCLIStoreAsHuman(t, f)
	return f, remote
}
func reviewGitCLI(t *testing.T, repo string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
func specReviewCLIArgs(commit string) []string {
	return []string{"review", "request", "--spec", "docs/design/idea/spec.md", "--commit", commit, "--round", "1"}
}
func TestSpecReviewFetchDoesNotLockStore(t *testing.T) {
	f, _ := specReviewCLI(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	entered := filepath.Join(dir, "entered")
	release := filepath.Join(dir, "release")
	script := `#!/bin/sh
for arg in "$@"; do
 if [ "$arg" = fetch ]; then
  : > "$JAX_FETCH_ENTERED"
  while [ ! -e "$JAX_FETCH_RELEASE" ]; do sleep 0.01; done
 fi
done
exec "$JAX_REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.binary, specReviewCLIArgs("HEAD")...)
	cmd.Dir = f.repo
	cmd.WaitDelay = time.Second
	for _, entry := range f.env {
		if !strings.HasPrefix(entry, "PATH=") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "JAX_AGENT=architect", "JAX_REAL_GIT="+realGit, "JAX_FETCH_ENTERED="+entered, "JAX_FETCH_RELEASE="+release)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	finished := make(chan struct{})
	var commandErr error
	go func() {
		commandErr = cmd.Wait()
		close(finished)
	}()
	defer func() {
		os.WriteFile(release, nil, 0600)
		cancel()
		<-finished
	}()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	waiting := true
	for waiting {
		select {
		case <-finished:
			t.Fatalf("request exited before fetch: %v: %s", commandErr, &output)
		case <-deadline.C:
			t.Fatal("fetch did not start")
		case <-ticker.C:
			if _, err := os.Stat(entered); err == nil {
				waiting = false
			}
		}
	}
	db := f.database(t)
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA busy_timeout=100"); err != nil {
		t.Fatal(err)
	}
	writer := store.Store{DB: db}
	_, writeErr := writer.Write(context.Background(), store.Request{Actor: "human/terminal", Command: "test concurrent writer"}, func(tx *store.Tx) (string, error) {
		_, err := tx.Exec("INSERT INTO kv(key,value) VALUES('concurrent_writer','applied')")
		return "applied", err
	})
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	<-finished
	if commandErr != nil {
		t.Fatalf("request: %v: %s", commandErr, &output)
	}
	if writeErr != nil {
		t.Fatalf("writer blocked during review fetch: %v", writeErr)
	}
	if got := cliValue(t, db, "SELECT value FROM kv WHERE key='concurrent_writer'"); got != "applied" {
		t.Fatal(got)
	}
}
func TestSpecReviewFetchErrorIsReported(t *testing.T) {
	f, _ := specReviewCLI(t)
	badOrigin := filepath.Join(t.TempDir(), "missing-origin")
	reviewGitCLI(t, f.repo, "remote", "set-url", "origin", badOrigin)
	got := f.run(t, "architect", 1, specReviewCLIArgs("HEAD")...)
	if !strings.Contains(got, "fetch") || !strings.Contains(got, badOrigin) || strings.Contains(got, "commit not pushed") {
		t.Fatal(got)
	}
	if got := f.run(t, "c-r", 3, specReviewCLIArgs("HEAD")...); !strings.Contains(got, "not allowed for c-r") {
		t.Fatal(got)
	}
}

func TestSpecReviewRejectsUnpushedCommit(t *testing.T) {
	for _, state := range []string{"missing branch", "deleted branch", "local commit"} {
		t.Run(state, func(t *testing.T) {
			f, remote := specReviewCLI(t)
			if state == "local commit" {
				reviewGitCLI(t, f.repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "local change")
			} else {
				reviewGitCLI(t, remote, "update-ref", "-d", "refs/heads/jax/idea-idea")
				if state == "missing branch" {
					reviewGitCLI(t, f.repo, "update-ref", "-d", "refs/remotes/origin/jax/idea-idea")
				}
			}
			if got := f.run(t, "architect", 3, specReviewCLIArgs("HEAD")...); got != "rejected:commit not pushed to jax/idea-idea" {
				t.Fatal(got)
			}
			if got := cliValue(t, f.database(t), "SELECT count(*) FROM review_set"); got != "0" {
				t.Fatal("rejected request created a set")
			}
		})
	}
}

func TestSpecReviewStoresResolvedCommit(t *testing.T) {
	for _, commit := range []string{"HEAD", "branch", "abbreviated"} {
		t.Run(commit, func(t *testing.T) {
			f, _ := specReviewCLI(t)
			head := reviewGitCLI(t, f.repo, "rev-parse", "HEAD")
			input := commit
			if commit == "branch" {
				input = "review-head"
				reviewGitCLI(t, f.repo, "branch", input)
			}
			if commit == "abbreviated" {
				input = head[:12]
			}
			f.run(t, "architect", 0, specReviewCLIArgs(input)...)
			db := f.database(t)
			if got := cliValue(t, db, "SELECT head_sha FROM review_set WHERE id='RS-1'"); got != head {
				t.Fatalf("head_sha=%s want %s", got, head)
			}
		})
	}
}
