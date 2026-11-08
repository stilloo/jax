package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAnswerCLI(t *testing.T) {
	f, _ := liveCLIFixture(t)
	scenario := `[[agent.worker-1.step]]
on='T-1 assigned'
run=[['jax','req','start','T-1','--claim','1'],['jax','req','done','T-1','--claim','1','--ref','17','--sha','head'],['jax','req','needs-user','T-1','--claim','1','Which option?']]
[[agent.worker-1.step]]
on='N-1 answered for T-1: Use the first option'
run=[['jax','whoami']]
`
	if err := os.WriteFile(filepath.Join(fakeDirCLI(f), "scenario.toml"), []byte(scenario), 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "assign", "T-1", "worker-1")
	db := f.database(t)
	if got := cliValue(t, db, "SELECT status FROM ticket WHERE id='T-1'"); got != "needs_user" {
		t.Fatalf("question status=%s", got)
	}
	if got := f.run(t, "", 0, "answer", "N-1", "Use the first option", "--why", "Keep it simple", "--rid", "answer-one"); got != "applied" {
		t.Fatalf("answer output=%s", got)
	}
	if got := cliValue(t, db, "SELECT status||'/'||done_head_sha FROM ticket WHERE id='T-1'"); got != "done/head" {
		t.Fatalf("resume=%s", got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM outbox WHERE text='N-1 answered for T-1: Use the first option' AND delivered_at IS NOT NULL AND needs_worktree IS NULL"); got != "1" {
		t.Fatalf("answer doorbells=%s", got)
	}
	if got := cliValue(t, db, "SELECT fork||'/'||pick||'/'||why FROM taste"); got != "Which option?/Use the first option/Keep it simple" {
		t.Fatalf("taste=%s", got)
	}
	data, err := os.ReadFile(filepath.Join(fakeDirCLI(f), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var agents map[string]struct {
		Cursor  int    `json:"cursor"`
		Failure string `json:"failure"`
	}
	if err := json.Unmarshal(data, &agents); err != nil {
		t.Fatal(err)
	}
	for name, state := range agents {
		if strings.Contains(name, "worker-1") && (state.Cursor != 2 || state.Failure != "") {
			t.Fatalf("answer scenario=%s", data)
		}
	}
	before := cliValue(t, db, "SELECT count(*) FROM outbox")
	if got := f.run(t, "", 0, "answer", "N-1", "Use the first option"); got != "no-op" {
		t.Fatalf("repeat=%s", got)
	}
	if got := f.run(t, "", 0, "answer", "N-1", "Different", "--rid", "answer-one"); got != "already applied: applied" {
		t.Fatalf("replay=%s", got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM outbox"); got != before {
		t.Fatal("repeat sent another answer")
	}
	f.run(t, "worker-1", 0, "req", "needs-user", "T-1", "--claim", "1", "Second question?")
	f.run(t, "dispatcher", 3, "answer", "N-2", "Second answer")
	f.run(t, "dispatcher", 0, "answer", "N-2", "Second answer", "--source", "Human chat")
	if got := cliValue(t, db, "SELECT answered_by||'/'||answer_source FROM item WHERE id='N-2'"); got != "dispatcher/Human chat" {
		t.Fatalf("dispatcher answer=%s", got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM taste"); got != "1" {
		t.Fatal("dispatcher answer wrote taste")
	}
	if _, err := db.Exec("INSERT INTO item(id,kind,body,spec_version,created_at,created_by) VALUES('N-3','proposal','proposal',1,'now','worker-1')"); err != nil {
		t.Fatal(err)
	}
	if got := f.run(t, "", 3, "answer", "N-3", "yes"); got != "rejected:use spec accept or spec reject" {
		t.Fatalf("proposal answer=%s", got)
	}
	f.run(t, "", 4, "answer", "missing", "yes")
}
func TestReadCommandsCLI(t *testing.T) {
	f, key := liveCLIFixture(t)
	f.run(t, "", 0, "assign", "T-1", "worker-1")
	db := f.database(t)
	if _, err := db.Exec(`INSERT INTO spec SELECT 2,text,basis_commit,'["T-1"]','[]',created_at,actor FROM spec WHERE version=1;
 INSERT INTO spec SELECT 3,text,basis_commit,'["T-2"]','["[R-9] Reserved choice"]',created_at,actor FROM spec WHERE version=1;
 INSERT INTO ticket(id,title,body,epoch,owns,status,owner,claim,spec_read,updated_at) VALUES('T-merged','Merged','merged',1,'[]','merged','worker-1',1,1,'2026-11-05T00:00:00Z');
 INSERT INTO assignment(ticket,claim,owner,base_sha,at) SELECT 'T-merged',claim,owner,base_sha,at FROM assignment WHERE ticket='T-1';
 UPDATE agent SET desired='stopped',stop_for='T-0/c1:lost',last_state='exited' WHERE name='worker-2';
 INSERT INTO item(id,kind,ticket,body,spec_version,urgent,created_at,created_by) VALUES
 ('N-1','question','T-1','Older normal',3,0,'2026-11-04T00:00:00Z','worker-1'),
 ('N-2','blocked','T-1','Urgent instruction',3,1,'2026-11-05T00:00:00Z','worker-1');
 UPDATE ticket SET status='done',done_pr=19,done_head_sha='ready-head' WHERE id='T-2';
 INSERT INTO log(at,actor,command,ticket,claim,kind,result,detail) VALUES('2026-11-05T00:00:00Z','pass','ready','T-2',0,'gate','pass','{"ref":"19","head":"ready-head"}');`); err != nil {
		t.Fatal(err)
	}
	config, err := os.OpenFile(filepath.Join(f.home, "config.toml"), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.WriteString("[[agent]]\nname='worker-3'\nrole='worker'\nfamily='openai'\n"); err != nil {
		t.Fatal(err)
	}
	config.Close()
	logs := cliValue(t, db, "SELECT count(*) FROM log")
	agents := cliValue(t, db, "SELECT count(*) FROM agent")
	listed := f.run(t, "", 0, "list")
	for _, part := range []string{"dispatcher role=dispatcher family= desired=running busy=false available=false", "worker-3 role=worker family=openai desired=running busy=false available=true", "worker-1 role=worker family=claude desired=running busy=true available=false", "worker-2 role=worker family=claude desired=stopped busy=true available=false", "last_state=exited stop_for=T-0/c1:lost", "T-1 status=assigned owner=worker-1 claim=1 stale=true by=v2"} {
		if !strings.Contains(listed, part) {
			t.Fatalf("registry missing %q:\n%s", part, listed)
		}
	}
	detail := f.run(t, "", 0, "list", "T-1")
	for _, part := range []string{"id: T-1", "title: One", "body: one", "epoch: 1", `owns: ["S-1"]`, "done_head_sha:", "rev:", "[R-9] Reserved choice"} {
		if !strings.Contains(detail, part) {
			t.Fatalf("full ticket missing %q:\n%s", part, detail)
		}
	}
	f.run(t, "", 4, "list", "missing")
	if _, err := db.Exec("UPDATE agent SET stop_for='T-1/c1:stall' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	specPath := filepath.Join(f.home, "stores", key, "spec", "v3.md")
	for _, cwd := range []string{filepath.Join(f.home, "homes", key, "worker-1"), filepath.Join(f.home, "worktrees", key, "T-1-c1")} {
		got := f.runAt(t, cwd, "dispatcher", 0, "whoami")
		if strings.Contains(got, "T-merged") {
			t.Fatalf("whoami listed a merged ticket:\n%s", got)
		}
		for _, part := range []string{"worker-1", "T-1 claim=1 status=assigned", "stale=true by=v2", filepath.Join(f.home, "worktrees", key, "T-1-c1"), "spec v3", specPath, "stop_for: T-1/c1:stall", "[R-9] Reserved choice"} {
			if !strings.Contains(got, part) {
				t.Fatalf("whoami missing %q:\n%s", part, got)
			}
		}
	}
	human := f.run(t, "", 0, "whoami")
	if !strings.Contains(human, "human/terminal") || !strings.Contains(human, specPath) || !strings.Contains(human, "[R-9] Reserved choice") || strings.Contains(human, "T-1 claim=") {
		t.Fatalf("human briefing=%s", human)
	}
	plain := f.run(t, "", 0, "needs-you")
	if !strings.Contains(plain, "N-2 blocked T-1 [urgent]\nUrgent instruction") || strings.Index(plain, "N-2") > strings.Index(plain, "N-1") || !strings.Contains(plain, "Ready to merge:") || !strings.Contains(plain, "T-2 19 ready-head") {
		t.Fatalf("plain needs-you=%s", plain)
	}
	var digest struct {
		Items []struct {
			ID string `json:"id"`
		}
		Ready []struct {
			Ticket string `json:"ticket"`
		} `json:"ready_prs"`
		Org []any `json:"org_changes"`
	}
	got := f.run(t, "", 0, "needs-you", "--json")
	if err := json.Unmarshal([]byte(got), &digest); err != nil {
		t.Fatalf("JSON: %v: %s", err, got)
	}
	if len(digest.Items) != 2 || digest.Items[0].ID != "N-2" || len(digest.Ready) != 1 || digest.Ready[0].Ticket != "T-2" || digest.Org == nil || len(digest.Org) != 0 {
		t.Fatalf("digest=%s", got)
	}
	if cliValue(t, db, "SELECT count(*) FROM log") != logs || cliValue(t, db, "SELECT count(*) FROM agent") != agents {
		t.Fatal("reads wrote requests or agent rows")
	}
}
func TestEmptyReadCommandsCLI(t *testing.T) {
	f := newCLIFixture(t)
	if got := f.run(t, "", 0, "needs-you", "--json"); got != `{"items":[],"ready":[],"ready_prs":[],"org_changes":[]}` {
		t.Fatalf("empty digest=%s", got)
	}
	if got := f.run(t, "", 0, "list"); !strings.Contains(got, "worker-1") {
		t.Fatalf("idle registry=%s", got)
	}
	if got := f.run(t, "", 0, "whoami"); !strings.Contains(got, "human/terminal") || !strings.Contains(got, "spec: none") {
		t.Fatalf("empty briefing=%s", got)
	}
	db := f.database(t)
	if cliValue(t, db, "SELECT count(*) FROM log") != "0" || cliValue(t, db, "SELECT count(*) FROM agent") != "0" {
		t.Fatal("empty reads wrote rows")
	}
}
