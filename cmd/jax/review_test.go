package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReviewReadyCLI(t *testing.T) {
	f := passFixture(t)
	db := f.database(t)
	configPath := filepath.Join(f.home, "config.toml")
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	config = []byte(strings.Replace(string(config), "name='worker-1'\nrole='worker'\n", "name='worker-1'\nrole='worker'\nfamily='claude'\n", 1))
	if err := os.WriteFile(configPath, config, 0600); err != nil {
		t.Fatal(err)
	}
	handle := cliValue(t, db, "SELECT handle FROM agent WHERE name='worker-1'")
	cmd := exec.Command(filepath.Join(filepath.Dir(f.binary), "jax-runtime-fake"), "stop")
	cmd.Env = f.env
	cmd.Stdin = strings.NewReader(fmt.Sprintf(`{"handle":%q}`, handle))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("stop: %v %s", err, out)
	}
	f.run(t, "timer", 0, "pass")
	if got := cliValue(t, db, "SELECT family||'/'||spawn_gen FROM agent WHERE name='worker-1'"); got != "claude/1" {
		t.Fatalf("spawn=%s", got)
	}
	config = []byte(strings.Replace(string(config), "family='claude'", "family='openai'", 1))
	if err := os.WriteFile(configPath, config, 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "worker-1", 0, "req", "start", "T-1", "--claim", "1")
	head := gitCLI(t, f.repo, "rev-parse", "HEAD")
	f.run(t, "worker-1", 0, "req", "done", "T-1", "--claim", "1", "--ref", "17", "--sha", head)
	gitCLI(t, f.repo, "push", "-q", "origin", head+":refs/heads/jax/T-1-c1")
	if got := cliValue(t, db, "SELECT done_family FROM ticket WHERE id='T-1'"); got != "claude" {
		t.Fatalf("done used config family=%s", got)
	}
	file := filepath.Join(f.repo, "review.toml")
	if err := os.WriteFile(file, []byte("families=['openai']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"review", "T-1", "--claim", "1", "--spec-version", "1", "--head", head, "--round", "1", "--file", file}
	if got := f.run(t, "dispatcher", 0, append(args, "--rid", "review-one")...); got != "accepted" {
		t.Fatalf("review=%s", got)
	}
	if got := f.run(t, "dispatcher", 0, args...); got != "no-op" {
		t.Fatalf("content retry=%s", got)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if got := f.run(t, "dispatcher", 0, append(args, "--rid", "review-one")...); got != "already applied: accepted" {
		t.Fatalf("RID replay=%s", got)
	}
	ghState(t, f, `{"17":{"branch":"jax/T-1-c1","state":"OPEN","body":"Original body","checks":"SUCCESS","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN"}}`)
	stores, _ := filepath.Glob(filepath.Join(f.home, "stores", "*", "jax.db"))
	kick := filepath.Join(filepath.Dir(stores[0]), "pass.kick")
	os.Remove(kick)
	for i := 0; i < 2; i++ {
		if out := f.run(t, "worker-1", 0, "ready", "T-1"); strings.Count(out, "PASS ") != 6 {
			t.Fatalf("ready=%s", out)
		}
	}
	if _, err := os.Stat(kick); err != nil {
		t.Fatalf("a passing gate did not kick the pass: %v", err)
	}
	var digest struct {
		Ready []struct {
			Ticket, Head string
			PR           int
		} `json:"ready_prs"`
	}
	if err := json.Unmarshal([]byte(f.run(t, "", 0, "needs-you", "--json")), &digest); err != nil || len(digest.Ready) != 1 || digest.Ready[0].Ticket != "T-1" || digest.Ready[0].Head != head {
		t.Fatalf("ready list=%+v %v", digest, err)
	}
	paths, _ := filepath.Glob(filepath.Join(f.home, "stores", "*", "jax.db"))
	worktree := filepath.Join(f.home, "worktrees", filepath.Base(filepath.Dir(paths[0])), "T-1-c1")
	gitCLI(t, worktree, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "babysitting change")
	gitCLI(t, worktree, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
	next := gitCLI(t, worktree, "rev-parse", "HEAD")
	os.Remove(kick)
	if out := f.run(t, "", 3, "ready", "T-1"); !strings.Contains(out, "FAIL 2 ") || !strings.Contains(out, "PASS 4 ") {
		t.Fatalf("push gate=%s", out)
	}
	if _, err := os.Stat(kick); !os.IsNotExist(err) {
		t.Fatalf("a failing gate kicked the pass: %v", err)
	}
	f.run(t, "worker-1", 0, "req", "done", "T-1", "--claim", "1", "--ref", "17", "--sha", next)
	if out := f.run(t, "", 0, "ready", "T-1"); !strings.Contains(out, "1 commits since review") || !strings.Contains(out, "PASS 5 ") {
		t.Fatalf("accepted review invalidated by push=%s", out)
	}
	if err := os.WriteFile(file, []byte("families=['claude']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "dispatcher", 0, "review", "T-1", "--claim", "1", "--spec-version", "1", "--head", next, "--round", "2", "--file", file)
	if out := f.run(t, "", 3, "ready", "T-1"); !strings.Contains(out, "FAIL 5 ") || strings.Count(out, "FAIL ") != 1 {
		t.Fatalf("spawn family guard=%s", out)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='request' AND command='ready'"); got != "0" {
		t.Fatalf("ready wrote requests=%s", got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='gate'"); got != "5" {
		t.Fatalf("gate rows=%s", got)
	}
	for _, entry := range f.env {
		if strings.HasPrefix(entry, "JAX_FAKE_GH=") {
			data, err := os.ReadFile(filepath.Join(strings.TrimPrefix(entry, "JAX_FAKE_GH="), "prs.json"))
			if err != nil {
				t.Fatal(err)
			}
			var state map[string]json.RawMessage
			json.Unmarshal(data, &state)
			var saved struct{ Body string }
			json.Unmarshal(state["17"], &saved)
			if strings.Count(saved.Body, "Produced by jax, ticket T-1, spec v1") != 1 {
				t.Fatalf("duplicate provenance=%q", saved.Body)
			}
		}
	}
}
func TestReviewWaiverCLI(t *testing.T) {
	f := passFixture(t)
	head := doneCLI(t, f, "T-1", "worker-1", 17)
	db := f.database(t)
	file := filepath.Join(f.repo, "review.toml")
	text := "families=['openai']\n[[finding]]\nseverity='high'\nstate='waived'\nreason='Human ruling'\n"
	if err := os.WriteFile(file, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"review", "T-1", "--claim", "1", "--spec-version", "1", "--head", head, "--round", "1", "--file", file}
	f.run(t, "dispatcher", 3, args...)
	f.run(t, "", 0, args...)
	f.run(t, "worker-1", 3, args...)
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE command='review' AND kind='violation'"); got != "0" {
		t.Fatalf("human waiver violation=%s", got)
	}
}
func TestReviewStallCLI(t *testing.T) {
	f := passFixture(t)
	head := doneCLI(t, f, "T-1", "worker-1", 17)
	db := f.database(t)
	file := filepath.Join(f.repo, "review.toml")
	if err := os.WriteFile(file, []byte("families=['openai']\n[[finding]]\nid='F-1'\nseverity='medium'\nstate='open'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for round := 1; round <= 3; round++ {
		out := f.run(t, "dispatcher", 0, "review", "T-1", "--claim", "1", "--spec-version", "1", "--head", head, "--round", fmt.Sprint(round), "--file", file)
		if round < 3 && !strings.Contains(out, fmt.Sprintf("round %d of backstop 8", round)) {
			t.Fatalf("continue=%s", out)
		}
		if round == 3 && out != "stalled" {
			t.Fatalf("stall=%s", out)
		}
	}
	if got := cliValue(t, db, "SELECT status||'/'||done_head_sha FROM ticket WHERE id='T-1'"); got != "blocked/"+head {
		t.Fatalf("stalled fields=%s", got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM outbox WHERE text='review of T-1 stalled; stop work on T-1' AND delivered_at IS NOT NULL"); got != "1" {
		t.Fatalf("stall delivery=%s", got)
	}
	f.run(t, "dispatcher", 3, "review", "T-1", "--claim", "1", "--spec-version", "1", "--head", head, "--round", "4", "--file", file)
	if out := f.run(t, "dispatcher", 0, "review", "T-1", "--claim", "1", "--spec-version", "1", "--head", head, "--round", "3", "--file", file); out != "no-op" {
		t.Fatalf("stall retry=%s", out)
	}
}
