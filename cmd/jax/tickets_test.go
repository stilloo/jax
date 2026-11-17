package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/contract"
)

func gitCLI(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
func attachCLIOrigin(t *testing.T, f cliFixture) string {
	t.Helper()
	origin := t.TempDir()
	gitCLI(t, origin, "init", "--bare", "-q")
	gitCLI(t, f.repo, "remote", "add", "origin", origin)
	gitCLI(t, f.repo, "push", "-qu", "origin", "HEAD")
	gitCLI(t, origin, "symbolic-ref", "HEAD", "refs/heads/"+gitCLI(t, f.repo, "symbolic-ref", "--short", "HEAD"))
	return origin
}

func liveCLIFixture(t *testing.T) (cliFixture, string) {
	t.Helper()
	f := newCLIFixture(t)
	fake := filepath.Join(filepath.Dir(f.binary), "jax-runtime-fake")
	if out, err := exec.Command("go", "build", "-o", fake, "../jax-runtime-fake").CombinedOutput(); err != nil {
		t.Fatalf("fake build: %v: %s", err, out)
	}
	attachCLIOrigin(t, f)
	config := filepath.Join(f.home, "config.toml")
	file, err := os.OpenFile(config, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("[[agent]]\nname='worker-2'\nrole='worker'\nfamily='openai'\n"); err != nil {
		t.Fatal(err)
	}
	file.Close()
	spec := filepath.Join(f.repo, "spec.md")
	if err := os.WriteFile(spec, []byte("[S-1] One\n[S-2] Two\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "spec", "freeze", spec)
	paths, err := filepath.Glob(filepath.Join(f.home, "stores", "*", "jax.db"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("stores=%v, %v", paths, err)
	}
	key := filepath.Base(filepath.Dir(paths[0]))
	fakeDir := t.TempDir()
	f.env = append(f.env, "JAX_FAKE_DIR="+fakeDir, "JAX_FAKE_KEY="+key, "PATH="+filepath.Dir(f.binary)+string(os.PathListSeparator)+os.Getenv("PATH"))
	tickets := filepath.Join(f.repo, "tickets.toml")
	text := "[[ticket]]\nid='T-1'\ntitle='One'\nbody='one'\nowns=['S-1']\n[[ticket]]\nid='T-2'\ntitle='Two'\nbody='two'\nowns=['S-2']\n"
	if err := os.WriteFile(tickets, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "ticket", "add", tickets)
	db := f.database(t)
	for _, name := range []string{"worker-1", "worker-2"} {
		home := filepath.Join(f.home, "homes", key, name)
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		full := "jax-" + key + "-" + name + "-g0"
		req, _ := json.Marshal(contract.SpawnReq{Name: full, Cwd: home, Argv: []string{"scripted-worker"}})
		cmd := exec.Command(fake, "spawn")
		cmd.Env = f.env
		cmd.Stdin = bytes.NewReader(req)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("spawn: %v: %s", err, out)
		}
		if _, err := db.Exec("INSERT INTO agent(name,handle,family) VALUES(?,?,?)", name, full, "claude"); err != nil {
			t.Fatal(err)
		}
	}
	return f, key
}
func fakeDirCLI(f cliFixture) string {
	for _, entry := range f.env {
		if strings.HasPrefix(entry, "JAX_FAKE_DIR=") {
			return strings.TrimPrefix(entry, "JAX_FAKE_DIR=")
		}
	}
	return ""
}
func TestTicketAssignmentCLI(t *testing.T) {
	f, key := liveCLIFixture(t)
	fakeDir := fakeDirCLI(f)
	scenario := `[[agent.worker-1.step]]
on='T-1 assigned'
cd='{worktree T-1 1}'
run=[['git','rev-parse','HEAD'],['jax','req','start','T-1','--claim','1']]
exit=[0,0]
[[agent.worker-2.step]]
on='T-1 assigned'
cd='{worktree T-1 2}'
run=[['jax','req','start','T-1','--claim','2']]
`
	if err := os.WriteFile(filepath.Join(fakeDir, "scenario.toml"), []byte(scenario), 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "--rid", "assign-one", "assign", "T-1", "worker-1")
	db := f.database(t)
	worktree1 := filepath.Join(f.home, "worktrees", key, "T-1-c1")
	if got := cliValue(t, db, "SELECT count(*) FROM ticket WHERE id='T-1' AND status='in_progress' AND owner='worker-1' AND claim=1"); got != "1" {
		t.Fatal("scripted worker did not start")
	}
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='violation' AND command='assign'"); got != "1" {
		t.Fatalf("assignment violations=%s", got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='violation' AND command='ticket add'"); got != "1" {
		t.Fatalf("ticket violations=%s", got)
	}
	if _, err := os.Stat(filepath.Join(worktree1, ".git")); err != nil {
		t.Fatal("worktree missing before scripted commands")
	}
	log, err := os.ReadFile(filepath.Join(fakeDir, "log.jsonl"))
	if err != nil || !bytes.Contains(log, []byte("rev-parse")) || !bytes.Contains(log, []byte("req")) {
		t.Fatalf("scenario order log=%s, %v", log, err)
	}
	if err := os.WriteFile(filepath.Join(worktree1, "first.txt"), []byte("first push"), 0600); err != nil {
		t.Fatal(err)
	}
	gitCLI(t, worktree1, "add", "first.txt")
	gitCLI(t, worktree1, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "-qm", "first push")
	gitCLI(t, worktree1, "push", "-q", "origin", "HEAD")
	firstHead := gitCLI(t, worktree1, "rev-parse", "HEAD")
	f.run(t, "", 0, "assign", "T-1", "worker-2")
	worktree2 := filepath.Join(f.home, "worktrees", key, "T-1-c2")
	if got := cliValue(t, db, "SELECT base_sha FROM assignment WHERE ticket='T-1' AND claim=2"); got != firstHead {
		t.Fatalf("claim base=%s want %s", got, firstHead)
	}
	if got := gitCLI(t, worktree2, "rev-parse", "HEAD"); got != firstHead {
		t.Fatalf("claim worktree head=%s", got)
	}
	if got := cliValue(t, db, "SELECT stop_for FROM agent WHERE name='worker-1'"); got != "T-1/c1:lost" {
		t.Fatalf("old owner stop=%s", got)
	}
	if err := os.WriteFile(filepath.Join(worktree1, "late.txt"), []byte("late old-claim push"), 0600); err != nil {
		t.Fatal(err)
	}
	gitCLI(t, worktree1, "add", "late.txt")
	gitCLI(t, worktree1, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "-qm", "late push")
	gitCLI(t, worktree1, "push", "-q", "origin", "HEAD")
	late := gitCLI(t, worktree1, "rev-parse", "HEAD")
	if late == firstHead {
		t.Fatal("late commit was not created")
	}
	if got := gitCLI(t, worktree2, "rev-parse", "HEAD"); got != firstHead {
		t.Fatal("late old-claim push leaked into new claim")
	}
	if _, err := os.Stat(filepath.Join(worktree2, "first.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(worktree2, "late.txt")); !os.IsNotExist(err) {
		t.Fatal("new claim contains late push")
	}
	f.runAt(t, worktree1, "worker-2", 3, "req", "done", "T-1", "--claim", "1", "--sha", late, "--ref", "42")
	if got := cliValue(t, db, "SELECT count(*) FROM ticket WHERE id='T-1' AND owner='worker-2' AND claim=2 AND status='in_progress'"); got != "1" {
		t.Fatal("old claim request changed new claim")
	}
	f.runAt(t, worktree2, "worker-1", 0, "req", "done", "T-1", "--claim", "2", "--sha", firstHead, "--ref", "43")
	if got := cliValue(t, db, "SELECT done_family FROM ticket WHERE id='T-1'"); got != "claude" {
		t.Fatalf("spawn-time family=%s", got)
	}
	patchPath := filepath.Join(f.repo, "amendment.patch")
	patch := "--- a/spec.md\n+++ b/spec.md\n@@ -1,2 +1,2 @@\n [S-1] One\n-[S-2] Two\n+[S-2] Changed\n"
	if err := os.WriteFile(patchPath, []byte(patch), 0600); err != nil {
		t.Fatal(err)
	}
	proposal := f.run(t, "worker-2", 0, "spec", "propose", "--patch", patchPath, "--tickets", "T-2", "amend other ticket")
	f.run(t, "", 0, "spec", "accept", proposal)
	if out := f.runAt(t, worktree2, "", 0, "req", "done", "T-1", "--claim", "2", "--sha", firstHead, "--ref", "43"); out != "no-op" {
		t.Fatalf("done retry=%s", out)
	}
	f.runAt(t, worktree2, "", 0, "req", "reread", "T-1", "--claim", "2", "--version", "2")
	f.runAt(t, worktree2, "", 0, "req", "needs-user", "T-1", "--claim", "2", "Which?", "--urgent", "--option", "A", "--option", "B")
	if got := cliValue(t, db, "SELECT count(*) FROM item WHERE kind='question' AND body=? AND urgent=1 AND spec_version=2 AND created_by='worker-2'", "Which?\n1. A\n2. B"); got != "1" {
		t.Fatal("CLI question flags were not preserved")
	}
	gitCLI(t, f.repo, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing-origin"))
	if out := f.run(t, "", 0, "assign", "T-1", "worker-2"); out != "no-op" {
		t.Fatalf("same-owner retry=%q", out)
	}
	if out := f.run(t, "", 0, "--rid", "assign-one", "assign", "T-1", "worker-1"); out != "already applied: applied" {
		t.Fatalf("request replay depended on origin: %q", out)
	}
}
func TestAssignmentSideEffectWarningsCLI(t *testing.T) {
	f, key := liveCLIFixture(t)
	path := filepath.Join(f.home, "worktrees", key, "T-1-c1")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	out := f.run(t, "", 0, "assign", "T-1", "worker-1")
	if !strings.Contains(out, "warning: worktree") || len(strings.Split(out, "\n")) != 2 {
		t.Fatalf("worktree warning=%q", out)
	}
	db := f.database(t)
	if got := cliValue(t, db, "SELECT status FROM ticket WHERE id='T-1'"); got != "assigned" {
		t.Fatal("worktree failure rolled back request")
	}
	if err := os.WriteFile(filepath.Join(fakeDirCLI(f), "scenario.toml"), []byte("[[agent.worker-2.step]]\non='not this doorbell'\nrun=[]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out = f.run(t, "", 0, "assign", "T-2", "worker-2")
	if !strings.Contains(out, "warning: outbox") || len(strings.Split(out, "\n")) != 2 {
		t.Fatalf("doorbell warning=%q", out)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM outbox WHERE agent='worker-2' AND attempts=1 AND delivered_at IS NULL"); got != "1" {
		t.Fatal("failed doorbell was not kept pending")
	}
}

func TestAgentHomeCLI(t *testing.T) {
	f, key := liveCLIFixture(t)
	dispatcherHome := filepath.Join(f.home, "homes", key, "dispatcher")
	if err := os.MkdirAll(dispatcherHome, 0700); err != nil {
		t.Fatal(err)
	}
	scenario := `[[agent.worker-1.step]]
on='T-1 assigned'
run=[['jax','req','start','T-1','--claim','1'],['jax','req','needs-user','T-1','--claim','1','Question from home']]
`
	if err := os.WriteFile(filepath.Join(fakeDirCLI(f), "scenario.toml"), []byte(scenario), 0600); err != nil {
		t.Fatal(err)
	}
	f.runAt(t, dispatcherHome, "worker-2", 0, "assign", "T-1", "worker-1")
	db := f.database(t)
	if got := cliValue(t, db, "SELECT status FROM ticket WHERE id='T-1'"); got != "needs_user" {
		t.Fatalf("home scenario status=%s", got)
	}
	if got := cliValue(t, db, "SELECT created_by FROM item WHERE body='Question from home'"); got != "worker-1" {
		t.Fatalf("home actor=%s", got)
	}
	if got := cliValue(t, db, "SELECT actor FROM log WHERE command='assign' AND kind='request'"); got != "dispatcher" {
		t.Fatalf("dispatcher-home actor=%s", got)
	}
}
