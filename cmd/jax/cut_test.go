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
	initCLIStoreAsHuman(t, f)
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
	if got := cliValue(t, db, "SELECT count(*) FROM kv WHERE key='cut_pending:architect'") + cliValue(t, db, "SELECT value FROM kv WHERE key='restart_pending:architect'"); got != "0cut" {
		t.Fatal(got)
	}
}

func TestFreezeWithSiblingTicketsCLI(t *testing.T) {
	f := newCLIFixture(t)
	file, err := os.OpenFile(filepath.Join(f.home, "config.toml"), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("[[agent]]\nname='architect'\nrole='architect'\n"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	initCLIStoreAsHuman(t, f)
	f.run(t, "architect", 0, "ask", "Handover: spec ready")
	db := f.database(t)
	key := filepath.Base(filepath.Dir(cliValue(t, db, "SELECT file FROM pragma_database_list WHERE name='main'")))
	path := filepath.Join(f.home, "homes", key, "architect", "repo", "docs", "idea", "spec.md")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("[S-1] One\n"), 0600); err != nil {
		t.Fatal(err)
	}
	tickets := filepath.Join(filepath.Dir(path), "tickets.toml")
	if err := os.WriteFile(tickets, []byte("[[ticket]]\nid='T-1'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(f.repo, path)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.run(t, "", 3, "spec", "freeze", relative); got != "rejected:tickets.toml: uncovered spec items: S-1" {
		t.Fatal(got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM spec"); got != "0" {
		t.Fatal(got)
	}
	if _, err := os.Stat(filepath.Join(f.home, "stores", key, "spec", "v1.md")); !os.IsNotExist(err) {
		t.Fatalf("rejected freeze published a file: %v", err)
	}
	if err := os.WriteFile(tickets, []byte("[[ticket]]\nid='T-1'\ntitle='One'\nowns=['S-1']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "spec", "freeze", relative)
	for query, want := range map[string]string{
		"SELECT count(*) FROM spec":                                  "1",
		"SELECT id||':'||title||':'||epoch FROM ticket":              "T-1:One:1",
		"SELECT state||'|'||answer FROM item WHERE id='N-1'":         "answered|frozen as v1",
		"SELECT count(*) FROM kv WHERE key='cut_pending:architect'":  "0",
		"SELECT value FROM kv WHERE key='restart_pending:architect'": "cut",
		"SELECT value FROM kv WHERE key='spec_slug:v1'":              "idea",
		"SELECT text FROM outbox WHERE agent='architect'":            "spec v1 frozen; tickets T-1 cut",
	} {
		if got := cliValue(t, db, query); got != want {
			t.Errorf("%s = %q, want %q", query, got, want)
		}
	}
	if err := os.Remove(tickets); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(tickets, 0700); err != nil {
		t.Fatal(err)
	}
	if got := f.run(t, "", 0, "spec", "freeze", relative); got != "no-op" {
		t.Fatal(got)
	}
}

func TestFreezeOutsideArchitectHomeIgnoresTicketsDirectoryCLI(t *testing.T) {
	f := newCLIFixture(t)
	path := filepath.Join(f.repo, "spec.md")
	if err := os.WriteFile(path, []byte("[S-1] One\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(f.repo, "tickets.toml"), 0700); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "spec", "freeze", path)
	db := f.database(t)
	if got := cliValue(t, db, "SELECT count(*) FROM spec"); got != "1" {
		t.Fatal(got)
	}
}
