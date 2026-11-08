package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/contract"
	"github.com/stilloo/jax/internal/store"
)

func TestForgeUnknownLoggedEveryPass(t *testing.T) {
	bin := readyBinary(t)
	for _, op := range []string{"landed", "checks"} {
		t.Run(op, func(t *testing.T) {
			f, _, _ := readyFixture(t, bin)
			dir := t.TempDir()
			script := "#!/bin/sh\n"
			if op == "checks" {
				script += `if [ "$1" = landed ]; then printf '{"state":"open","head":"%s"}' "$JAX_TEST_HEAD";exit 0;fi
`
			}
			script += "printf '{\"error\":{\"code\":\"forge\",\"message\":\"backend unavailable\"}}';exit 1\n"
			if err := os.WriteFile(filepath.Join(dir, "jax-forge-github"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("JAX_TEST_HEAD", specValue(t, f.Store.DB, "SELECT done_head_sha FROM ticket WHERE id='T-1'"))
			before := domainSnapshot(t, f.Store)
			for n := 1; n <= 2; n++ {
				if err := f.passMerges(context.Background()); err != nil {
					t.Fatal(err)
				}
				if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='side_effect' AND detail=? AND result LIKE '%backend unavailable%'", "forge "+op+" 17"); got != string(rune('0'+n)) {
					t.Fatal(got)
				}
				if domainSnapshot(t, f.Store) != before {
					t.Fatal("unknown changed domain state")
				}
			}
		})
	}
}
func TestForgeLandedRequestsDistinguishCompletionAndLiveRef(t *testing.T) {
	f, _, _ := readyFixture(t, readyBinary(t))
	head := specValue(t, f.Store.DB, "SELECT done_head_sha FROM ticket WHERE id='T-1'")
	base := specValue(t, f.Store.DB, "SELECT base_sha FROM assignment WHERE ticket='T-1' AND claim=1")
	dir := t.TempDir()
	record := filepath.Join(dir, "requests")
	script := `#!/bin/sh
IFS= read -r request
if [ "$1" = landed ];then
 printf '%s\n' "$request" >> "$JAX_TEST_REQUESTS"
 printf '{"state":"open","head":"%s"}' "$JAX_TEST_HEAD"
else printf '{"state":"green","detail":"no checks"}';fi
`
	if err := os.WriteFile(filepath.Join(dir, "jax-forge-github"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("JAX_TEST_REQUESTS", record)
	t.Setenv("JAX_TEST_HEAD", head)
	runReady(t, f, 0)
	if err := f.passMerges(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("requests: %s", data)
	}
	for i, line := range lines {
		var req contract.ForgeLandedReq
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			t.Fatal(err)
		}
		wantHead := head
		if i == 1 {
			wantHead = ""
		}
		if req.Head != wantHead || req.Base != base || req.Base == "" || req.Ref != "17" || req.Repo != f.Store.RepoPath {
			t.Fatalf("%+v", req)
		}
	}
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Store.DB.Exec("UPDATE ticket SET done_head_sha=NULL"); err != nil {
		t.Fatal(err)
	}
	runReady(t, f, 3)
	if data, err := os.ReadFile(record); err == nil {
		t.Fatalf("landed received empty completion head: %s", data)
	}

}
func TestGitReadyBaseAndPushedHead(t *testing.T) {
	f, _, _ := readyFixture(t, readyBinary(t))
	f.Config.Forge = "git"
	repo := filepath.Dir(f.Store.RepoPath)
	mergeCommit(t, repo, "commit", "--allow-empty", "-qm", "work after assignment")
	head := gitSpec(t, repo, "rev-parse", "HEAD")
	gitSpec(t, repo, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
	request(t, f, "done", RequestArgs{Claim: 1, Ref: "jax/T-1-c1", SHA: head}, 0)
	out, _ := runReady(t, f, 0)
	if !strings.Contains(out, "PASS 2 head current:") {
		t.Fatal(out)
	}
	gitSpec(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "new push")
	gitSpec(t, repo, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
	out, _ = runReady(t, f, 3)
	if !strings.Contains(out, "FAIL 2 head current: head differs") || strings.Count(out, "FAIL ") != 1 {
		t.Fatal(out)
	}
}
func TestGitCarriedForwardAncestor(t *testing.T) {
	f, _, _ := readyFixture(t, readyBinary(t))
	f.Config.Forge = "git"
	repo := filepath.Dir(f.Store.RepoPath)
	commit := func() string {
		gitSpec(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "work")
		return gitSpec(t, repo, "rev-parse", "HEAD")
	}
	first := commit()
	gitSpec(t, repo, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
	request(t, f, "done", RequestArgs{Claim: 1, Ref: "jax/T-1-c1", SHA: first}, 0)
	second := commit()
	gitSpec(t, repo, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
	assignTicket(t, f, "T-1", "worker-2")
	if got := specValue(t, f.Store.DB, "SELECT base_sha FROM assignment WHERE claim=2"); got != second {
		t.Fatal(got)
	}
	// The old ref is gone; only its submitted ancestor remains as evidence.
	gitSpec(t, repo, "push", "-q", "origin", "--delete", "jax/T-1-c1")
	third := commit()
	gitSpec(t, repo, "push", "-q", "origin", third+":refs/heads/jax/T-1-c2", third+":refs/heads/main")
	if _, err := f.Store.DB.Exec("UPDATE assignment SET ref='jax/T-1-c2',head=? WHERE claim=2;UPDATE ticket SET status='done',done_ref='jax/T-1-c2',done_head_sha=?,done_spec_version=1,done_family='openai' WHERE id='T-1'", third, third); err != nil {
		t.Fatal(err)
	}
	detail, _ := json.Marshal(map[string]string{"ref": "jax/T-1-c2", "head": third})
	if _, err := f.Store.DB.Exec("INSERT INTO log(at,actor,command,ticket,claim,kind,result,detail) VALUES('now','human','ready','T-1',2,'gate','pass',?)", string(detail)); err != nil {
		t.Fatal(err)
	}
	if err := f.passMerges(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='violation'"); got != "0" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE kind='old_claim_merged'"); got != "0" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT status FROM ticket WHERE id='T-1'"); got != "merged" {
		t.Fatal(got)
	}
}
func TestClosedItemsForDifferentClaimsAndReclose(t *testing.T) {
	f, dir, pr := readyFixture(t, readyBinary(t))
	pr["state"] = "CLOSED"
	writeReadyPR(t, dir, pr)
	if err := f.passMerges(context.Background()); err != nil {
		t.Fatal(err)
	}
	firstID := specValue(t, f.Store.DB, "SELECT id FROM item WHERE kind='ref_closed'")
	assignTicket(t, f, "T-1", "worker-2")
	if _, err := f.Store.DB.Exec("UPDATE assignment SET ref='18',head=? WHERE claim=2", specValue(t, f.Store.DB, "SELECT head FROM assignment WHERE claim=1")); err != nil {
		t.Fatal(err)
	}
	writeRefs := func(state string) {
		pr["state"] = state
		data, _ := json.Marshal(map[string]any{"17": pr, "18": pr})
		if err := os.WriteFile(filepath.Join(dir, "prs.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeRefs("CLOSED")
	if err := f.passMerges(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE kind='ref_closed' AND state='open'"); got != "2" {
		t.Fatal(got)
	}
	secondID := specValue(t, f.Store.DB, "SELECT id FROM item WHERE kind='ref_closed' AND id<>?", firstID)
	ticketWrite(t, f, "human", "answer", func(tx *store.Tx) (string, error) {
		return f.Answer(tx, Actor{"human", "human"}, secondID, "ack", "", "")
	}, 0)
	writeRefs("OPEN")
	if err := f.passMerges(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE kind='ref_closed'"); got != "2" {
		t.Fatal(got)
	}
	writeRefs("CLOSED")
	if err := f.passMerges(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE kind='ref_closed'"); got != "3" {
		t.Fatal(got)
	}
}
func TestMergeGateMustMatchClaim(t *testing.T) {
	f, dir, pr := readyFixture(t, readyBinary(t))
	pr["state"] = "MERGED"
	writeReadyPR(t, dir, pr)
	gateRow(t, f, 17, specValue(t, f.Store.DB, "SELECT done_head_sha FROM ticket"), "pass", "now")
	if _, err := f.Store.DB.Exec("UPDATE log SET claim=2 WHERE kind='gate'"); err != nil {
		t.Fatal(err)
	}
	if err := f.passMerges(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE result='merged_ungated'"); got != "1" {
		t.Fatal(got)
	}
}
func TestDoneEmptyRefRejected(t *testing.T) {
	f := completedFactory(t)
	before := domainSnapshot(t, f.Store)
	request(t, f, "done", RequestArgs{Claim: 1, Ref: "", SHA: "head"}, 3)
	if domainSnapshot(t, f.Store) != before {
		t.Fatal("empty ref changed state")
	}
}
