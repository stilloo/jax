package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stilloo/jax/internal/store"
)

func TestForgeMergeTransitions(t *testing.T) {
	bin := readyBinary(t)
	for _, kind := range []string{"current", "legacy", "cleared", "different-head", "wrong-gate-ref", "wrong-gate-head", "ungated", "closed", "replaced-closed", "replaced-landed", "carried-forward", "open", "unknown"} {
		t.Run(kind, func(t *testing.T) {
			f, dir, pr := readyFixture(t, bin)
			head := specValue(t, f.Store.DB, "SELECT done_head_sha FROM ticket WHERE id='T-1'")
			gateRow(t, f, 17, head, "pass", "2026-11-05T00:00:00Z")
			pr["state"] = "MERGED"
			replaced := strings.HasPrefix(kind, "replaced") || kind == "carried-forward"
			if replaced {
				assignTicket(t, f, "T-1", "worker-2")
				if kind == "replaced-landed" {
					repo := filepath.Dir(f.Store.RepoPath)
					gitSpec(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "late old-claim work")
					gitSpec(t, repo, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
				}
			}
			switch kind {
			case "legacy":
				if _, err := f.Store.DB.Exec("UPDATE ticket SET done_ref=NULL;UPDATE assignment SET ref=NULL"); err != nil {
					t.Fatal(err)
				}
			case "cleared":
				if _, err := f.Store.DB.Exec("UPDATE ticket SET done_pr=NULL,done_ref=NULL,done_head_sha=NULL,done_spec_version=NULL,done_family=NULL,status='assigned'"); err != nil {
					t.Fatal(err)
				}
			case "different-head":
				gitSpec(t, filepath.Dir(f.Store.RepoPath), "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "new head")
				gitSpec(t, filepath.Dir(f.Store.RepoPath), "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
				gateRow(t, f, 17, gitSpec(t, filepath.Dir(f.Store.RepoPath), "rev-parse", "HEAD"), "pass", "2026-11-05T00:00:00Z")
			case "wrong-gate-ref":
				if _, err := f.Store.DB.Exec("UPDATE log SET detail=json_set(detail,'$.ref','other') WHERE kind='gate'"); err != nil {
					t.Fatal(err)
				}
			case "wrong-gate-head":
				if _, err := f.Store.DB.Exec("UPDATE log SET detail=json_set(detail,'$.head','other') WHERE kind='gate'"); err != nil {
					t.Fatal(err)
				}
			case "ungated":
				if _, err := f.Store.DB.Exec("DELETE FROM log WHERE kind='gate'"); err != nil {
					t.Fatal(err)
				}
			case "closed", "replaced-closed":
				pr["state"] = "CLOSED"
			case "open":
				pr["state"] = "OPEN"
			case "unknown":
				if err := os.WriteFile(filepath.Join(dir, "prs.json"), []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if kind != "unknown" {
				writeReadyPR(t, dir, pr)
			}
			for n := 0; n < 2; n++ {
				if err := f.passMerges(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			status := "merged"
			seen := "1"
			violations := "0"
			items := "0"
			if replaced {
				status = "assigned"
			}
			if kind == "closed" || kind == "replaced-closed" || kind == "carried-forward" || kind == "open" || kind == "unknown" {
				seen = "0"
				if !replaced {
					status = "done"
				}
			}
			if kind == "cleared" || kind == "different-head" || kind == "wrong-gate-ref" || kind == "wrong-gate-head" || kind == "ungated" || kind == "replaced-landed" {
				violations = "1"
			}
			if kind == "closed" || kind == "replaced-landed" {
				items = "1"
			}
			for _, check := range []struct{ query, want string }{
				{"SELECT status FROM ticket WHERE id='T-1'", status},
				{"SELECT pr_merged_seen FROM assignment WHERE ticket='T-1' AND claim=1", seen},
				{"SELECT count(*) FROM log WHERE kind='violation'", violations},
				{"SELECT count(*) FROM item WHERE kind IN ('ref_closed','old_claim_merged')", items},
			} {
				if got := specValue(t, f.Store.DB, check.query); got != check.want {
					t.Fatalf("%s = %s want %s", check.query, got, check.want)
				}
			}
			if kind == "closed" {
				if got := specValue(t, f.Store.DB, "SELECT body FROM item WHERE kind='ref_closed'"); got != "T-1/c1: ref 17 closed" {
					t.Fatal(got)
				}
				before := specValue(t, f.Store.DB, "SELECT status||'/'||rev FROM ticket WHERE id='T-1'")
				outboxes := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox")
				itemID := specValue(t, f.Store.DB, "SELECT id FROM item WHERE kind='ref_closed'")
				ticketWrite(t, f, "human", "answer", func(tx *store.Tx) (string, error) {
					return f.Answer(tx, Actor{"human", "human"}, itemID, "ack", "", "")
				}, 0)
				if specValue(t, f.Store.DB, "SELECT status||'/'||rev FROM ticket WHERE id='T-1'") != before || specValue(t, f.Store.DB, "SELECT count(*) FROM outbox") != outboxes {
					t.Fatal("answer changed ticket or sent doorbell")
				}
				pr["state"] = "MERGED"
				writeReadyPR(t, dir, pr)
				if err := f.passMerges(context.Background()); err != nil {
					t.Fatal(err)
				}
				if specValue(t, f.Store.DB, "SELECT status FROM ticket WHERE id='T-1'") != "merged" {
					t.Fatal("closed ref polling stopped")
				}
			}
		})
	}
}
func TestChecksRedOncePerHead(t *testing.T) {
	f, dir, pr := readyFixture(t, readyBinary(t))
	pr["checks"] = "FAILURE"
	writeReadyPR(t, dir, pr)
	for n := 0; n < 5; n++ {
		if n == 2 {
			gitSpec(t, filepath.Dir(f.Store.RepoPath), "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "fix")
			gitSpec(t, filepath.Dir(f.Store.RepoPath), "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
		}
		if n == 4 {
			head := gitSpec(t, filepath.Dir(f.Store.RepoPath), "rev-parse", "HEAD")
			request(t, f, "done", RequestArgs{Claim: 1, Ref: "17", SHA: head}, 0)
		}
		if err := f.passMerges(context.Background()); err != nil {
			t.Fatal(err)
		}
		want := "1"
		if n >= 2 {
			want = "2"
		}
		if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE ticket='T-1' AND text=? AND needs_worktree='T-1/c1'", "T-1: checks red, fix in "+f.Worktree("T-1", 1)); got != want {
			t.Fatalf("bells=%s want %s", got, want)
		}
		if n >= 2 {
			head := gitSpec(t, filepath.Dir(f.Store.RepoPath), "rev-parse", "HEAD")
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='checks_red' AND detail=?", head); got != "1" {
				t.Fatal("live head was not logged: " + got)
			}
		}
		if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='checks_red'"); got != want {
			t.Fatalf("red logs=%s want %s", got, want)
		}
	}
}
func TestReadyLandedStatesAndRetries(t *testing.T) {
	bin := readyBinary(t)
	for _, state := range []string{"MERGED", "CLOSED", "recover", "unknown"} {
		t.Run(state, func(t *testing.T) {
			f, dir, pr := readyFixture(t, bin)
			sleeps := 0
			old := readySleep
			readySleep = func(d time.Duration) {
				sleeps++
				if d != 5*time.Second {
					t.Fatal(d)
				}
			}
			defer func() { readySleep = old }()
			want := 3
			if state == "recover" || state == "unknown" {
				pr["landed_errors"] = 4
				if state == "recover" {
					pr["landed_errors"] = 2
					want = 0
				}
			} else {
				pr["state"] = state
			}
			writeReadyPR(t, dir, pr)
			out, _ := runReady(t, f, want)
			expected := 0
			if state == "recover" {
				expected = 2
			}
			if state == "unknown" {
				expected = 3
			}
			if sleeps != expected {
				t.Fatalf("sleeps=%d want %d\n%s", sleeps, expected, out)
			}
			if state == "MERGED" && !strings.Contains(out, "already landed") || state == "CLOSED" && !strings.Contains(out, "head current: closed") {
				t.Fatal(out)
			}
		})
	}
}
func TestDoneRefsDualWriteAndFallback(t *testing.T) {
	f := completedFactory(t)
	for _, ref := range []string{"42", "feature-x", "0"} {
		request(t, f, "done", RequestArgs{Claim: 1, Ref: ref, SHA: "head"}, 0)
		numeric := "NULL"
		if ref != "feature-x" {
			numeric = ref
		}
		if got := specValue(t, f.Store.DB, "SELECT done_ref||'/'||COALESCE(done_pr,'NULL') FROM ticket WHERE id='T-1'"); got != ref+"/"+numeric {
			t.Fatal(got)
		}
		if got := specValue(t, f.Store.DB, "SELECT ref||'/'||COALESCE(pr,'NULL')||'/'||head FROM assignment WHERE ticket='T-1' AND claim=1"); got != fmt.Sprintf("%s/%s/head", ref, numeric) {
			t.Fatal(got)
		}
	}
	if _, err := f.Store.DB.Exec("UPDATE ticket SET done_ref=NULL,done_pr=42"); err != nil {
		t.Fatal(err)
	}
	ticket, err := ReadTicket(f.Store.DB, "T-1")
	if err != nil || ticket.DoneRef.String != "42" {
		t.Fatalf("%+v %v", ticket, err)
	}
}

func TestAnswerRestoresBranchCompletion(t *testing.T) {
	f := completedFactory(t)
	request(t, f, "done", RequestArgs{Claim: 1, Ref: "feature-x", SHA: "head"}, 0)
	request(t, f, "needs-user", RequestArgs{Claim: 1, Question: "Proceed?"}, 0)
	id := specValue(t, f.Store.DB, "SELECT id FROM item WHERE kind='question'")
	ticketWrite(t, f, "human", "answer", func(tx *store.Tx) (string, error) { return f.Answer(tx, Actor{"human", "human"}, id, "yes", "", "") }, 0)
	if got := specValue(t, f.Store.DB, "SELECT status||'/'||COALESCE(done_ref,'NULL') FROM ticket WHERE id='T-1'"); got != "done/feature-x" {
		t.Fatal(got)
	}
}

func TestGitForgeMergeDetection(t *testing.T) {
	bin := readyBinary(t)
	for _, kind := range []string{"force-push", "carried-forward", "deleted-unmerged"} {
		t.Run(kind, func(t *testing.T) {
			f, _, _ := readyFixture(t, bin)
			f.Config.Forge = "git"
			repo := filepath.Dir(f.Store.RepoPath)
			commit := func() string {
				gitSpec(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "implementation")
				return gitSpec(t, repo, "rev-parse", "HEAD")
			}
			first := commit()
			gitSpec(t, repo, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
			request(t, f, "done", RequestArgs{Claim: 1, Ref: "jax/T-1-c1", SHA: first}, 0)
			if kind == "carried-forward" {
				assignTicket(t, f, "T-1", "worker-2")
			}
			if kind == "deleted-unmerged" {
				gitSpec(t, repo, "push", "-q", "origin", "--delete", "jax/T-1-c1")
			} else {
				landed := first
				if kind == "force-push" {
					// Isolate the assignment head guard: completion and gate match the new tip.
					landed = commit()
					gitSpec(t, repo, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
					if _, err := f.Store.DB.Exec("UPDATE ticket SET done_head_sha=? WHERE id='T-1'", landed); err != nil {
						t.Fatal(err)
					}
					detail := fmt.Sprintf(`{"ref":"jax/T-1-c1","head":%q}`, landed)
					if _, err := f.Store.DB.Exec("INSERT INTO log(at,actor,command,ticket,claim,kind,result,detail) VALUES('now','human','ready','T-1',1,'gate','pass',?)", detail); err != nil {
						t.Fatal(err)
					}
				}
				gitSpec(t, repo, "push", "-q", "origin", landed+":refs/heads/main")
				if kind == "carried-forward" {
					commit()
					gitSpec(t, repo, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
				}
			}
			for n := 0; n < 2; n++ {
				if err := f.passMerges(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			switch kind {
			case "force-push":
				if got := specValue(t, f.Store.DB, "SELECT status FROM ticket WHERE id='T-1'"); got != "merged" {
					t.Fatal(got)
				}
				if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE result='merged_ungated'"); got != "1" {
					t.Fatal(got)
				}
			case "carried-forward":
				if got := specValue(t, f.Store.DB, "SELECT pr_merged_seen FROM assignment WHERE claim=1"); got != "0" {
					t.Fatal(got)
				}
				if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='violation'"); got != "0" {
					t.Fatal(got)
				}
			case "deleted-unmerged":
				if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE kind='ref_closed'"); got != "1" {
					t.Fatal(got)
				}
				if got := specValue(t, f.Store.DB, "SELECT status FROM ticket WHERE id='T-1'"); got != "done" {
					t.Fatal(got)
				}
			}
		})
	}
}

func TestClosedItemBelongsToClaim(t *testing.T) {
	f, dir, pr := readyFixture(t, readyBinary(t))
	pr["state"] = "CLOSED"
	writeReadyPR(t, dir, pr)
	if err := f.passMerges(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Store.DB.Exec("UPDATE assignment SET ref='18' WHERE claim=1;UPDATE ticket SET done_ref='18' WHERE id='T-1'"); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"18": pr})
	if err := os.WriteFile(filepath.Join(dir, "prs.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.passMerges(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE kind='ref_closed' AND state='open'"); got != "1" {
		t.Fatal(got)
	}
}
func TestForgeOutboxRollback(t *testing.T) {
	bin := readyBinary(t)
	for _, kind := range []string{"merge", "red"} {
		t.Run(kind, func(t *testing.T) {
			f, dir, pr := readyFixture(t, bin)
			if kind == "merge" {
				assignTicket(t, f, "T-2", "worker-2")
				if _, err := f.Store.DB.Exec("UPDATE ticket SET status='done' WHERE id='T-2'"); err != nil {
					t.Fatal(err)
				}
				pr["state"] = "MERGED"
			} else {
				pr["checks"] = "FAILURE"
			}
			writeReadyPR(t, dir, pr)
			before := domainSnapshot(t, f.Store)
			if _, err := f.Store.DB.Exec("CREATE TRIGGER fail_forge_outbox BEFORE INSERT ON outbox WHEN NEW.ticket IS NOT NULL BEGIN SELECT RAISE(ABORT,'forge outbox failure'); END"); err != nil {
				t.Fatal(err)
			}
			err := f.passMerges(context.Background())
			if err == nil || !strings.Contains(err.Error(), "forge outbox failure") {
				t.Fatalf("wrong failure: %v", err)
			}
			if domainSnapshot(t, f.Store) != before {
				t.Fatal("failed outbox partially committed")
			}
			if _, err := f.Store.DB.Exec("DROP TRIGGER fail_forge_outbox"); err != nil {
				t.Fatal(err)
			}
			if err := f.passMerges(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE ticket IS NOT NULL AND (text LIKE '%: checks red,%' OR text LIKE '% merged, merge main%')"); got != "1" {
				t.Fatal(got)
			}
		})
	}
}
func TestReadyBareNumberIsTicketSelector(t *testing.T) {
	f, dir, _ := readyFixture(t, readyBinary(t))
	var out, stderr bytes.Buffer
	code, err := f.Ready(context.Background(), Actor{"human", "human"}, "17", &out, &stderr)
	if err != nil || code != 3 || strings.Count(out.String(), "FAIL ") != 5 || !strings.HasSuffix(out.String(), "SKIP 6 checks: no ticket\n") {
		t.Fatalf("%d %v %s", code, err, &out)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='gate' AND ticket IS NULL AND claim IS NULL"); got != "1" {
		t.Fatal(got)
	}
	if calls, err := os.ReadFile(filepath.Join(dir, "calls.jsonl")); err == nil {
		t.Fatalf("no-ticket called forge: %s", calls)
	}
}

func TestMergedCompletionFields(t *testing.T) {
	bin := readyBinary(t)
	for _, fields := range []string{"done_ref=NULL,done_pr=NULL", "done_ref='other'", "done_head_sha=NULL", "done_head_sha='other'", "done_spec_version=NULL", "done_family=NULL"} {
		t.Run(fields, func(t *testing.T) {
			f, dir, pr := readyFixture(t, bin)
			head := specValue(t, f.Store.DB, "SELECT done_head_sha FROM ticket WHERE id='T-1'")
			gateRow(t, f, 17, head, "pass", "now")
			if _, err := f.Store.DB.Exec("UPDATE ticket SET " + fields + " WHERE id='T-1'"); err != nil {
				t.Fatal(err)
			}
			pr["state"] = "MERGED"
			writeReadyPR(t, dir, pr)
			if err := f.passMerges(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE result='merged_ungated'"); got != "1" {
				t.Fatal(got)
			}
		})
	}
}
func TestChecksOnlyDoneRed(t *testing.T) {
	bin := readyBinary(t)
	for _, kind := range []string{"green", "pending", "unknown", "not-done", "replaced"} {
		t.Run(kind, func(t *testing.T) {
			f, dir, pr := readyFixture(t, bin)
			pr["checks"] = "FAILURE"
			switch kind {
			case "green":
				pr["checks"] = "SUCCESS"
			case "pending":
				pr["statusCheckRollup"] = []any{map[string]string{"state": "PENDING"}}
			case "unknown":
				pr["checks"] = "SUCCESS"
				pr["mergeable"] = "UNKNOWN"
			case "not-done":
				if _, err := f.Store.DB.Exec("UPDATE ticket SET status='in_progress' WHERE id='T-1'"); err != nil {
					t.Fatal(err)
				}
			case "replaced":
				assignTicket(t, f, "T-1", "worker-2")
			}
			writeReadyPR(t, dir, pr)
			if err := f.passMerges(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='checks_red'"); got != "0" {
				t.Fatal(got)
			}
			if kind == "not-done" || kind == "replaced" {
				calls, err := os.ReadFile(filepath.Join(dir, "calls.jsonl"))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(calls), "statusCheckRollup,mergeable") {
					t.Fatalf("checks called for noncurrent done claim: %s", calls)
				}
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE ticket IS NOT NULL AND (text LIKE '%: checks red,%' OR text LIKE '% merged, merge main%')"); got != "0" {
				t.Fatal(got)
			}
		})
	}
}

func TestForgeResultRecheckedAfterCall(t *testing.T) {
	bin := readyBinary(t)
	cases := []struct{ op, field, update string }{
		{"landed", "seen", "UPDATE assignment SET pr_merged_seen=1 WHERE ticket='T-1'"},
		{"landed", "ref", "UPDATE assignment SET ref='other' WHERE ticket='T-1'"},
		{"landed", "head", "UPDATE assignment SET head='other' WHERE ticket='T-1'"},
		{"landed", "merged", "UPDATE ticket SET status='merged' WHERE id='T-1'"},
		{"landed", "cancelled", "UPDATE ticket SET status='cancelled' WHERE id='T-1'"},
		{"checks", "status", "UPDATE ticket SET status='in_progress' WHERE id='T-1'"},
		{"checks", "claim", "UPDATE ticket SET claim=2 WHERE id='T-1'"},
		{"checks", "ref", "UPDATE ticket SET done_ref='other' WHERE id='T-1'"},
		{"checks", "head", "UPDATE ticket SET done_head_sha='other' WHERE id='T-1'"},
	}
	for _, tc := range cases {
		t.Run(tc.op+"/"+tc.field, func(t *testing.T) {
			f, _, _ := readyFixture(t, bin)
			dir := t.TempDir()
			started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
			head := specValue(t, f.Store.DB, "SELECT done_head_sha FROM ticket WHERE id='T-1'")
			script := `#!/bin/sh
IFS= read -r request
if [ "$1" = "$JAX_TEST_BLOCK_OP" ]; then
 : > "$JAX_TEST_STARTED"
 while [ ! -e "$JAX_TEST_RELEASE" ]; do sleep .01; done
fi
case "$1" in
landed) printf '{"state":"%s","head":"%s"}' "$JAX_TEST_LANDED" "$JAX_TEST_HEAD";;
checks) printf '{"state":"red","detail":"CI failed"}';;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "jax-forge-github"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("JAX_TEST_BLOCK_OP", tc.op)
			t.Setenv("JAX_TEST_STARTED", started)
			t.Setenv("JAX_TEST_RELEASE", release)
			t.Setenv("JAX_TEST_HEAD", head)
			state := "landed"
			if tc.op == "checks" {
				state = "open"
			}
			t.Setenv("JAX_TEST_LANDED", state)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- f.passMerges(ctx) }()
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, err := os.Stat(started); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("forge did not reach barrier")
				}
				time.Sleep(5 * time.Millisecond)
			}
			if _, err := f.Store.DB.Exec(tc.update); err != nil {
				t.Fatal(err)
			}
			before := domainSnapshot(t, f.Store)
			if err := os.WriteFile(release, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if domainSnapshot(t, f.Store) != before {
				t.Fatal("stale forge result changed state")
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind IN ('violation','checks_red')"); got != "0" {
				t.Fatal(got)
			}
		})
	}
}

func TestReadyLegacyAndAbsentRef(t *testing.T) {
	bin := readyBinary(t)
	for _, kind := range []string{"legacy", "absent", "empty"} {
		t.Run(kind, func(t *testing.T) {
			f, dir, _ := readyFixture(t, bin)
			fields := "done_ref=NULL"
			want := 0
			if kind == "absent" {
				fields += ",done_pr=NULL"
				want = 3
			}
			if kind == "empty" {
				fields = "done_ref=''"
				want = 3
			}
			if _, err := f.Store.DB.Exec("UPDATE ticket SET " + fields); err != nil {
				t.Fatal(err)
			}
			out, _ := runReady(t, f, want)
			if kind != "legacy" {
				if strings.Count(out, "FAIL ") != 5 || !strings.Contains(out, "SKIP 6 checks: no ticket") {
					t.Fatal(out)
				}
				if calls, err := os.ReadFile(filepath.Join(dir, "calls.jsonl")); err == nil {
					t.Fatalf("called forge without ref: %s", calls)
				}
			}
		})
	}
}
func TestRefInListAndExport(t *testing.T) {
	f := completedFactory(t)
	for _, ref := range []string{"feature-x", "42"} {
		request(t, f, "done", RequestArgs{Claim: 1, Ref: ref, SHA: "head"}, 0)
		var out bytes.Buffer
		if err := f.Read(context.Background(), Actor{"human", "human"}, "list", "T-1", false, &out); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "done_ref: "+ref) {
			t.Fatal(out.String())
		}
		if err := f.Export(context.Background()); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(filepath.Dir(f.Store.Path), "export", "tickets", "T-1.md"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), `"done_ref": "`+ref+`"`) {
			t.Fatalf("missing exported ref: %s", data)
		}
	}
}
