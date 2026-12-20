package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSchedulerPoolCLI(t *testing.T) {
	f := newCLIFixture(t)
	path := filepath.Join(f.home, "config.toml")
	config, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	config = append(config, []byte("[[agent]]\nname='worker-2'\nrole='worker'\ncli=['scripted-worker']\npool=true\n[[agent]]\nname='planner'\nrole='scheduler'\ncli=['scripted-scheduler']\n")...)
	if err := os.WriteFile(path, config, 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "list")
	db := f.database(t)
	for _, query := range []string{
		`INSERT INTO spec(version,text,basis_commit,affects,reserved,created_at,actor) VALUES(1,'[S-1] test','base','["*"]','[]','now','human')`,
		`INSERT INTO ticket(id,title,body,epoch,owns,status,spec_read,updated_at) VALUES('T-1','test','test',1,'["S-1"]','open',1,'now')`,
		`INSERT INTO agent(name,desired) VALUES('worker-2','stopped')`,
		`INSERT INTO kv(key,value) VALUES('schedule_mode','agent'),('stopped_by:worker-2','pool')`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	if out := f.run(t, "planner", 0, "start", "worker-2"); out != "applied" {
		t.Fatal(out)
	}
	if out := f.run(t, "planner", 0, "stop", "worker-2"); out != "applied" {
		t.Fatal(out)
	}
	if got := cliValue(t, db, "SELECT value FROM kv WHERE key='stopped_by:worker-2'"); got != "scheduler" {
		t.Fatal(got)
	}
	if out := f.run(t, "planner", 3, "stop", "worker-1"); !strings.Contains(out, "not allowed for planner") {
		t.Fatal(out)
	}
	if _, err := db.Exec("UPDATE ticket SET status='assigned',owner='worker-2',claim=1 WHERE id='T-1'"); err != nil {
		t.Fatal(err)
	}
	if out := f.run(t, "planner", 3, "stop", "worker-2"); !strings.Contains(out, "worker-2 owns T-1; reassign it first") {
		t.Fatal(out)
	}
	f.run(t, "", 0, "stop", "worker-2")
	if got := cliValue(t, db, "SELECT value FROM kv WHERE key='stopped_by:worker-2'"); got != "human" {
		t.Fatal(got)
	}
	if out := f.run(t, "planner", 3, "start", "worker-2"); !strings.Contains(out, "was stopped by the human") {
		t.Fatal(out)
	}
	if _, err := db.Exec("UPDATE kv SET value='pass' WHERE key='schedule_mode'"); err != nil {
		t.Fatal(err)
	}
	if out := f.run(t, "planner", 3, "start", "worker-2"); !strings.Contains(out, "not allowed for planner") {
		t.Fatal(out)
	}
	// A human start clears an exited observation only after the handle is gone.
	if _, err := db.Exec("UPDATE agent SET handle=NULL,last_state='exited' WHERE name='worker-2'"); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "start", "worker-2")
	if got := cliValue(t, db, "SELECT COALESCE(last_state,'') FROM agent WHERE name='worker-2'"); got != "" {
		t.Fatal(got)
	}
	if _, err := db.Exec("UPDATE agent SET handle='live',last_state='exited' WHERE name='worker-2'"); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "start", "worker-2")
	if got := cliValue(t, db, "SELECT handle||':'||last_state FROM agent WHERE name='worker-2'"); got != "live:exited" {
		t.Fatal(got)
	}
}
