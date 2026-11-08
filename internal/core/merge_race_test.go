package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func mergeCommit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	gitSpec(t, repo, append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
	return gitSpec(t, repo, "rev-parse", "HEAD")
}

func mergeGate(t *testing.T, f Factory, ticket string, claim int, head, result string) {
	t.Helper()
	detail, _ := json.Marshal(map[string]string{"ref": "jax/" + ticket + "-c1", "head": head})
	if _, err := f.Store.DB.Exec("INSERT INTO log(at,actor,command,ticket,claim,kind,result,detail) VALUES('now','human','ready',?,?,'gate',?,?)", ticket, claim, result, string(detail)); err != nil {
		t.Fatal(err)
	}
}

func TestMergeAfterResubmittingLandedMain(t *testing.T) {
	f, _, _ := readyFixture(t, readyBinary(t))
	f.Config.Forge = "git"
	repo := filepath.Dir(f.Store.RepoPath)
	base := gitSpec(t, repo, "rev-parse", "HEAD")
	gated := mergeCommit(t, repo, "commit", "--allow-empty", "-qm", "implementation")
	gitSpec(t, repo, "push", "-q", "origin", gated+":refs/heads/jax/T-1-c1")
	request(t, f, "done", RequestArgs{Claim: 1, Ref: "jax/T-1-c1", SHA: gated}, 0)
	review := func(round int, head string) {
		ticketWrite(t, f, "dispatcher", "review", func(tx *store.Tx) (string, error) {
			return f.Review(tx, Actor{"dispatcher", "dispatcher"}, "T-1", 1, 1, round, head, reviewText(""))
		}, 0)
	}
	review(2, gated)
	runReady(t, f, 0)
	gitSpec(t, repo, "checkout", "-q", "--detach", base)
	mergeCommit(t, repo, "commit", "--allow-empty", "-qm", "other work on main")
	main := mergeCommit(t, repo, "merge", "--no-ff", "-qm", "merge gated work", gated)
	gitSpec(t, repo, "push", "-q", "origin", main+":refs/heads/main")
	// The worker fast-forwards to main after a delayed resubmit doorbell.
	gitSpec(t, repo, "push", "-q", "origin", main+":refs/heads/jax/T-1-c1")
	request(t, f, "done", RequestArgs{Claim: 1, Ref: "jax/T-1-c1", SHA: main}, 0)
	review(3, main)
	runReady(t, f, 3)
	for n := 0; n < 2; n++ {
		if err := f.passMerges(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for query, want := range map[string]string{
		"SELECT status FROM ticket WHERE id='T-1'":               "merged",
		"SELECT done_head_sha FROM ticket WHERE id='T-1'":        main,
		"SELECT head FROM assignment WHERE ticket='T-1'":         main,
		"SELECT count(*) FROM log WHERE result='merged_ungated'": "0",
		"SELECT count(*) FROM item WHERE kind='merged_ungated'":  "0",
	} {
		if got := specValue(t, f.Store.DB, query); got != want {
			t.Fatalf("%s = %s want %s", query, got, want)
		}
	}
}

func TestMergeGateRequiresLandedHeadForClaim(t *testing.T) {
	bin := readyBinary(t)
	for _, kind := range []string{"unrelated", "no-gate", "failed-only", "other-claim", "other-ticket", "other-kind", "empty-head", "older-pass"} {
		t.Run(kind, func(t *testing.T) {
			f, _, _ := readyFixture(t, bin)
			f.Config.Forge = "git"
			repo := filepath.Dir(f.Store.RepoPath)
			base := gitSpec(t, repo, "rev-parse", "HEAD")
			if kind == "older-pass" {
				mergeGate(t, f, "T-1", 1, base, "pass")
			}
			gated := mergeCommit(t, repo, "commit", "--allow-empty", "-qm", "reviewed work")
			gitSpec(t, repo, "push", "-q", "origin", gated+":refs/heads/jax/T-1-c1")
			request(t, f, "done", RequestArgs{Claim: 1, Ref: "jax/T-1-c1", SHA: gated}, 0)
			mergeGate(t, f, "T-1", 1, gated, "pass")
			gitSpec(t, repo, "checkout", "-q", "--detach", base)
			unrelated := mergeCommit(t, repo, "commit", "--allow-empty", "-qm", "unreviewed work")
			landed := unrelated
			switch kind {
			case "no-gate":
				if _, err := f.Store.DB.Exec("DELETE FROM log WHERE kind='gate'"); err != nil {
					t.Fatal(err)
				}
			case "failed-only":
				mergeGate(t, f, "T-1", 1, landed, "fail")
			case "other-claim":
				mergeGate(t, f, "T-1", 2, landed, "pass")
			case "other-ticket":
				mergeGate(t, f, "T-2", 1, landed, "pass")
			case "other-kind":
				mergeGate(t, f, "T-1", 1, landed, "pass")
				if _, err := f.Store.DB.Exec("UPDATE log SET kind='side_effect' WHERE id=(SELECT MAX(id) FROM log)"); err != nil {
					t.Fatal(err)
				}
			case "empty-head":
				mergeGate(t, f, "T-1", 1, "", "pass")
			case "older-pass":
				landed = gated
				mergeGate(t, f, "T-1", 1, unrelated, "pass")
			}
			gitSpec(t, repo, "push", "-q", "--force", "origin", landed+":refs/heads/jax/T-1-c1", landed+":refs/heads/main")
			if kind != "unrelated" {
				request(t, f, "done", RequestArgs{Claim: 1, Ref: "jax/T-1-c1", SHA: landed}, 0)
			}
			trace := ""
			if kind == "older-pass" {
				dir := t.TempDir()
				trace = filepath.Join(dir, "calls")
				wrapper := "#!/bin/sh\nIFS= read -r request\nprintf '%s\\n' \"$request\" >> \"$JAX_TEST_FORGE_TRACE\"\nprintf '%s\\n' \"$request\" | \"$JAX_TEST_REAL_FORGE\" \"$@\"\n"
				if err := os.WriteFile(filepath.Join(dir, "jax-forge-git"), []byte(wrapper), 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("JAX_TEST_REAL_FORGE", filepath.Join(filepath.Dir(bin), "jax-forge-git"))
				t.Setenv("JAX_TEST_FORGE_TRACE", trace)
				t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			for n := 0; n < 2; n++ {
				if err := f.passMerges(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			want := "1"
			if kind == "older-pass" {
				want = "0"
			}
			for _, query := range []string{"SELECT count(*) FROM log WHERE result='merged_ungated'", "SELECT count(*) FROM item WHERE kind='merged_ungated'"} {
				if got := specValue(t, f.Store.DB, query); got != want {
					t.Fatalf("%s = %s want %s", query, got, want)
				}
			}
			if got := specValue(t, f.Store.DB, "SELECT status FROM ticket WHERE id='T-1'"); got != "merged" {
				t.Fatal(got)
			}
			if trace != "" {
				data, err := os.ReadFile(trace)
				if err != nil {
					t.Fatal(err)
				}
				calls := strings.Split(strings.TrimSpace(string(data)), "\n")
				if len(calls) != 3 {
					t.Fatalf("expected detection then newest gates until a pass: %s", data)
				}
				for i, head := range []string{"", unrelated, gated} {
					var call struct{ Head string }
					if err := json.Unmarshal([]byte(calls[i]), &call); err != nil || call.Head != head {
						t.Fatalf("call %d: %s want %s", i, calls[i], head)
					}
				}
			}
		})
	}
}

func TestMergeDoorbellSkipsLandedDoneHead(t *testing.T) {
	f, _, _ := readyFixture(t, readyBinary(t))
	f.Config.Forge = "git"
	repo := filepath.Dir(f.Store.RepoPath)
	base := gitSpec(t, repo, "rev-parse", "HEAD")
	assignTicket(t, f, "T-2", "worker-2")
	addSpecTicket(t, f.Store, "T-3", "done", "worker-3")
	if _, err := f.Store.DB.Exec("INSERT INTO assignment(ticket,claim,owner,base_sha,ref,head,at) VALUES('T-3',1,'worker-3',?,'jax/T-3-c1','','now')", base); err != nil {
		t.Fatal(err)
	}
	first := mergeCommit(t, repo, "commit", "--allow-empty", "-qm", "first ticket")
	second := mergeCommit(t, repo, "commit", "--allow-empty", "-qm", "second ticket")
	gitSpec(t, repo, "push", "-q", "origin", first+":refs/heads/jax/T-1-c1", second+":refs/heads/jax/T-2-c1", second+":refs/heads/main")
	third := mergeCommit(t, repo, "commit", "--allow-empty", "-qm", "unmerged ticket")
	gitSpec(t, repo, "push", "-q", "origin", third+":refs/heads/jax/T-3-c1")
	for id, head := range map[string]string{"T-1": first, "T-2": second, "T-3": third} {
		if _, err := f.Store.DB.Exec("UPDATE assignment SET ref=?,head=? WHERE ticket=?; UPDATE ticket SET status='done',done_ref=?,done_head_sha=? WHERE id=?", "jax/"+id+"-c1", head, id, "jax/"+id+"-c1", head, id); err != nil {
			t.Fatal(err)
		}
		mergeGate(t, f, id, 1, head, "pass")
	}
	if err := f.passMerges(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT group_concat(DISTINCT agent) FROM outbox WHERE text LIKE '%merge main and resubmit'"); got != "worker-3" {
		t.Fatalf("resubmit recipients = %s", got)
	}
	if err := f.passMerges(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"T-1", "T-2"} {
		if got := specValue(t, f.Store.DB, "SELECT status FROM ticket WHERE id=?", id); got != "merged" {
			t.Fatalf("%s: %s", id, got)
		}
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE result='merged_ungated'"); got != "0" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT status FROM ticket WHERE id='T-3'"); got != "done" {
		t.Fatal(got)
	}
}
