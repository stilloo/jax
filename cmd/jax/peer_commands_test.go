package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPeerMessagesInboxReplayAndHumanRefusalCLI(t *testing.T) {
	f, _ := liveCLIFixture(t)
	db := f.database(t)
	if out := f.run(t, "worker-1", 0, "send", "worker-2", "question", "--expect", "30m", "--ticket", "T-1"); out != "M-1" {
		t.Fatal(out)
	}
	if out := f.run(t, "worker-2", 0, "whoami"); !strings.Contains(out, "M-1 from worker-1 [T-1] [expect by 2026-11-05T00:30:00Z]\nquestion") {
		t.Fatal(out)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM message WHERE id='M-1' AND read_at IS NULL"); got != "1" {
		t.Fatal("whoami consumed message", got)
	}
	out := f.run(t, "worker-2", 0, "--rid", "inbox-read", "inbox")
	if !strings.Contains(out, "M-1 from worker-1") || !strings.Contains(out, "question") {
		t.Fatal(out)
	}
	if out := f.run(t, "worker-2", 0, "--rid", "inbox-read", "inbox"); out != "already applied: applied" {
		t.Fatal(out)
	}
	f.run(t, "worker-2", 0, "send", "worker-1", "answer", "--reply-to", "M-1")
	if got := cliValue(t, db, "SELECT count(*) FROM message WHERE id='M-1' AND expect_by IS NULL"); got != "1" {
		t.Fatal(got)
	}
	if out := f.run(t, "worker-1", 3, "send", "human/terminal", "need help"); !strings.Contains(out, "use req needs-user") {
		t.Fatal(out)
	}
	f.run(t, "worker-1", 4, "send", "missing", "no")
}
func TestBlockedTasteAndRuleAnswerCLI(t *testing.T) {
	f, _ := liveCLIFixture(t)
	db := f.database(t)
	f.run(t, "", 0, "assign", "T-1", "worker-1")
	f.run(t, "worker-1", 0, "req", "start", "T-1", "--claim", "1")
	f.run(t, "worker-1", 0, "req", "blocked", "T-1", "--claim", "1", "cannot build")
	if got := cliValue(t, db, "SELECT status FROM ticket WHERE id='T-1'"); got != "blocked" {
		t.Fatal(got)
	}
	f.run(t, "", 0, "answer", "N-1", "retry")
	f.run(t, "worker-1", 0, "req", "start", "T-1", "--claim", "1")
	f.run(t, "worker-1", 0, "req", "needs-user", "T-1", "--claim", "1", "which?")
	f.run(t, "", 0, "answer", "N-2", "yes")
	f.run(t, "worker-1", 3, "taste", "promote", "1", "T1")
	f.run(t, "dispatcher", 0, "taste", "promote", "1", "T1")
	f.run(t, "", 0, "taste", "promote", "1", "T1")
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='violation' AND command='taste promote'"); got != "0" {
		t.Fatal("human promotion counted as violation", got)
	}
	f.run(t, "dispatcher", 3, "taste", "strike", "T1")
	f.run(t, "worker-1", 0, "req", "start", "T-1", "--claim", "1")
	f.run(t, "worker-1", 0, "req", "needs-user", "T-1", "--claim", "1", "again?")
	f.run(t, "", 0, "answer", "N-3", "yes", "--rule", "T1")
	if got := cliValue(t, db, "SELECT answer_source FROM item WHERE id='N-3'"); got != "rule:T1" {
		t.Fatal(got)
	}
	f.run(t, "", 0, "taste", "strike", "T1")
	f.run(t, "", 3, "taste", "promote", "1", "T1")
}

func TestPeekDoesNotCreateStoreCLI(t *testing.T) {
	f := newCLIFixture(t)
	f.run(t, "", 4, "peek", "worker-1")
	stores, err := filepath.Glob(filepath.Join(f.home, "stores", "*", "jax.db"))
	if err != nil || len(stores) != 0 {
		t.Fatal("peek created a store", stores, err)
	}
}

func TestClarifyReopensAndReplacementFlagsCLI(t *testing.T) {
	f, _ := liveCLIFixture(t)
	db := f.database(t)
	patch := filepath.Join(f.repo, "change.patch")
	if err := os.WriteFile(patch, []byte("--- a/spec.md\n+++ b/spec.md\n@@ -1,2 +1,2 @@\n-[S-1] One\n+[S-1] Clarified\n [S-2] Two\n"), 0600); err != nil {
		t.Fatal(err)
	}
	id := f.run(t, "worker-1", 0, "spec", "propose", "--patch", patch, "--tickets", "T-1", "--clarify", "why")
	f.run(t, "dispatcher", 0, "spec", "accept", id)
	clarified := cliValue(t, db, "SELECT id FROM item WHERE kind='clarified'")
	f.run(t, "dispatcher", 3, "answer", clarified, "ok")
	f.run(t, "", 0, "spec", "reject", clarified, "veto")
	if got := cliValue(t, db, "SELECT text FROM spec WHERE version=3"); got != "[S-1] One\n[S-2] Two\n" {
		t.Fatal(got)
	}
	if _, err := db.Exec("INSERT INTO item(id,kind,ticket,body,spec_version,state,answer,seen_at,pushed_at,created_at,created_by) VALUES('N-3','question','T-1','decision',1,'answered','yes','old','old','old','worker-1')"); err != nil {
		t.Fatal(err)
	}
	id = f.run(t, "worker-1", 0, "spec", "propose", "--patch", patch, "--tickets", "T-1", "--reopens", "N-3", "change")
	f.run(t, "", 0, "spec", "accept", id)
	if got := cliValue(t, db, "SELECT state FROM item WHERE id='N-3'"); got != "open" {
		t.Fatal(got)
	}
	tickets := filepath.Join(f.repo, "replacement.toml")
	if err := os.WriteFile(tickets, []byte("[[ticket]]\nid='T-child'\nowns=['S-1']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "dispatcher", 0, "ticket", "add", tickets, "--replaces", "T-1")
	if got := cliValue(t, db, "SELECT status FROM ticket WHERE id='T-1'"); got != "cancelled" {
		t.Fatal(got)
	}
}
func TestPeekCaptureRedactionDefaultAndPermissionsCLI(t *testing.T) {
	f, _ := liveCLIFixture(t)
	request := filepath.Join(filepath.Dir(f.binary), "capture.json")
	script := "#!/bin/sh\ncat > \"$JAX_CAPTURE_REQUEST\"\nprintf '{\"text\":\"token=secret\"}'\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(f.binary), "jax-runtime-fake"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "JAX_CAPTURE_REQUEST="+request)
	if out := f.run(t, "", 0, "peek", "worker-1"); out != "token=[redacted]" {
		t.Fatal(out)
	}
	data, err := os.ReadFile(request)
	if err != nil {
		t.Fatal(err)
	}
	var args struct{ Lines int }
	if err := json.Unmarshal(data, &args); err != nil || args.Lines != 40 {
		t.Fatal(string(data), err)
	}
	f.run(t, "dispatcher", 0, "peek", "worker-1", "--lines", "5")
	data, err = os.ReadFile(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &args); err != nil || args.Lines != 5 {
		t.Fatal(string(data), err)
	}
	f.run(t, "worker-1", 3, "peek", "worker-1")
	f.run(t, "", 3, "peek", "worker-1", "--lines", "0")
}

func TestUrgentSendCLI(t *testing.T) {
	f, _ := liveCLIFixture(t)
	db := f.database(t)
	if out := f.run(t, "worker-1", 0, "send", "worker-2", "question"); out != "M-1" {
		t.Fatal(out)
	}
	if out := f.run(t, "worker-1", 0, "--rid", "r1", "send", "worker-2", "question", "--urgent"); out != "M-1" {
		t.Fatal(out)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM outbox WHERE text='urgent M-1 from worker-1; run jax inbox'"); got != "1" {
		t.Fatal(got)
	}
	before := cliValue(t, db, "SELECT count(*) FROM outbox")
	if out := f.run(t, "worker-1", 0, "--rid", "r1", "send", "worker-2", "question", "--urgent"); out != "already applied: M-1" {
		t.Fatal(out)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM outbox"); got != before {
		t.Fatalf("replay added an outbox row: %s -> %s", before, got)
	}
	if out := f.run(t, "worker-1", 0, "send", "worker-2", "later", "--urgent"); out != "M-2" {
		t.Fatal(out)
	}
	if out := f.run(t, "worker-1", 0, "send", "worker-2", "third"); out != "M-3" {
		t.Fatal(out)
	}
	want := "M-1 from worker-1 [urgent]\nquestion\n\nM-2 from worker-1 [urgent]\nlater\n\nM-3 from worker-1\nthird"
	if out := f.run(t, "worker-2", 0, "inbox"); out != want {
		t.Fatalf("inbox=%q want=%q", out, want)
	}
	if out := f.run(t, "worker-1", 0, "send", "--help"); !strings.Contains(out, "-urgent") {
		t.Fatal(out)
	}
}
