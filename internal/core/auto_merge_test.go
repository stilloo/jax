package core

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

// TestPassAutoMergesLightTickets runs the pass against the real git forge
// and a real remote: a ready ticket of a light-process spec lands on main,
// any other spec waits for the human, a refused merge is not retried, an
// unknown one is, and a stale or moving gate merges nothing.
func TestPassAutoMergesLightTickets(t *testing.T) {
	bin := readyBinary(t)
	light := "Process: light\n[S-1] greets\n"
	for _, tc := range []struct {
		name, spec  string
		movedMain   bool
		setup       func(t *testing.T, f Factory, head string)
		merged      bool
		attempts    string
		attemptSays string
	}{
		{name: "light", spec: "# hello\n\nProcess: light\n\n[S-1] greets\n", merged: true, attempts: "1", attemptSays: "merged"},
		{name: "full", spec: "# hello\n\nProcess: full\n\n[S-1] greets\n", attempts: "0"},
		{name: "indented marker", spec: "# hello\n\n  Process: light\n\n[S-1] greets\n", attempts: "0"},
		{name: "moved main", spec: "Process: light\n[S-1] greets\n", movedMain: true, attempts: "1", attemptSays: "refused"},
		// A spec amendment after the listed gate makes it obsolete.
		{name: "obsolete gate", spec: light, attempts: "0", setup: func(t *testing.T, f Factory, head string) {
			if _, err := f.Store.DB.Exec(`INSERT INTO spec(text,basis_commit,affects,reserved,created_at,actor) VALUES(?,'x','["T-1"]','[]','now','human')`, light); err != nil {
				t.Fatal(err)
			}
		}},
		// A completion written while the gate runs voids what it vouched for.
		{name: "changed during gate", spec: light, attempts: "0", setup: func(t *testing.T, f Factory, head string) {
			old := autoMergeGate
			autoMergeGate = func(f Factory, ctx context.Context, a Actor, id string, out, stderr io.Writer) (int, error) {
				code, err := old(f, ctx, a, id, out, stderr)
				f.Store.DB.Exec("UPDATE ticket SET rev=rev+1 WHERE id=?", id)
				return code, err
			}
			t.Cleanup(func() { autoMergeGate = old })
		}},
		// A refusal of an earlier head does not hold back a resubmitted one.
		{name: "earlier head refused", spec: light, merged: true, attempts: "2", attemptSays: "merged", setup: func(t *testing.T, f Factory, head string) {
			detail, _ := json.Marshal(map[string]string{"ref": "jax/T-1-c1", "head": "0000000000000000000000000000000000000000"})
			if _, err := f.Store.DB.Exec("INSERT INTO log(at,actor,command,ticket,claim,kind,result,detail) VALUES('now','pass',?,'T-1',1,'side_effect','refused',?)", autoMergeCommand, string(detail)); err != nil {
				t.Fatal(err)
			}
		}},
		// An unknown result is not a decision, so the head is tried again.
		{name: "after unknown", spec: light, merged: true, attempts: "2", attemptSays: "merged", setup: func(t *testing.T, f Factory, head string) {
			detail, _ := json.Marshal(map[string]string{"ref": "jax/T-1-c1", "head": head})
			if _, err := f.Store.DB.Exec("INSERT INTO log(at,actor,command,ticket,claim,kind,result,detail) VALUES('now','pass',?,'T-1',1,'side_effect','unknown',?)", autoMergeCommand, string(detail)); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, _ := readyFixture(t, bin)
			f.Config.Forge = "git"
			repo := filepath.Dir(f.Store.RepoPath)
			base := gitSpec(t, repo, "rev-parse", "HEAD")
			gated := mergeCommit(t, repo, "commit", "--allow-empty", "-qm", "reviewed work")
			gitSpec(t, repo, "push", "-q", "origin", gated+":refs/heads/jax/T-1-c1")
			request(t, f, "done", RequestArgs{Claim: 1, Ref: "jax/T-1-c1", SHA: gated}, 0)
			mergeGate(t, f, "T-1", 1, gated, "pass")
			if _, err := f.Store.DB.Exec("UPDATE spec SET text=? WHERE version=(SELECT done_spec_version FROM ticket WHERE id='T-1')", tc.spec); err != nil {
				t.Fatal(err)
			}
			if tc.setup != nil {
				tc.setup(t, f, gated)
			}
			if tc.movedMain {
				gitSpec(t, repo, "checkout", "-q", "--detach", base)
				moved := mergeCommit(t, repo, "commit", "--allow-empty", "-qm", "other work on main")
				gitSpec(t, repo, "push", "-q", "origin", moved+":refs/heads/main")
			}
			remoteMain := func() string {
				return strings.Fields(gitSpec(t, repo, "ls-remote", "origin", "refs/heads/main"))[0]
			}
			before := remoteMain()
			for n := 0; n < 2; n++ {
				if err := f.passAutoMerges(context.Background()); err != nil {
					t.Fatal(err)
				}
				if err := f.passMerges(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			status := specValue(t, f.Store.DB, "SELECT status FROM ticket WHERE id='T-1'")
			if tc.merged && (remoteMain() != gated || status != "merged") {
				t.Fatalf("main=%s status=%s, want main at %s and merged", remoteMain(), status, gated)
			}
			if !tc.merged && (remoteMain() != before || status != "done") {
				t.Fatalf("main=%s status=%s, want main unchanged at %s and done", remoteMain(), status, before)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE command='pass auto merge'"); got != tc.attempts {
				t.Fatalf("attempts=%s want %s", got, tc.attempts)
			}
			if tc.attemptSays != "" {
				if got := specValue(t, f.Store.DB, "SELECT result FROM log WHERE command='pass auto merge' ORDER BY id DESC LIMIT 1"); got != tc.attemptSays {
					t.Fatalf("attempt result=%s want %s", got, tc.attemptSays)
				}
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE result='merged_ungated'"); got != "0" {
				t.Fatalf("auto merge was recorded as ungated: %s", got)
			}
		})
	}
}
