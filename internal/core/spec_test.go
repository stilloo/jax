package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stilloo/jax/internal/store"
)

const originalSpec = "[S-1] Original\n[R-1] Original decision\n"
const amendedSpec = "[S-1] Amended\n[R-2] New decision\n"
const amendment = "diff --git a/design.md b/design.md\n--- a/design.md\n+++ b/design.md\n@@ -1,2 +1,2 @@\n-[S-1] Original\n-[R-1] Original decision\n+[S-1] Amended\n+[R-2] New decision\n"

func gitSpec(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
func specFixture(t *testing.T) (*store.Store, Spec) {
	t.Helper()
	t.Setenv("JAX_HOME", t.TempDir())
	t.Setenv("JAX_TEST_NOW", "2026-11-05T00:00:00Z")
	repo := t.TempDir()
	gitSpec(t, repo, "init", "-q")
	commitSpec(t, repo)
	s, err := store.Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	s.Clock = Config{TestClock: true}.Clock()
	t.Cleanup(func() { s.Close() })
	return s, Spec{GitDir: s.RepoPath, Dir: filepath.Join(filepath.Dir(s.Path), "spec")}
}
func commitSpec(t *testing.T, repo string) {
	t.Helper()
	gitSpec(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "basis")
}
func specValue(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	var value string
	if err := db.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}
func specWrite(t *testing.T, s *store.Store, fn func(*store.Tx) (string, error), want int) store.Result {
	t.Helper()
	result, err := s.Write(context.Background(), store.Request{Actor: "human/terminal", Command: "spec test"}, fn)
	code := result.Code
	if err != nil {
		code = store.ExitCode(err)
	}
	if code != want {
		t.Fatalf("result=%+v error=%v code=%d want=%d", result, err, code, want)
	}
	return result
}
func addSpecTicket(t *testing.T, s *store.Store, id, status, owner string) {
	t.Helper()
	_, err := s.DB.Exec("INSERT INTO ticket(id,title,body,epoch,owns,status,owner,claim,spec_read,done_pr,done_ref,done_head_sha,done_spec_version,done_family,rev,updated_at) VALUES(?,?,?,1,'[\"S-1\"]',?,NULLIF(?,''),1,1,12,'12','abc',1,'openai',7,'before')", id, id, "body", status, owner)
	if err != nil {
		t.Fatal(err)
	}
}
func freezeSpec(t *testing.T, s *store.Store, spec Spec) {
	t.Helper()
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Freeze(tx, originalSpec, FreezeArgs{}) }, 0)
}
func proposeSpec(t *testing.T, s *store.Store, spec Spec, why string, tickets []string, patch string) string {
	t.Helper()
	return specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Propose(tx, why, tickets, patch, ProposalArgs{}) }, 0).Result
}

func TestFreezeSpec(t *testing.T) {
	s, spec := specFixture(t)
	for _, text := range []string{"no requirements\n", " [S-1] indented\n", "[S-x] invalid\n"} {
		specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Freeze(tx, text, FreezeArgs{}) }, 3)
	}
	if got := specValue(t, s.DB, "SELECT count(*) FROM spec"); got != "0" {
		t.Fatal("invalid freeze created version")
	}
	specWrite(t, s, func(tx *store.Tx) (string, error) {
		result, err := spec.Freeze(tx, originalSpec, FreezeArgs{})
		if err != nil {
			return result, err
		}
		data, err := os.ReadFile(filepath.Join(spec.Dir, "v1.md"))
		if err != nil || string(data) != originalSpec {
			t.Fatalf("version file missing before commit: %s, %v", data, err)
		}
		return result, nil
	}, 0)
	if got := specValue(t, s.DB, "SELECT reserved FROM spec WHERE version=1"); got != `["[R-1] Original decision"]` {
		t.Fatalf("reserved=%s", got)
	}
	if got := specValue(t, s.DB, "SELECT affects FROM spec WHERE version=1"); got != `["*"]` {
		t.Fatalf("affects=%s", got)
	}
	if got := specValue(t, s.DB, "SELECT basis_commit FROM spec WHERE version=1"); got != gitSpec(t, filepath.Dir(spec.GitDir), "rev-parse", "HEAD") {
		t.Fatalf("basis=%s", got)
	}
	if got := specValue(t, s.DB, "SELECT created_at||'/'||actor FROM spec WHERE version=1"); got != "2026-11-05T00:00:00Z/human/terminal" {
		t.Fatalf("metadata=%s", got)
	}
	addSpecTicket(t, s, "T-1", "open", "")
	before := time.Unix(1000, 0)
	path := filepath.Join(spec.Dir, "v1.md")
	if err := os.Chtimes(path, before, before); err != nil {
		t.Fatal(err)
	}
	result := specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Freeze(tx, originalSpec, FreezeArgs{}) }, 0)
	if result.Result != "no-op" {
		t.Fatalf("repeat=%+v", result)
	}
	info, err := os.Stat(path)
	if err != nil || !info.ModTime().Equal(before) {
		t.Fatalf("immutable version rewritten: %v, %v", info, err)
	}
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Freeze(tx, amendedSpec, FreezeArgs{}) }, 3)
	if got := specValue(t, s.DB, "SELECT count(*) FROM spec"); got != "1" {
		t.Fatal("live refreeze created version")
	}
	if _, err := s.DB.Exec("UPDATE ticket SET status='merged'"); err != nil {
		t.Fatal(err)
	}
	addSpecTicket(t, s, "T-2", "cancelled", "")
	commitSpec(t, filepath.Dir(spec.GitDir))
	if err := os.WriteFile(filepath.Join(spec.Dir, "v2.md"), []byte("orphan"), 0600); err != nil {
		t.Fatal(err)
	}
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Freeze(tx, "[S-2] Next epoch\n", FreezeArgs{}) }, 0)
	data, err := os.ReadFile(filepath.Join(spec.Dir, "v2.md"))
	if err != nil || string(data) != "[S-2] Next epoch\n" {
		t.Fatalf("orphan not replaced: %s, %v", data, err)
	}
	if got := specValue(t, s.DB, "SELECT reserved FROM spec WHERE version=2"); got != "[]" {
		t.Fatalf("reserved=%s", got)
	}
	epoch, err := Epoch(s.DB)
	if err != nil || epoch != 2 {
		t.Fatalf("epoch=%d, %v", epoch, err)
	}
	if got := specValue(t, s.DB, "SELECT basis_commit FROM spec WHERE version=2"); got != gitSpec(t, filepath.Dir(spec.GitDir), "rev-parse", "HEAD") {
		t.Fatalf("basis=%s", got)
	}
}
func TestFreezeRecoversOrphanAfterRollback(t *testing.T) {
	s, spec := specFixture(t)
	if _, err := s.DB.Exec("CREATE TRIGGER fail_request BEFORE INSERT ON log BEGIN SELECT RAISE(ABORT,'request failure'); END"); err != nil {
		t.Fatal(err)
	}
	_, err := s.Write(context.Background(), store.Request{Actor: "human/terminal", Command: "spec freeze"}, func(tx *store.Tx) (string, error) { return spec.Freeze(tx, originalSpec, FreezeArgs{}) })
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) || sqliteErr.Code() != 1811 {
		t.Fatalf("want SQLITE_CONSTRAINT_TRIGGER, got %v", err)
	}
	if got := specValue(t, s.DB, "SELECT count(*) FROM spec"); got != "0" {
		t.Fatal("failed commit retained version")
	}
	if data, err := os.ReadFile(filepath.Join(spec.Dir, "v1.md")); err != nil || string(data) != originalSpec {
		t.Fatalf("missing orphan: %s, %v", data, err)
	}
	if _, err := s.DB.Exec("DROP TRIGGER fail_request"); err != nil {
		t.Fatal(err)
	}
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Freeze(tx, amendedSpec, FreezeArgs{}) }, 0)
	if data, err := os.ReadFile(filepath.Join(spec.Dir, "v1.md")); err != nil || string(data) != amendedSpec {
		t.Fatalf("orphan not replaced: %s, %v", data, err)
	}
}
func TestProposalValidationAndDeduplication(t *testing.T) {
	s, spec := specFixture(t)
	freezeSpec(t, s, spec)
	addSpecTicket(t, s, "T-1", "assigned", "worker-1")
	addSpecTicket(t, s, "T-2", "open", "")
	for _, tc := range []struct {
		tickets []string
		patch   string
		code    int
	}{
		{[]string{"T-1"}, "bad patch", 3}, {[]string{"missing"}, amendment, 4},
	} {
		specWrite(t, s, func(tx *store.Tx) (string, error) {
			return spec.Propose(tx, "reason", tc.tickets, tc.patch, ProposalArgs{})
		}, tc.code)
	}
	for _, status := range []string{"merged", "cancelled"} {
		if _, err := s.DB.Exec("UPDATE ticket SET status=? WHERE id='T-1'", status); err != nil {
			t.Fatal(err)
		}
		specWrite(t, s, func(tx *store.Tx) (string, error) {
			return spec.Propose(tx, "reason", []string{"T-1"}, amendment, ProposalArgs{})
		}, 3)
	}
	if _, err := s.DB.Exec("UPDATE ticket SET status='assigned' WHERE id='T-1'"); err != nil {
		t.Fatal(err)
	}
	first := proposeSpec(t, s, spec, "reason", []string{"T-1"}, amendment)
	if first != "N-1" {
		t.Fatalf("first id=%s", first)
	}
	if body := specValue(t, s.DB, "SELECT body FROM item WHERE id=?", first); body != "reason\n\ntickets: T-1\n\n"+amendment {
		t.Fatalf("body=%q", body)
	}
	if again := proposeSpec(t, s, spec, "reason", []string{"T-1"}, amendment); again != first {
		t.Fatalf("duplicate=%s", again)
	}
	other := proposeSpec(t, s, spec, "another reason", []string{"T-1"}, amendment)
	if other == first {
		t.Fatal("different metadata was deduplicated")
	}
	if another := proposeSpec(t, s, spec, "reason", []string{"T-2"}, amendment); another == first {
		t.Fatal("different tickets were deduplicated")
	}
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, other) }, 0)
	if again := proposeSpec(t, s, spec, "reason", []string{"T-1"}, amendment); again != first {
		t.Fatal("content retry was revalidated against a later version")
	}
}
func TestAcceptSpec(t *testing.T) {
	s, spec := specFixture(t)
	freezeSpec(t, s, spec)
	for _, tc := range []struct{ id, status, owner string }{{"T-1", "done", "worker-1"}, {"T-2", "needs_user", "worker-2"}, {"T-3", "blocked", "worker-3"}, {"T-4", "in_progress", "worker-4"}, {"T-5", "done", "worker-5"}, {"T-6", "open", ""}} {
		addSpecTicket(t, s, tc.id, tc.status, tc.owner)
	}
	if _, err := s.DB.Exec("INSERT INTO assignment(ticket,claim,owner,base_sha,pr,at) VALUES('T-1',1,'worker-1','abc',12,'before')"); err != nil {
		t.Fatal(err)
	}
	id := proposeSpec(t, s, spec, "change requirements", []string{"T-1", "T-2", "T-3", "T-4", "T-6"}, amendment)
	commitSpec(t, filepath.Dir(spec.GitDir))
	t.Setenv("JAX_TEST_NOW", "2026-11-06T00:00:00Z")
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, id) }, 0)
	if data, err := os.ReadFile(filepath.Join(spec.Dir, "v2.md")); err != nil || string(data) != amendedSpec {
		t.Fatalf("version bytes=%q, %v", data, err)
	}
	if got := specValue(t, s.DB, "SELECT text FROM spec WHERE version=2"); got != amendedSpec {
		t.Fatalf("stored text=%q", got)
	}
	if got := specValue(t, s.DB, "SELECT reserved FROM spec WHERE version=2"); got != `["[R-2] New decision"]` {
		t.Fatalf("reserved=%s", got)
	}
	if got := specValue(t, s.DB, "SELECT affects FROM spec WHERE version=2"); got != `["T-1","T-2","T-3","T-4","T-6"]` {
		t.Fatalf("affects=%s", got)
	}
	if got := specValue(t, s.DB, "SELECT basis_commit FROM spec WHERE version=2"); got != gitSpec(t, filepath.Dir(spec.GitDir), "rev-parse", "HEAD") {
		t.Fatalf("basis=%s", got)
	}
	if epoch, err := Epoch(s.DB); err != nil || epoch != 1 {
		t.Fatalf("epoch=%d, %v", epoch, err)
	}
	for id, status := range map[string]string{"T-1": "assigned", "T-2": "needs_user", "T-3": "blocked"} {
		if got := specValue(t, s.DB, "SELECT status FROM ticket WHERE id=?", id); got != status {
			t.Fatalf("%s status=%s", id, got)
		}
		if got := specValue(t, s.DB, "SELECT count(*) FROM ticket WHERE id=? AND done_pr IS NULL AND done_ref IS NULL AND done_head_sha IS NULL AND done_spec_version IS NULL AND done_family IS NULL AND rev=8 AND updated_at='2026-11-06T00:00:00Z'", id); got != "1" {
			t.Fatalf("%s completion not cleared atomically", id)
		}
	}
	if got := specValue(t, s.DB, "SELECT count(*) FROM ticket WHERE id='T-5' AND status='done' AND done_pr=12 AND done_head_sha='abc' AND done_spec_version=1 AND done_family='openai' AND rev=7 AND updated_at='before'"); got != "1" {
		t.Fatal("unlisted ticket was written")
	}
	if got := specValue(t, s.DB, "SELECT pr FROM assignment WHERE ticket='T-1'"); got != "12" {
		t.Fatal("assignment PR was cleared")
	}
	if got := specValue(t, s.DB, "SELECT count(*) FROM outbox WHERE text='spec v2, reread' AND needs_worktree IS NULL AND delivered_at IS NULL AND ticket=(SELECT id FROM ticket WHERE owner=outbox.agent)"); got != "4" {
		t.Fatalf("queued outbox=%s", got)
	}
	if got := specValue(t, s.DB, "SELECT group_concat(agent,',') FROM (SELECT agent FROM outbox ORDER BY agent)"); got != "worker-1,worker-2,worker-3,worker-4" {
		t.Fatalf("notified owners=%s", got)
	}
	if got := specValue(t, s.DB, "SELECT count(*) FROM ticket WHERE id IN ('T-4','T-6') AND rev=7 AND updated_at='before'"); got != "2" {
		t.Fatal("listed tickets outside completion states were written")
	}
	if got := specValue(t, s.DB, "SELECT state||'/'||answered_by||'/'||answered_at FROM item WHERE id=?", id); got != "accepted/human/terminal/2026-11-06T00:00:00Z" {
		t.Fatalf("item=%s", got)
	}
	if got := specValue(t, s.DB, "SELECT fork||'/'||pick||'/'||why FROM taste"); got != "change requirements/accepted/change requirements" {
		t.Fatalf("taste=%s", got)
	}
	for _, tc := range []struct {
		id   string
		want bool
	}{{"T-1", true}, {"T-2", true}, {"T-3", true}, {"T-4", true}, {"T-6", true}, {"T-5", false}} {
		stale, by, err := Stale(s.DB, tc.id)
		if err != nil || stale != tc.want || stale && by != 2 {
			t.Fatalf("%s stale=%v by=%d err=%v", tc.id, stale, by, err)
		}
	}
}
func TestConflictingProposalAndReject(t *testing.T) {
	s, spec := specFixture(t)
	freezeSpec(t, s, spec)
	addSpecTicket(t, s, "T-1", "assigned", "worker-1")
	a := proposeSpec(t, s, spec, "first", []string{"T-1"}, amendment)
	b := proposeSpec(t, s, spec, "second", []string{"T-1"}, strings.ReplaceAll(amendment, "Amended", "Other change"))
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, a) }, 0)
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, b) }, 3)
	if got := specValue(t, s.DB, "SELECT count(*) FROM spec"); got != "2" {
		t.Fatal("conflict created version")
	}
	if got := specValue(t, s.DB, "SELECT state FROM item WHERE id=?", b); got != "open" {
		t.Fatalf("conflicting item state=%s", got)
	}
	if _, err := os.Stat(filepath.Join(spec.Dir, "v3.md")); !os.IsNotExist(err) {
		t.Fatalf("conflict wrote version file: %v", err)
	}
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Reject(tx, b, "keep first") }, 0)
	if got := specValue(t, s.DB, "SELECT state||'/'||answer||'/'||answered_by FROM item WHERE id=?", b); got != "rejected/keep first/human/terminal" {
		t.Fatalf("rejected item=%s", got)
	}
	if got := specValue(t, s.DB, "SELECT fork||'/'||pick||'/'||why FROM taste WHERE item=?", b); got != "second/rejected/keep first" {
		t.Fatalf("taste=%s", got)
	}
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Reject(tx, b, "again") }, 3)
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, b) }, 3)
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, "missing") }, 4)
}
func TestStale(t *testing.T) {
	for _, tc := range []struct {
		name    string
		read    int
		affects [][]string
		want    bool
		by      int
	}{
		{"never amended", 1, nil, false, 0}, {"listed in v2", 1, [][]string{{"T-1"}}, true, 2},
		{"both unread amendments list ticket", 1, [][]string{{"T-1"}, {"T-1"}}, true, 2},
		{"later amendment excludes ticket", 1, [][]string{{"T-1"}, {"T-2"}}, true, 2},
		{"reread through v3", 3, [][]string{{"T-1"}, {"T-2"}}, false, 0},
		{"reread through v2 then listed", 2, [][]string{{"T-1"}, {"T-1"}}, true, 3},
		{"refreeze", 1, [][]string{{"*"}}, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, spec := specFixture(t)
			freezeSpec(t, s, spec)
			addSpecTicket(t, s, "T-1", "assigned", "worker-1")
			if _, err := s.DB.Exec("UPDATE ticket SET spec_read=? WHERE id='T-1'", tc.read); err != nil {
				t.Fatal(err)
			}
			for i, affects := range tc.affects {
				data, _ := json.Marshal(affects)
				if _, err := s.DB.Exec("INSERT INTO spec(version,text,basis_commit,affects,reserved,created_at,actor) VALUES(?,'text','sha',?,'[]','now','human/terminal')", i+2, string(data)); err != nil {
					t.Fatal(err)
				}
			}
			got, by, err := Stale(s.DB, "T-1")
			if err != nil || got != tc.want || by != tc.by {
				t.Fatalf("stale=%v by=%d err=%v; want %v,%d", got, by, err, tc.want, tc.by)
			}
		})
	}
}

func TestPatchPreservesBytes(t *testing.T) {
	config := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(config, []byte("[core]\nautocrlf = true\n[apply]\nwhitespace = fix\nignoreWhitespace = change\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	for _, tc := range []struct{ name, text, patch, want string }{
		{"patch lacks final newline", originalSpec, strings.TrimSuffix(amendment, "\n"), amendedSpec},
		{"no final newline", "[S-1] Original", "--- a/a.md\n+++ b/a.md\n@@ -1 +1 @@\n-[S-1] Original\n\\ No newline at end of file\n+[S-1] Changed\n\\ No newline at end of file\n", "[S-1] Changed"},
		{"header-like content and whitespace", "[S-1] Req\n-- old\n", "--- a/a.md\n+++ b/a.md\n@@ -1,2 +1,2 @@\n [S-1] Req\n--- old\n+++ new  \n", "[S-1] Req\n++ new  \n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := applySpecPatch(context.Background(), tc.text, tc.patch)
			if err != nil || got != tc.want {
				t.Fatalf("applied=%q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestOnlyOpenProposals(t *testing.T) {
	s, spec := specFixture(t)
	freezeSpec(t, s, spec)
	addSpecTicket(t, s, "T-1", "assigned", "worker-1")
	body := "reason\n\ntickets: T-1\n\n" + amendment
	if _, err := s.DB.Exec("INSERT INTO item(id,kind,body,spec_version,created_at,created_by) VALUES('N-7','question',?,1,'now','worker-1')", body); err != nil {
		t.Fatal(err)
	}
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, "N-7") }, 3)
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Reject(tx, "N-7", "no") }, 3)
	id := proposeSpec(t, s, spec, "reason", []string{"T-1"}, amendment)
	if id != "N-8" {
		t.Fatalf("item sequence=%s", id)
	}
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, id) }, 0)
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, id) }, 3)
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Reject(tx, id, "no") }, 3)
	stale, by, err := Stale(s.DB, "missing")
	var missing store.NotFound
	if stale || by != 0 || !errors.As(err, &missing) {
		t.Fatalf("missing ticket stale=%v by=%d err=%v", stale, by, err)
	}
}

func TestProposalBodyValidation(t *testing.T) {
	s, spec := specFixture(t)
	freezeSpec(t, s, spec)
	addSpecTicket(t, s, "T-1", "done", "worker-1")
	addSpecTicket(t, s, "T-2", "done", "worker-2")
	for _, why := range []string{"reason\n\ntickets: T-2", "reason\n\ncontinued"} {
		specWrite(t, s, func(tx *store.Tx) (string, error) {
			return spec.Propose(tx, why, []string{"T-1"}, amendment, ProposalArgs{})
		}, 3)
	}
	for _, tickets := range [][]string{nil, {}, {""}} {
		specWrite(t, s, func(tx *store.Tx) (string, error) {
			return spec.Propose(tx, "reason", tickets, amendment, ProposalArgs{})
		}, 3)
	}
	if got := specValue(t, s.DB, "SELECT count(*) FROM item"); got != "0" {
		t.Fatal("invalid proposal was stored")
	}
	why := "reason with literal tickets: T-2\ncontinued"
	id := proposeSpec(t, s, spec, why, []string{"T-1", "T-1"}, amendment)
	body := specValue(t, s.DB, "SELECT body FROM item WHERE id=?", id)
	if body != why+"\n\ntickets: T-1\n\n"+amendment {
		t.Fatalf("canonical body=%q", body)
	}
	p, err := proposalBody(body)
	parsedWhy, tickets, patch := p.Why, p.Tickets, p.Patch
	if err != nil || parsedWhy != why || len(tickets) != 1 || tickets[0] != "T-1" || patch != amendment {
		t.Fatalf("round trip: %q %v %q %v", parsedWhy, tickets, patch, err)
	}
	if same := proposeSpec(t, s, spec, why, []string{"T-1"}, amendment); same != id {
		t.Fatalf("canonical retry=%s want %s", same, id)
	}
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, id) }, 0)
	if got := specValue(t, s.DB, "SELECT affects FROM spec WHERE version=2"); got != `["T-1"]` {
		t.Fatalf("affects=%s", got)
	}
	if got := specValue(t, s.DB, "SELECT count(*) FROM outbox WHERE agent='worker-1'"); got != "1" {
		t.Fatalf("duplicate doorbells=%s", got)
	}
	if got := specValue(t, s.DB, "SELECT count(*) FROM ticket WHERE id='T-2' AND status='done' AND rev=7 AND updated_at='before'"); got != "1" {
		t.Fatal("unlisted ticket changed")
	}
}

func TestProposalPatchWithoutFinalNewline(t *testing.T) {
	s, spec := specFixture(t)
	freezeSpec(t, s, spec)
	addSpecTicket(t, s, "T-1", "done", "worker-1")
	patch := strings.TrimSuffix(amendment, "\n")
	id := proposeSpec(t, s, spec, "reason", []string{"T-1"}, patch)
	if got := specValue(t, s.DB, "SELECT body FROM item WHERE id=?", id); got != "reason\n\ntickets: T-1\n\n"+patch {
		t.Fatalf("stored patch was altered: %q", got)
	}
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, id) }, 0)
	if got := specValue(t, s.DB, "SELECT text FROM spec WHERE version=2"); got != amendedSpec {
		t.Fatalf("applied bytes=%q", got)
	}
}

func TestAcceptSkipsTerminalTickets(t *testing.T) {
	s, spec := specFixture(t)
	freezeSpec(t, s, spec)
	for i, id := range []string{"T-1", "T-2", "T-3"} {
		addSpecTicket(t, s, id, "done", []string{"worker-1", "worker-2", "worker-3"}[i])
	}
	id := proposeSpec(t, s, spec, "reason", []string{"T-1", "T-2", "T-3"}, amendment)
	if _, err := s.DB.Exec("UPDATE ticket SET status=CASE id WHEN 'T-2' THEN 'merged' ELSE 'cancelled' END WHERE id IN ('T-2','T-3')"); err != nil {
		t.Fatal(err)
	}
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, id) }, 0)
	if got := specValue(t, s.DB, "SELECT affects FROM spec WHERE version=2"); got != `["T-1","T-2","T-3"]` {
		t.Fatalf("affects=%s", got)
	}
	if got := specValue(t, s.DB, "SELECT count(*) FROM ticket WHERE id IN ('T-2','T-3') AND status IN ('merged','cancelled') AND done_pr=12 AND done_head_sha='abc' AND done_spec_version=1 AND done_family='openai' AND rev=7 AND updated_at='before'"); got != "2" {
		t.Fatal("terminal ticket was written")
	}
	if got := specValue(t, s.DB, "SELECT count(*) FROM outbox"); got != "1" {
		t.Fatalf("doorbells=%s", got)
	}
	if got := specValue(t, s.DB, "SELECT agent FROM outbox"); got != "worker-1" {
		t.Fatalf("notified owner=%s", got)
	}
}

func TestPatchRejectsMultipleFiles(t *testing.T) {
	s, spec := specFixture(t)
	freezeSpec(t, s, spec)
	addSpecTicket(t, s, "T-1", "done", "worker-1")
	extra := "diff --git a/added.md b/added.md\nnew file mode 100644\n--- /dev/null\n+++ b/added.md\n@@ -0,0 +1 @@\n+New file\n"
	result := specWrite(t, s, func(tx *store.Tx) (string, error) {
		return spec.Propose(tx, "reason", []string{"T-1"}, amendment+extra, ProposalArgs{})
	}, 3)
	if result.Result != "rejected:patch must touch exactly one file" {
		t.Fatalf("result=%q; want rejected:patch must touch exactly one file", result.Result)
	}
	if got := specValue(t, s.DB, "SELECT count(*) FROM item"); got != "0" {
		t.Fatal("multi-file proposal was stored")
	}
}

func TestPatchIgnoresGlobalWhitespaceMatching(t *testing.T) {
	config := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(config, []byte("[apply]\nignoreWhitespace = change\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	patch := "--- a/spec.md\n+++ b/spec.md\n@@ -1,2 +1,2 @@\n [S-1] A  B\n-Old\n+New\n"
	_, err := applySpecPatch(context.Background(), "[S-1] A B\nOld\n", patch)
	var rejected store.Rejected
	if !errors.As(err, &rejected) {
		t.Fatalf("whitespace mismatch error=%v", err)
	}
}

func TestPatchGitFailuresAreRetryable(t *testing.T) {
	for _, tc := range []struct {
		name, phase, status string
		code                int
	}{
		{"init failure", "init", "128", 1}, {"apply failure", "apply", "2", 1},
		{"patch refusal", "apply", "1", 3}, {"corrupt patch", "apply", "128", 3},
		{"canceled apply", "apply", "wait", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, spec := specFixture(t)
			freezeSpec(t, s, spec)
			addSpecTicket(t, s, "T-1", "done", "worker-1")
			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			originalPath := os.Getenv("PATH")
			dir := t.TempDir()
			signal := filepath.Join(t.TempDir(), "started")
			script := `#!/bin/sh
if [ "$3" = "$JAX_TEST_GIT_PHASE" ]; then
 if [ "$JAX_TEST_GIT_EXIT" = wait ]; then
  : > "$JAX_TEST_GIT_SIGNAL"
  exec /bin/sleep 30
 fi
 exit "$JAX_TEST_GIT_EXIT"
fi
exec "$JAX_TEST_REAL_GIT" "$@"
`
			if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("JAX_TEST_REAL_GIT", realGit)
			t.Setenv("JAX_TEST_GIT_PHASE", tc.phase)
			t.Setenv("JAX_TEST_GIT_EXIT", tc.status)
			t.Setenv("JAX_TEST_GIT_SIGNAL", signal)
			t.Setenv("PATH", dir+string(os.PathListSeparator)+originalPath)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var started chan bool
			if tc.status == "wait" {
				started = make(chan bool, 1)
				go func() {
					deadline := time.Now().Add(2 * time.Second)
					for time.Now().Before(deadline) {
						if _, err := os.Stat(signal); err == nil {
							started <- true
							cancel()
							return
						}
						time.Sleep(5 * time.Millisecond)
					}
					started <- false
					cancel()
				}()
			}
			req := store.Request{Actor: "human/terminal", Command: "spec propose", RID: "git-result"}
			fn := func(tx *store.Tx) (string, error) {
				result, err := spec.Propose(tx, "reason", []string{"T-1"}, amendment, ProposalArgs{})
				if tc.status == "wait" && tx.Context().Err() != nil && !errors.Is(err, context.Canceled) {
					t.Errorf("rule hid context cancellation: %v", err)
				}
				return result, err
			}
			result, err := s.Write(ctx, req, fn)
			if started != nil && !<-started {
				t.Fatal("apply process did not start")
			}
			code := result.Code
			if err != nil {
				code = store.ExitCode(err)
			}
			if code != tc.code {
				t.Fatalf("result=%+v err=%v code=%d want=%d", result, err, code, tc.code)
			}
			if tc.status == "wait" && !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled apply error=%v", err)
			}
			wantLog := "0"
			if tc.code == 3 {
				wantLog = "1"
			}
			if got := specValue(t, s.DB, "SELECT count(*) FROM log WHERE rid=?", req.RID); got != wantLog {
				t.Fatalf("request logs=%s want %s", got, wantLog)
			}
			t.Setenv("PATH", originalPath)
			replay, err := s.Write(context.Background(), req, fn)
			if err != nil {
				t.Fatal(err)
			}
			if tc.code == 3 {
				if !replay.Replayed || replay.Code != 3 {
					t.Fatalf("refusal replay=%+v", replay)
				}
			} else if replay.Replayed || replay.Code != 0 || replay.Result != "N-1" {
				t.Fatalf("transient retry=%+v", replay)
			}
		})
	}
}
