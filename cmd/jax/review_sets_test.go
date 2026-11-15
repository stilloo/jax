package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
	f.run(t, "dispatcher", 0, "list")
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
	if got := f.run(t, "dispatcher", 3, "review", "request", "T-1", "--head", "head", "--round", "1"); !strings.Contains(got, "no reviewers configured") {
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
	if got := f.run(t, "dispatcher", 3, "review", "--rid", "request-id", "request", "T-1", "--head", "head", "--round", "1"); !strings.Contains(got, "no reviewers configured") {
		t.Fatal(got)
	}
	if got := f.run(t, "dispatcher", 3, "review", "--rid=request-id", "request", "T-1", "--head", "head", "--round", "1"); !strings.Contains(got, "already applied:") {
		t.Fatal(got)
	}
}
