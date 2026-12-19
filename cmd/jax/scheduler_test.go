package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSchedulerReviewShowCLI(t *testing.T) {
	f := newCLIFixture(t)
	path := filepath.Join(f.home, "config.toml")
	config, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	config = append(config, []byte("[[agent]]\nname='planner'\nrole='scheduler'\n[[agent]]\nname='reviewer-a'\nrole='reviewer'\nfamily='claude'\n[[agent]]\nname='reviewer-b'\nrole='reviewer'\nfamily='openai'\n")...)
	if err := os.WriteFile(path, config, 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "list")
	db := f.database(t)
	for _, query := range []string{
		`INSERT INTO spec(version,text,basis_commit,affects,reserved,created_at,actor) VALUES(1,'[S-1] test','base','["*"]','[]','now','human')`,
		`INSERT INTO ticket(id,title,body,epoch,owns,status,owner,claim,spec_read,done_ref,done_head_sha,done_spec_version,done_family,updated_at) VALUES('T-1','test','test',1,'["S-1"]','done','worker-1',1,1,'branch','head',1,'claude','now')`,
		`INSERT INTO assignment(ticket,claim,owner,base_sha,at) VALUES('T-1',1,'worker-1','base','now')`,
		`INSERT INTO kv(key,value) VALUES('schedule_mode','agent')`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	f.run(t, "dispatcher", 0, "review", "request", "T-1", "--head", "head", "--round", "1")
	if got := f.run(t, "planner", 0, "review", "show", "RS-1"); !strings.Contains(got, "RS-1") || !strings.Contains(got, "T-1") {
		t.Fatal(got)
	}
	if _, err := db.Exec("UPDATE kv SET value='pass' WHERE key='schedule_mode'"); err != nil {
		t.Fatal(err)
	}
	if got := f.run(t, "planner", 3, "review", "show", "RS-1"); !strings.Contains(got, "not allowed for planner") {
		t.Fatal(got)
	}
}
