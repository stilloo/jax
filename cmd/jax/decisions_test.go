package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDecideAndAckCLI(t *testing.T) {
	f := newCLIFixture(t)
	if out, err := exec.Command("go", "build", "-o", filepath.Join(filepath.Dir(f.binary), "jax-runtime-fake"), "../jax-runtime-fake").CombinedOutput(); err != nil {
		t.Fatalf("build fake runtime: %v %s", err, out)
	}
	f.env = append(f.env, "PATH="+filepath.Dir(f.binary)+string(os.PathListSeparator)+os.Getenv("PATH"), "JAX_FAKE_DIR="+t.TempDir())
	f.run(t, "", 0, "list")
	db := f.database(t)
	for _, query := range []string{
		`INSERT INTO spec(version,text,basis_commit,affects,reserved,created_at,actor) VALUES(1,'[S-1] Test','base','["*"]','[]','2026-11-05T00:00:00Z','human/terminal')`,
		`INSERT INTO ticket(id,title,body,epoch,owns,status,owner,claim,spec_read,updated_at) VALUES('T-1','Test','Test',1,'["S-1"]','assigned','worker-1',1,1,'2026-11-05T00:00:00Z')`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.run(t, "worker-1", 0, "decide", "T-1", "Use a map"); got != "N-1" {
		t.Fatal(got)
	}
	if got := cliValue(t, db, "SELECT ticket FROM log WHERE command='decide' AND kind='request'"); got != "T-1" {
		t.Fatalf("decision log ticket=%s", got)
	}
	if got := f.run(t, "worker-1", 5, "decide", "T-1"); !strings.Contains(got, "Usage: jax decide <ticket> <text>") {
		t.Fatal(got)
	}
	if got := f.run(t, "dispatcher", 3, "ack", "N-1"); !strings.Contains(got, "not allowed for dispatcher") {
		t.Fatal(got)
	}
	f.run(t, "", 0, "ack", "N-1")
	if got := cliValue(t, db, "SELECT state FROM item WHERE id='N-1'"); got != "closed" {
		t.Fatal(got)
	}
	f.run(t, "worker-1", 0, "decide", "T-1", "Use a list")
	f.run(t, "", 0, "ack", "all")
	if got := cliValue(t, db, "SELECT count(*) FROM item WHERE kind='decision' AND state='open'"); got != "0" {
		t.Fatal(got)
	}
	f.run(t, "", 0, "answer", "N-1", "Use a tree")
	if got := cliValue(t, db, "SELECT state||'/'||answer FROM item WHERE id='N-1'"); got != "answered/Use a tree" {
		t.Fatal(got)
	}
	if got := cliValue(t, db, "SELECT value FROM kv WHERE key='overruled:T-1'"); got != "2026-11-05T00:00:00Z" {
		t.Fatal(got)
	}
}
