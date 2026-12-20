package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEarlyReviewCLI(t *testing.T) {
	f := newCLIFixture(t)
	config := `runtime='fake'
test_clock=true
[[agent]]
name='dispatcher'
role='dispatcher'
[[agent]]
name='worker-1'
role='worker'
family='claude'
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
	remote := t.TempDir()
	reviewGitCLI(t, remote, "init", "--bare", "-q")
	reviewGitCLI(t, f.repo, "remote", "add", "origin", remote)
	base := reviewGitCLI(t, f.repo, "rev-parse", "HEAD")
	reviewGitCLI(t, f.repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "change")
	head := reviewGitCLI(t, f.repo, "rev-parse", "HEAD")
	reviewGitCLI(t, f.repo, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
	f.run(t, "dispatcher", 0, "list")
	db := f.database(t)
	for _, query := range []string{
		`INSERT INTO spec(version,text,basis_commit,affects,reserved,created_at,actor) VALUES(1,'[S-1] test','base','["*"]','[]','now','human')`,
		`INSERT INTO ticket(id,title,body,epoch,owns,status,owner,claim,spec_read,updated_at) VALUES('T-1','test','test',1,'["S-1"]','in_progress','worker-1',1,1,'now')`,
		`INSERT INTO agent(name,family) VALUES('worker-1','claude')`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("INSERT INTO assignment(ticket,claim,owner,base_sha,at) VALUES('T-1',1,'worker-1',?,'now')", base); err != nil {
		t.Fatal(err)
	}
	args := []string{"review", "early", "T-1", "--rid", "early-cli"}
	if got := f.run(t, "worker-1", 0, args...); got != "RS-1 RV-1" {
		t.Fatal(got)
	}
	if got := f.run(t, "worker-1", 0, args...); got != "already applied: RS-1 RV-1" {
		t.Fatal(got)
	}
	if got := cliValue(t, db, "SELECT family FROM review_request WHERE id='RV-1'"); got != "openai" {
		t.Fatal(got)
	}
	if got := cliValue(t, db, "SELECT head_sha FROM review_set WHERE id='RS-1'"); got != head {
		t.Fatal(got)
	}
	if got := f.run(t, "worker-1", 3, "review", "early", "T-1"); got != "rejected:early review RS-1 of T-1 is still open" {
		t.Fatal(got)
	}
	if got := f.run(t, "dispatcher", 3, "review", "early", "T-1"); got != "rejected:not allowed for dispatcher" {
		t.Fatal(got)
	}
	if got := f.run(t, "worker-1", 0, "review", "show", "RS-1"); !strings.Contains(got, "round: 0 (early, advisory)") {
		t.Fatal(got)
	}
	f.run(t, "worker-1", 5, "review", "early")
	if got := f.run(t, "worker-1", 0, "review", "early", "--help"); !strings.Contains(got, "-family") {
		t.Fatal(got)
	}
	f.run(t, "", 0, "review", "cancel", "RS-1")
	if got := f.run(t, "worker-1", 0, "review", "early", "T-1", "--family", "claude"); got != "RS-2 RV-2" {
		t.Fatal(got)
	}
	if got := cliValue(t, db, "SELECT family FROM review_request WHERE id='RV-2'"); got != "claude" {
		t.Fatal(got)
	}
}
