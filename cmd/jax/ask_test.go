package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func architectCLIFixture(t *testing.T) cliFixture {
	t.Helper()
	f, _ := liveCLIFixture(t)
	file, err := os.OpenFile(filepath.Join(f.home, "config.toml"), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString("[[agent]]\nname='architect'\nrole='architect'\n"); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestAskCLI(t *testing.T) {
	f := architectCLIFixture(t)
	db := f.database(t)
	key := filepath.Base(filepath.Dir(cliValue(t, db, "SELECT file FROM pragma_database_list WHERE name='main'")))
	home := filepath.Join(f.home, "homes", key, "architect")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	if out := f.runAt(t, home, "", 0, "ask", "Which store?", "--urgent", "--option", "sqlite", "--option", "postgres"); out != "N-1" {
		t.Fatal(out)
	}
	if got := cliValue(t, db, "SELECT kind||'|'||COALESCE(ticket,'NULL')||'|'||body||'|'||spec_version||'|'||urgent||'|'||created_by FROM item WHERE id='N-1'"); got != "question|NULL|Which store?\n1. sqlite\n2. postgres|1|1|architect" {
		t.Fatal(got)
	}
	for _, actor := range []string{"dispatcher", "", "worker-1"} {
		if out := f.run(t, actor, 3, "ask", "may I?"); !strings.Contains(out, "not allowed") {
			t.Fatal(actor, out)
		}
	}
	if got := cliValue(t, db, "SELECT count(*) FROM item"); got != "1" {
		t.Fatal("rejected ask wrote an item", got)
	}
	if out := f.run(t, "", 0, "needs-you"); !strings.HasPrefix(out, "N-1 question (architect) [urgent]\nWhich store?\n1. sqlite\n2. postgres") {
		t.Fatal(out)
	}
	if out := f.run(t, "", 0, "needs-you", "--json"); !strings.Contains(out, `"ticket":"","body":"Which store?\n1. sqlite\n2. postgres"`) || !strings.Contains(out, `"created_by":"architect"`) {
		t.Fatal(out)
	}
	if out := f.run(t, "", 0, "list"); !strings.Contains(out, "architect role=architect") || !strings.Contains(out, "available=false") {
		t.Fatal(out)
	}
	for _, line := range strings.Split(f.run(t, "", 0, "list"), "\n") {
		if strings.HasPrefix(line, "architect ") && !strings.Contains(line, "available=false") {
			t.Fatal(line)
		}
	}
	tickets := filepath.Join(f.repo, "more.toml")
	if err := os.WriteFile(tickets, []byte("[[ticket]]\nid='T-3'\ntitle='Three'\nbody='three'\nowns=['S-2']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.runAt(t, home, "", 0, "ticket", "add", tickets, "--replaces", "T-2")
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE actor='architect' AND command='ticket add' AND result='applied'"); got != "1" {
		t.Fatal("architect ticket add not applied", got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='violation' AND actor='architect'"); got != "0" {
		t.Fatal("architect ticket add counted as violation", got)
	}
	f.runAt(t, home, "", 3, "req", "start", "T-3", "--claim", "1")
}

func TestInboxAllCLI(t *testing.T) {
	f := architectCLIFixture(t)
	db := f.database(t)
	f.run(t, "", 0, "send", "architect", "add rate limits")
	if out := f.run(t, "architect", 0, "inbox"); out != "M-1 from human/terminal\nadd rate limits" {
		t.Fatal(out)
	}
	readAt := cliValue(t, db, "SELECT read_at FROM message WHERE id='M-1'")
	f.run(t, "", 0, "send", "architect", "context")
	if out := f.run(t, "architect", 0, "inbox", "--all"); out != "M-1 from human/terminal\nadd rate limits\n\nM-2 from human/terminal\ncontext" {
		t.Fatal(out)
	}
	if got := cliValue(t, db, "SELECT read_at FROM message WHERE id='M-1'"); got != readAt {
		t.Fatal("inbox --all changed read_at", got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM message WHERE id='M-2' AND read_at IS NULL"); got != "1" {
		t.Fatal("inbox --all marked a message read")
	}
	if out := f.run(t, "architect", 0, "inbox"); out != "M-2 from human/terminal\ncontext" {
		t.Fatal(out)
	}
}

func TestPluginResolvesNextToExecutableCLI(t *testing.T) {
	f, _ := liveCLIFixture(t)
	script := "#!/bin/sh\ncat >/dev/null\nprintf '{\"text\":\"sibling\"}'\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(f.binary), "jax-runtime-fake"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "PATH="+os.Getenv("PATH"))
	if out := f.run(t, "", 0, "peek", "worker-1"); out != "sibling" {
		t.Fatal(out)
	}
}
