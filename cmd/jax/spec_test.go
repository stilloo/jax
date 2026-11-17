package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type cliFixture struct {
	binary, repo, home string
	env                []string
}

func newCLIFixture(t *testing.T) cliFixture {
	t.Helper()
	f := cliFixture{binary: filepath.Join(t.TempDir(), "jax"), repo: t.TempDir(), home: t.TempDir()}
	if out, err := exec.Command("go", "build", "-o", f.binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "JAX_") {
			f.env = append(f.env, entry)
		}
	}
	f.env = append(f.env, "JAX_HOME="+f.home, "JAX_TEST_NOW=2026-11-05T00:00:00Z")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", f.repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %v: %s", err, out)
		}
	}
	git("init", "-q")
	git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "basis")
	config := "runtime='fake'\ntest_clock=true\n[[agent]]\nname='dispatcher'\nrole='dispatcher'\n[[agent]]\nname='worker-1'\nrole='worker'\n"
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		f.env = append(f.env, key+"="+t.TempDir())
	}
	return f
}
func (f cliFixture) run(t *testing.T, actor string, code int, args ...string) string {
	return f.runAt(t, f.repo, actor, code, args...)
}
func (f cliFixture) runAt(t *testing.T, cwd, actor string, code int, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.binary, args...)
	cmd.WaitDelay = time.Second
	cmd.Dir = cwd
	cmd.Env = append(append([]string{}, f.env...), "JAX_AGENT="+actor)
	out, err := cmd.CombinedOutput()
	got := 0
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatal(err)
		}
		got = exit.ExitCode()
	}
	if got != code {
		t.Fatalf("jax %v: exit=%d want=%d output=%s", args, got, code, out)
	}
	return strings.TrimSpace(string(out))
}
func (f cliFixture) database(t *testing.T) *sql.DB {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(f.home, "stores", "*", "jax.db"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("store paths=%v, %v", paths, err)
	}
	db, err := sql.Open("sqlite", paths[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}
func cliValue(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	var value string
	if err := db.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}
func TestSpecCLI(t *testing.T) {
	f := newCLIFixture(t)
	text := "[S-1] Original\n[R-1] Decision\n"
	path := filepath.Join(f.repo, "input.md")
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "spec", "freeze", path)
	files, err := filepath.Glob(filepath.Join(f.home, "stores", "*", "spec", "v1.md"))
	if err != nil || len(files) != 1 {
		t.Fatalf("version files=%v, %v", files, err)
	}
	if data, err := os.ReadFile(files[0]); err != nil || string(data) != text {
		t.Fatalf("file=%q, %v", data, err)
	}
	if out := f.run(t, "", 0, "spec", "freeze", path); out != "no-op" {
		t.Fatalf("identical freeze=%q", out)
	}
	// Replay must work even when the original input file no longer exists.
	f.run(t, "", 0, "--rid", "freeze-request", "spec", "freeze", path)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if out := f.run(t, "", 0, "spec", "freeze", path, "--rid", "freeze-request"); out != "already applied: no-op" {
		t.Fatalf("replay=%q", out)
	}
	f.run(t, "worker-1", 3, "spec", "freeze", path)
	db := f.database(t)
	if got := cliValue(t, db, "SELECT created_at FROM spec WHERE version=1"); got != "2026-11-05T00:00:00Z" {
		t.Fatalf("configured clock=%s", got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE rid='freeze-request'"); got != "1" {
		t.Fatalf("replay logs=%s", got)
	}
	if _, err := db.Exec("INSERT INTO ticket(id,title,body,epoch,owns,status,owner,claim,spec_read,updated_at) VALUES('T-1','title','body',1,'[\"S-1\"]','assigned','worker-1',1,1,'before')"); err != nil {
		t.Fatal(err)
	}
	patch := "--- a/other.md\n+++ b/other.md\n@@ -1,2 +1,2 @@\n-[S-1] Original\n+[S-1] Changed\n [R-1] Decision\n"
	patchPath := filepath.Join(f.repo, "change.patch")
	if err := os.WriteFile(patchPath, []byte(patch), 0600); err != nil {
		t.Fatal(err)
	}
	id := f.run(t, "worker-1", 0, "spec", "propose", "--patch", patchPath, "--tickets", "T-1", "reason")
	if id != "N-1" {
		t.Fatalf("proposal=%q", id)
	}
	out := f.run(t, "dispatcher", 3, "spec", "accept", id, "--rid", "denied-accept")
	if out != "rejected:not allowed for dispatcher" {
		t.Fatalf("refusal=%q", out)
	}
	if got := cliValue(t, db, "SELECT result FROM log WHERE rid='denied-accept'"); got != "rejected:not allowed for dispatcher" {
		t.Fatalf("refusal log=%s", got)
	}
	if out := f.run(t, "", 3, "spec", "accept", id, "--rid", "denied-accept"); out != "already applied: rejected:not allowed for dispatcher" {
		t.Fatalf("rejected replay=%q", out)
	}
	f.run(t, "", 0, "spec", "accept", id)
	if got := cliValue(t, db, "SELECT count(*) FROM outbox WHERE delivered_at IS NULL"); got != "1" {
		t.Fatalf("queued outbox=%s", got)
	}
	if data, err := os.ReadFile(filepath.Join(filepath.Dir(files[0]), "v2.md")); err != nil || string(data) != strings.Replace(text, "Original", "Changed", 1) {
		t.Fatalf("accepted file=%q, %v", data, err)
	}
	patch = strings.ReplaceAll(patch, "Original", "Changed")
	patch = strings.ReplaceAll(patch, "+[S-1] Changed", "+[S-1] Again")
	if err := os.WriteFile(patchPath, []byte(patch), 0600); err != nil {
		t.Fatal(err)
	}
	id = f.run(t, "worker-1", 0, "spec", "propose", "--patch", patchPath, "--tickets", "T-1", "second")
	f.run(t, "worker-1", 3, "spec", "reject", id, "no")
	f.run(t, "", 0, "spec", "reject", id, "keep accepted")
	if got := cliValue(t, db, "SELECT state FROM item WHERE id=?", id); got != "rejected" {
		t.Fatalf("item state=%s", got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM taste"); got != "2" {
		t.Fatalf("taste rows=%s", got)
	}
	f.run(t, "worker-1", 4, "spec", "propose", "--patch", patchPath, "--tickets", "missing", "unknown ticket")
}
func TestSpecCLIRequestIDPositions(t *testing.T) {
	f := newCLIFixture(t)
	path := filepath.Join(f.repo, "spec.md")
	if err := os.WriteFile(path, []byte("[S-1] Spec\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--rid", "one", "spec", "freeze", path}, {"spec", "--rid=two", "freeze", path}, {"spec", "freeze", path, "--rid", "three"}} {
		f.run(t, "", 0, args...)
		if out := f.run(t, "", 0, args...); !strings.HasPrefix(out, "already applied: ") {
			t.Fatalf("replay=%q", out)
		}
	}
	if got := cliValue(t, f.database(t), "SELECT count(*) FROM log"); got != "3" {
		t.Fatalf("request logs=%s", got)
	}
}

func TestCommandFlagTerminator(t *testing.T) {
	f := newCLIFixture(t)
	text := "[S-1] Preserve flag-like arguments\n"
	if err := os.WriteFile(filepath.Join(f.repo, "--help"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	if out := f.run(t, "", 0, "spec", "freeze", "--rid", "terminator-freeze", "--", "--help"); out != "applied" {
		t.Fatalf("flag-like file was not frozen: %s", out)
	}
	f.run(t, "", 1, "spec", "freeze", "")
	db := f.database(t)
	if got := cliValue(t, db, "SELECT text FROM spec WHERE version=1"); got != text {
		t.Fatalf("frozen text=%q", got)
	}
	if _, err := db.Exec("INSERT INTO item(id,kind,body,spec_version,created_at,created_by) VALUES('N-1','question','ask',1,'now','worker-1')"); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "answer", "--source", "--", "--", "N-1", "--why")
	if got := cliValue(t, db, "SELECT answer||'/'||answer_source FROM item WHERE id='N-1'"); got != "--why/--" {
		t.Fatalf("flag value and positional arguments=%q", got)
	}
}

func TestFreezeExplicitTicketsAtomically(t *testing.T) {
	f := newCLIFixture(t)
	outside := t.TempDir()
	spec := filepath.Join(outside, "approved.md")
	tickets := filepath.Join(outside, "approved.toml")
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(spec, "[S-1] Approved requirement\n")
	write(tickets, "[[ticket]]\nid='T-1'\nowns=['S-2']\n")
	f.run(t, "", 3, "spec", "freeze", spec, "--tickets", tickets)
	db := f.database(t)
	for _, table := range []string{"spec", "ticket"} {
		if got := cliValue(t, db, "SELECT count(*) FROM "+table); got != "0" {
			t.Fatalf("partial %s=%s", table, got)
		}
	}
	paths, err := filepath.Glob(filepath.Join(f.home, "stores", "*", "spec", "v*.md"))
	if err != nil || len(paths) != 0 {
		t.Fatalf("published invalid spec: %v %v", paths, err)
	}
	write(tickets, "[[ticket]]\nid='T-1'\nowns=['S-1']\n")
	write(spec, "Not a valid spec\n")
	f.run(t, "", 3, "spec", "freeze", spec, "--tickets", tickets)
	if got := cliValue(t, db, "SELECT count(*) FROM ticket"); got != "0" {
		t.Fatal(got)
	}
	write(spec, "[S-1] Approved requirement\n")
	f.run(t, "", 1, "spec", "freeze", spec, "--tickets", filepath.Join(outside, "absent.toml"))
	if got := cliValue(t, db, "SELECT count(*) FROM spec"); got != "0" {
		t.Fatal(got)
	}
	f.run(t, "", 0, "spec", "freeze", spec, "--tickets", tickets)
	if got := cliValue(t, db, "SELECT text FROM spec"); got != "[S-1] Approved requirement\n" {
		t.Fatal(got)
	}
	if got := cliValue(t, db, "SELECT id FROM ticket"); got != "T-1" {
		t.Fatal(got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM kv WHERE key LIKE 'cut_pending:%'"); got != "0" {
		t.Fatal(got)
	}
	if got := f.run(t, "", 4, "send", "architect", "Hello"); !strings.Contains(got, "architect") {
		t.Fatal(got)
	}
	f.run(t, "", 0, "whoami")
}

func TestFreezeSameSpecWithTicketsRejected(t *testing.T) {
	f := newCLIFixture(t)
	dir := t.TempDir()
	spec := filepath.Join(dir, "approved.md")
	tickets := filepath.Join(dir, "tickets.toml")
	if err := os.WriteFile(spec, []byte("[S-1] Approved requirement\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tickets, []byte("[[ticket]]\nid='T-1'\nowns=['S-1']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "spec", "freeze", spec)
	out := f.run(t, "", 3, "spec", "freeze", spec, "--tickets", tickets)
	if !strings.Contains(out, "spec is already frozen") || !strings.Contains(out, "jax ticket add") {
		t.Fatal(out)
	}
	db := f.database(t)
	if got := cliValue(t, db, "SELECT count(*) FROM spec"); got != "1" {
		t.Fatal(got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM ticket"); got != "0" {
		t.Fatal(got)
	}
	if got := f.run(t, "", 0, "spec", "freeze", spec); got != "no-op" {
		t.Fatal(got)
	}
	f.run(t, "dispatcher", 0, "ticket", "add", tickets)
	if got := cliValue(t, db, "SELECT id FROM ticket"); got != "T-1" {
		t.Fatal(got)
	}
}
