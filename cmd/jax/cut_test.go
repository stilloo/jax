package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFreezeFromArchitectHomeCLI(t *testing.T) {
	f := newCLIFixture(t)
	file, err := os.OpenFile(filepath.Join(f.home, "config.toml"), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("[[agent]]\nname='architect'\nrole='architect'\n"); err != nil {
		t.Fatal(err)
	}
	file.Close()
	f.run(t, "architect", 0, "ask", "Handover: spec ready")
	db := f.database(t)
	key := filepath.Base(filepath.Dir(cliValue(t, db, "SELECT file FROM pragma_database_list WHERE name='main'")))
	spec := filepath.Join(f.home, "homes", key, "architect", "repo", "spec.md")
	if err := os.MkdirAll(filepath.Dir(spec), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(spec, []byte("[S-1] One\n"), 0600); err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(f.repo, spec)
	if err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "spec", "freeze", relative)
	if got := cliValue(t, db, "SELECT state||'|'||answer FROM item WHERE id='N-1'"); got != "answered|frozen as v1" {
		t.Fatal(got)
	}
	if got := cliValue(t, db, "SELECT value FROM kv WHERE key='cut_pending:architect'"); got != "v1" {
		t.Fatal(got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM outbox WHERE agent='architect' AND text='spec v1 frozen; cut tickets'"); got != "1" {
		t.Fatal(got)
	}
	tickets := filepath.Join(f.repo, "tickets.toml")
	if err := os.WriteFile(tickets, []byte("[[ticket]]\nid='T-1'\nowns=['S-1']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "architect", 0, "ticket", "add", tickets)
	if got := cliValue(t, db, "SELECT count(*) FROM kv WHERE key='cut_pending:architect'")+cliValue(t, db, "SELECT value FROM kv WHERE key='restart_pending:architect'"); got != "0cut" {
		t.Fatal(got)
	}
}
