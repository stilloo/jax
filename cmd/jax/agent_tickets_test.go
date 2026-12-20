package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentTicketsCLI(t *testing.T) {
	f := newCLIFixture(t)
	path := filepath.Join(f.home, "config.toml")
	config, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	config = append(config, []byte("[[agent]]\nname='planner'\nrole='scheduler'\n")...)
	if err := os.WriteFile(path, config, 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "list")
	db := f.database(t)
	for _, query := range []string{
		`INSERT INTO spec(version,text,basis_commit,affects,reserved,created_at,actor) VALUES(1,'[S-1] test','base','["*"]','[]','now','human')`,
		`INSERT INTO ticket(id,title,body,epoch,owns,status,spec_read,updated_at) VALUES('T-1','test','test',1,'["S-1"]','open',1,'now')`,
		`INSERT INTO kv(key,value) VALUES('schedule_mode','agent')`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(f.repo, "tickets.toml")
	write := func(ids ...string) {
		t.Helper()
		var text strings.Builder
		for _, id := range ids {
			text.WriteString("[[ticket]]\nid='" + id + "'\ntitle='Support'\nowns=[]\n")
		}
		if err := os.WriteFile(file, []byte(text.String()), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("T-2", "T-3", "T-4")
	if got := f.run(t, "planner", 0, "ticket", "add", file); got != "applied" {
		t.Fatal(got)
	}
	write("T-7")
	held := f.run(t, "planner", 0, "ticket", "add", file, "--rid", "held-request")
	if held != "held N-4: over the cap of 3; waiting for the human" {
		t.Fatal(held)
	}
	if got := f.run(t, "planner", 0, "ticket", "add", file, "--rid", "held-request"); got != "already applied: "+held {
		t.Fatal(got)
	}
	if got := f.run(t, "", 3, "answer", "N-4", "yes"); !strings.Contains(got, "use spec accept or spec reject") {
		t.Fatal(got)
	}
	if got := f.run(t, "dispatcher", 3, "spec", "accept", "N-4"); !strings.Contains(got, "not allowed for dispatcher") {
		t.Fatal(got)
	}
	if got := f.run(t, "", 0, "spec", "accept", "N-4"); !strings.HasPrefix(got, "applied") {
		t.Fatal(got)
	}
	if got := cliValue(t, db, "SELECT added_by FROM ticket WHERE id='T-7'"); got != "human" {
		t.Fatal(got)
	}
	write("T-8")
	if got := f.run(t, "planner", 0, "ticket", "add", file); got != "held N-5: over the cap of 3; waiting for the human" {
		t.Fatal(got)
	}
	if got := f.run(t, "dispatcher", 3, "spec", "reject", "N-5", "too much"); !strings.Contains(got, "not allowed for dispatcher") {
		t.Fatal(got)
	}
	f.run(t, "", 0, "spec", "reject", "N-5", "too much")
	if _, err := db.Exec("INSERT INTO agent(name,handle,spawned_at) VALUES('planner','fake-planner','2026-11-05T00:00:00Z')"); err != nil {
		t.Fatal(err)
	}
	if got := f.run(t, "dispatcher", 3, "ticket", "add", file); !strings.Contains(got, "only with --replaces; ask the scheduler") {
		t.Fatal(got)
	}
	if _, err := db.Exec("UPDATE agent SET desired='stopped' WHERE name='planner'"); err != nil {
		t.Fatal(err)
	}
	if got := f.run(t, "dispatcher", 0, "ticket", "add", file); got != "applied" {
		t.Fatal(got)
	}
	if got := cliValue(t, db, "SELECT added_by FROM ticket WHERE id='T-8'"); got != "dispatcher" {
		t.Fatal(got)
	}
	if got := f.run(t, "planner", 0, "whoami"); !strings.Contains(got, "added: 3 of 3 this epoch") {
		t.Fatal(got)
	}
}
