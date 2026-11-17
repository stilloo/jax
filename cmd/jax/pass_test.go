package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func passFixture(t *testing.T) cliFixture {
	t.Helper()
	f, _ := liveCLIFixture(t)
	bin := filepath.Dir(f.binary)
	if out, err := exec.Command("go", "build", "-o", filepath.Join(bin, "gh"), "../../drills/fakegh").CombinedOutput(); err != nil {
		t.Fatalf("build gh: %v %s", err, out)
	}
	for _, name := range []string{"git", "github"} {
		if out, err := exec.Command("go", "build", "-o", filepath.Join(bin, "jax-forge-"+name), "../../cmd/jax-forge-"+name).CombinedOutput(); err != nil {
			t.Fatalf("build forge: %v %s", err, out)
		}
	}
	configPath := filepath.Join(f.home, "config.toml")
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, append([]byte("forge='github'\n"), config...), 0600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	remote := gitCLI(t, f.repo, "remote", "get-url", "origin")
	ssh, _ := filepath.Abs("../../drills/testdata/ssh")
	t.Setenv("GIT_SSH_COMMAND", "sh "+ssh)
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	t.Setenv("JAX_FAKE_GH_REMOTE", remote)
	f.env = append(f.env, "JAX_FAKE_GH="+dir, "JAX_FAKE_GH_REMOTE="+remote, "GIT_SSH_COMMAND=sh "+ssh, "GIT_SSH_VARIANT=ssh")
	gitCLI(t, f.repo, "remote", "set-url", "origin", "git@github.invalid:fixture/repo.git")
	if err := os.WriteFile(filepath.Join(dir, "prs.json"), []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	return f
}
func ghState(t *testing.T, f cliFixture, prs string) {
	t.Helper()
	for _, entry := range f.env {
		if strings.HasPrefix(entry, "JAX_FAKE_GH=") {
			if err := os.WriteFile(filepath.Join(strings.TrimPrefix(entry, "JAX_FAKE_GH="), "prs.json"), []byte(prs), 0600); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatal("missing fake gh dir")
}
func doneCLI(t *testing.T, f cliFixture, ticket, owner string, pr int) string {
	t.Helper()
	f.run(t, "", 0, "assign", ticket, owner)
	f.run(t, owner, 0, "req", "start", ticket, "--claim", "1")
	head := gitCLI(t, f.repo, "rev-parse", "HEAD")
	f.run(t, owner, 0, "req", "done", ticket, "--claim", "1", "--ref", fmt.Sprint(pr), "--sha", head)
	gitCLI(t, f.repo, "push", "-q", "origin", head+":refs/heads/jax/"+ticket+"-c1")
	return head
}
func TestPassAssignmentOrder(t *testing.T) {
	f := passFixture(t)
	db := f.database(t)
	head := gitCLI(t, f.repo, "rev-parse", "HEAD")
	if _, err := db.Exec(`UPDATE ticket SET deps='["T-wait"]' WHERE id='T-1'; UPDATE ticket SET status='merged' WHERE id='T-2';
 INSERT INTO ticket(id,title,body,epoch,owns,status,owner,claim,spec_read,updated_at) VALUES
 ('T-wait','wait','',1,'[]','blocked',NULL,0,1,'2000-01-01T00:00:00Z'),
 ('T-3','old','',1,'[]','open',NULL,0,1,'2026-11-06T00:00:00Z'),
 ('T-20','new','',1,'[]','open',NULL,0,1,'2000-01-01T00:00:00Z'),
 ('T-0','last','',1,'[]','open',NULL,0,1,'1900-01-01T00:00:00Z'),
 ('T-busy','busy','',1,'[]','assigned','worker-1',1,1,'2000-01-01T00:00:00Z');
 INSERT INTO assignment(ticket,claim,owner,base_sha,at) VALUES('T-busy',1,'worker-1',?,'2026-11-05T00:00:00Z'); CREATE INDEX ticket_open_order ON ticket(status,id)`, head); err != nil {
		t.Fatal(err)
	}
	f.run(t, "timer", 0, "pass")
	if got := cliValue(t, db, "SELECT status||'/'||COALESCE(owner,'NULL')||'/'||claim FROM ticket WHERE id='T-3'"); got != "assigned/worker-2/1" {
		t.Fatalf("oldest assignment=%s", got)
	}
	for _, id := range []string{"T-1", "T-20", "T-0"} {
		if got := cliValue(t, db, "SELECT status FROM ticket WHERE id=?", id); got != "open" {
			t.Fatalf("%s assigned unexpectedly: %s", id, got)
		}
	}
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='violation' AND actor='pass'"); got != "0" {
		t.Fatal("pass recorded a human violation")
	}
	if got := cliValue(t, db, "SELECT base_sha FROM assignment WHERE ticket='T-3'"); got != head {
		t.Fatalf("base=%s", got)
	}
	if got := cliValue(t, db, "SELECT value FROM kv WHERE key='last_pass_at'"); got != "2026-11-05T00:00:00Z" {
		t.Fatalf("last pass=%s", got)
	}
}
func TestPassWorktreeRepair(t *testing.T) {
	f := passFixture(t)
	db := f.database(t)
	paths, _ := filepath.Glob(filepath.Join(f.home, "stores", "*", "jax.db"))
	key := filepath.Base(filepath.Dir(paths[0]))
	path := filepath.Join(f.home, "worktrees", key, "T-1-c1")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("obstruction"), 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "assign", "T-1", "worker-1")
	if got := cliValue(t, db, "SELECT count(*) FROM outbox WHERE delivered_at IS NULL AND attempts=0"); got != "1" {
		t.Fatalf("pending=%s", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	scenario := `[[agent.worker-1.step]]
on='T-1 assigned'
cd='{worktree T-1 1}'
run=[['git','rev-parse','HEAD'],['jax','req','start','T-1','--claim','1']]
`
	if err := os.WriteFile(filepath.Join(fakeDirCLI(f), "scenario.toml"), []byte(scenario), 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "pass")
	if got := cliValue(t, db, "SELECT status FROM ticket WHERE id='T-1'"); got != "in_progress" {
		t.Fatalf("repair delivery=%s", got)
	}
	if got := gitCLI(t, path, "rev-parse", "HEAD"); got != cliValue(t, db, "SELECT base_sha FROM assignment WHERE ticket='T-1'") {
		t.Fatal("repaired from wrong base")
	}
	f.run(t, "", 0, "pass")
	data, err := os.ReadFile(filepath.Join(fakeDirCLI(f), "log.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(data), `"text":"T-1 assigned`); got != 1 {
		t.Fatalf("duplicate repair doorbells=%d: %s", got, data)
	}
}
func TestPassMergeDetection(t *testing.T) {
	for _, kind := range []string{"ungated", "gated", "wrong-head", "pushed-head", "cleared", "gh-failure", "old-claim", "dirty"} {
		t.Run(kind, func(t *testing.T) {
			f := passFixture(t)
			head := doneCLI(t, f, "T-1", "worker-1", 17)
			db := f.database(t)
			if kind == "old-claim" {
				f.run(t, "", 0, "assign", "T-1", "worker-2")
				gitCLI(t, f.repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "late old-claim work")
				gitCLI(t, f.repo, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
			} else {
				doneCLI(t, f, "T-2", "worker-2", 18)
			}
			paths, _ := filepath.Glob(filepath.Join(f.home, "stores", "*", "jax.db"))
			path := filepath.Join(f.home, "worktrees", filepath.Base(filepath.Dir(paths[0])), "T-1-c1")
			if kind == "dirty" {
				if err := os.WriteFile(filepath.Join(path, "untracked"), []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "gated" || kind == "wrong-head" || kind == "pushed-head" || kind == "cleared" {
				gateHead := head
				if kind == "pushed-head" {
					gitCLI(t, path, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "pushed after done")
					gitCLI(t, path, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
					gateHead = gitCLI(t, path, "rev-parse", "HEAD")
				}
				if kind == "wrong-head" {
					gateHead = "other"
				}
				if _, err := db.Exec(`INSERT INTO log(at,actor,command,ticket,claim,kind,result,detail) VALUES('2026-11-05T00:00:00Z','pass','ready','T-1',1,'gate','pass',?)`, fmt.Sprintf(`{"ref":"17","head":%q}`, gateHead)); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "cleared" {
				if _, err := db.Exec("UPDATE ticket SET done_pr=NULL,done_ref=NULL,done_head_sha=NULL,done_spec_version=NULL,done_family=NULL,status='assigned' WHERE id='T-1'"); err != nil {
					t.Fatal(err)
				}
			}
			if kind != "gh-failure" {
				ghState(t, f, `{"17":{"branch":"jax/T-1-c1","state":"MERGED","checks":"SUCCESS"},"18":{"branch":"jax/T-2-c1","state":"OPEN","checks":"SUCCESS"}}`)
			}
			f.run(t, "", 0, "pass")
			if kind == "gh-failure" {
				if got := cliValue(t, db, "SELECT status||'/'||pr_merged_seen FROM ticket JOIN assignment ON ticket.id=assignment.ticket WHERE ticket.id='T-1' AND assignment.claim=1"); got != "done/0" {
					t.Fatalf("unknown transitioned=%s", got)
				}
				if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='side_effect' AND result LIKE 'failed:%'"); got != "2" {
					t.Fatal("unknown forge failure not logged for each claim")
				}
				return
			}
			if kind == "old-claim" {
				if got := cliValue(t, db, "SELECT status||'/'||claim FROM ticket WHERE id='T-1'"); got != "assigned/2" {
					t.Fatalf("old claim changed ticket=%s", got)
				}
				f.run(t, "", 0, "pass")
				if got := cliValue(t, db, "SELECT count(*) FROM item WHERE kind='old_claim_merged'"); got != "1" {
					t.Fatalf("old merge items=%s", got)
				}
				return
			}
			if got := cliValue(t, db, "SELECT status FROM ticket WHERE id='T-1'"); got != "merged" {
				t.Fatalf("merged PR status=%s", got)
			}
			want := "1"
			if kind == "gated" || kind == "pushed-head" || kind == "cleared" {
				want = "0"
			}
			if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='violation' AND result='merged_ungated'"); got != want {
				t.Fatalf("ungated=%s want %s", got, want)
			}
			if got := cliValue(t, db, "SELECT count(*) FROM outbox WHERE text='T-2: T-1 merged, merge main and resubmit' AND ticket='T-2' AND needs_worktree='T-2/c1' AND delivered_at IS NOT NULL"); got != "1" {
				t.Fatalf("merge-main outbox=%s", got)
			}
			_, err := os.Stat(path)
			if kind == "dirty" {
				if err != nil {
					t.Fatal("dirty worktree removed")
				}
				if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='side_effect' AND detail LIKE '%worktree remove%'"); got != "1" {
					t.Fatalf("dirty removal logs=%s", got)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("merged worktree remains: %v", err)
			}
			f.run(t, "", 0, "pass")
			if got := cliValue(t, db, "SELECT count(*) FROM outbox WHERE text='T-2: T-1 merged, merge main and resubmit'"); got != "1" {
				t.Fatalf("duplicate merge notification=%s", got)
			}
		})
	}
}
func TestPassNudgeAndStop(t *testing.T) {
	f := passFixture(t)
	f.run(t, "", 0, "assign", "T-1", "worker-1")
	db := f.database(t)
	if _, err := db.Exec("UPDATE agent SET nudged_at=NULL,stop_for='T-old/c1:lost' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	count := func(want string) {
		t.Helper()
		if got := cliValue(t, db, "SELECT count(*) FROM outbox WHERE text LIKE 'T-1 assigned,%'"); got != want {
			t.Fatalf("nudges=%s want %s", got, want)
		}
	}
	f.run(t, "", 0, "pass")
	count("2")
	if got := cliValue(t, db, "SELECT count(*) FROM agent WHERE name='worker-1' AND stop_for IS NULL"); got != "1" {
		t.Fatal("stop not cleared")
	}
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='stop' AND json_extract(detail,'$.for')='T-old/c1:lost' AND json_extract(detail,'$.stopped')=0"); got != "1" {
		t.Fatalf("stop logs=%s", got)
	}
	f.run(t, "", 0, "pass")
	count("2")
	worktrees, err := filepath.Glob(filepath.Join(f.home, "worktrees", "*", "T-1-c1"))
	if err != nil || len(worktrees) != 1 {
		t.Fatalf("assignment worktrees=%v: %v", worktrees, err)
	}
	if out, stderr := hookCLI(t, f, worktrees[0], "worker-1", "prompt", "{}"); out != "" || stderr != "" {
		t.Fatalf("assignment prompt hook: %s %s", out, stderr)
	}
	for _, at := range []string{"00:05:00", "00:10:00", "00:15:00"} {
		f.env = append(f.env, "JAX_TEST_NOW=2026-11-05T"+at+"Z")
		f.run(t, "", 0, "pass")
	}
	count("3")
}
func TestPassLock(t *testing.T) {
	f := passFixture(t)
	doneCLI(t, f, "T-1", "worker-1", 17)
	ghState(t, f, `{"17":{"branch":"jax/T-1-c1","state":"OPEN"}}`)
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	release := filepath.Join(dir, "release")
	wrapper := "#!/bin/sh\nif [ \"$JAX_TEST_HOLD\" = 1 ]; then touch \"$JAX_TEST_STARTED\"; while [ ! -e \"$JAX_TEST_RELEASE\" ]; do sleep 0.02; done; fi\nexec \"$JAX_TEST_GH_REAL\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "PATH="+dir+string(os.PathListSeparator)+filepath.Dir(f.binary)+string(os.PathListSeparator)+os.Getenv("PATH"), "JAX_TEST_STARTED="+started, "JAX_TEST_RELEASE="+release, "JAX_TEST_GH_REAL="+filepath.Join(filepath.Dir(f.binary), "gh"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.binary, "pass")
	cmd.Dir = f.repo
	cmd.Env = append(append([]string{}, f.env...), "JAX_TEST_HOLD=1")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { os.WriteFile(release, nil, 0600); cmd.Wait() }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first pass did not enter gh")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := f.run(t, "", 0, "pass"); got != "pass already running" {
		t.Fatalf("second pass=%s", got)
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("first pass: %v %s", err, &out)
	}
}
func TestPassCrashRecovery(t *testing.T) {
	for _, hook := range []string{"after-spawn", "after-repairs"} {
		t.Run(hook, func(t *testing.T) {
			f := newCLIFixture(t)
			attachCLIOrigin(t, f)
			bin := filepath.Dir(f.binary)
			if out, err := exec.Command("go", "build", "-o", filepath.Join(bin, "jax-runtime-fake"), "../jax-runtime-fake").CombinedOutput(); err != nil {
				t.Fatalf("fake: %v %s", err, out)
			}
			fake := t.TempDir()
			f.env = append(f.env, "JAX_FAKE_DIR="+fake, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			crashed := f
			crashed.env = append(append([]string{}, f.env...), "JAX_TEST_CRASH="+hook)
			crashed.run(t, "", 86, "pass")
			db := f.database(t)
			if got := cliValue(t, db, "PRAGMA quick_check"); got != "ok" {
				t.Fatal(got)
			}
			if hook == "after-spawn" {
				if got := cliValue(t, db, "SELECT spawn_gen||'/'||COALESCE(handle,'NULL') FROM agent WHERE name='dispatcher'"); got != "0/NULL" {
					t.Fatalf("spawn persisted early=%s", got)
				}
			}
			f.run(t, "", 0, "pass")
			data, err := os.ReadFile(filepath.Join(fake, "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			var agents map[string]struct {
				Env    map[string]string
				Cwd    string
				Handle string
			}
			if err := json.Unmarshal(data, &agents); err != nil {
				t.Fatal(err)
			}
			if len(agents) != 2 {
				t.Fatalf("orphan spawns: %s", data)
			}
			for name, a := range agents {
				if !strings.HasSuffix(name, "-g0") || a.Handle != name || a.Env["JAX_AGENT"] == "" || !strings.Contains(a.Cwd, "/homes/") {
					t.Fatalf("spawn record=%s", data)
				}
			}
			if got := cliValue(t, db, "SELECT count(*) FROM agent WHERE handle IS NOT NULL AND spawn_gen=0 AND restarts=0"); got != "2" {
				t.Fatalf("recovered handles=%s", got)
			}
			if got := cliValue(t, db, "SELECT value FROM kv WHERE key='last_pass_at'"); got == "" {
				t.Fatal("pass did not complete")
			}
		})
	}
}

func TestPassStaleNudge(t *testing.T) {
	f := passFixture(t)
	f.run(t, "", 0, "assign", "T-1", "worker-1")
	f.run(t, "worker-1", 0, "req", "start", "T-1", "--claim", "1")
	db := f.database(t)
	if _, err := db.Exec(`INSERT INTO spec SELECT 2,text,basis_commit,'["T-1"]',reserved,created_at,actor FROM spec WHERE version=1; UPDATE agent SET nudged_at=NULL WHERE name='worker-1'`); err != nil {
		t.Fatal(err)
	}
	paths, _ := filepath.Glob(filepath.Join(f.home, "stores", "*", "jax.db"))
	if err := os.WriteFile(filepath.Join(filepath.Dir(paths[0]), "spec", "v2.md"), []byte("[S-1] One\n[S-2] Two\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "pass")
	if got := cliValue(t, db, "SELECT count(*) FROM outbox WHERE text='T-1: spec v2, reread' AND delivered_at IS NOT NULL"); got != "1" {
		t.Fatalf("stale nudges=%s", got)
	}
	f.run(t, "worker-1", 0, "req", "reread", "T-1", "--claim", "1", "--version", "2")
	f.env = append(f.env, "JAX_TEST_NOW=2026-11-05T00:16:00Z")
	f.run(t, "", 0, "pass")
	if got := cliValue(t, db, "SELECT count(*) FROM outbox WHERE text='T-1: spec v2, reread'"); got != "1" {
		t.Fatalf("fresh ticket nudged=%s", got)
	}
}
func TestPassAgentLifecycle(t *testing.T) {
	f := newCLIFixture(t)
	attachCLIOrigin(t, f)
	bin := filepath.Dir(f.binary)
	real := filepath.Join(bin, "real-fake")
	if out, err := exec.Command("go", "build", "-o", real, "../jax-runtime-fake").CombinedOutput(); err != nil {
		t.Fatalf("fake: %v %s", err, out)
	}
	config := `runtime='fake'
test_clock=false
[[agent]]
name='worker-1'
role='worker'
family='openai'
cli=['worker','--flag']
env={KEY='value'}
`
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	fake := t.TempDir()
	requests := filepath.Join(fake, "requests")
	script := `#!/bin/sh
request=$(cat)
printf '%s %s\n' "$1" "$request" >> "$JAX_TEST_REQUESTS"
if [ "$1" = status ] && [ "$JAX_TEST_STATUS_FAIL" = 1 ]; then printf '{"error":{"code":"probe","message":"status failure"}}'; exit 1; fi
printf '%s' "$request" | "$JAX_TEST_FAKE_REAL" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "jax-runtime-fake"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "JAX_FAKE_DIR="+fake, "JAX_TEST_REQUESTS="+requests, "JAX_TEST_FAKE_REAL="+real, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "JAX_TEST_CRASH=after-spawn")
	f.run(t, "", 0, "pass") // The crash hook is disabled outside the test clock.
	db := f.database(t)
	data, err := os.ReadFile(requests)
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		Name, Cwd  string
		Argv       []string
		Env        map[string]string
		TrustPaths json.RawMessage `json:"trust_paths"`
	}
	records := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(records) != 2 || !bytes.HasPrefix(records[0], []byte("spawn ")) || !bytes.HasPrefix(records[1], []byte("doorbell ")) {
		t.Fatalf("spawn must be followed by its role doorbell: %s", data)
	}
	if err := json.Unmarshal(bytes.TrimPrefix(records[0], []byte("spawn ")), &request); err != nil {
		t.Fatalf("spawn request: %v %s", err, data)
	}
	paths, _ := filepath.Glob(filepath.Join(f.home, "stores", "*", "jax.db"))
	key := filepath.Base(filepath.Dir(paths[0]))
	home := filepath.Join(f.home, "homes", key, "worker-1")
	if request.Name != "jax-"+key+"-worker-1-g0" || request.Cwd != filepath.Join(home, "repo") || strings.Join(request.Argv, " ") != "worker --flag" || request.Env["JAX_AGENT"] != "worker-1" || request.Env["KEY"] != "value" || len(request.TrustPaths) != 0 || request.Env["JAX_KEY"] != key || request.Env["JAX_HOME"] != f.home {
		t.Fatalf("spawn request=%+v", request)
	}
	if got := cliValue(t, db, "SELECT family FROM agent WHERE name='worker-1'"); got != "openai" {
		t.Fatalf("spawn family=%s", got)
	}
	f.env = append(f.env, "JAX_TEST_CRASH=")
	cmd := exec.Command(real, "stop")
	cmd.Env = f.env
	cmd.Stdin = strings.NewReader(fmt.Sprintf(`{"handle":%q}`, request.Name))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("stop: %v %s", err, out)
	}
	f.run(t, "", 0, "pass")
	if got := cliValue(t, db, "SELECT spawn_gen||'/'||restarts||'/'||handle FROM agent WHERE name='worker-1'"); got != "1/1/jax-"+key+"-worker-1-g1" {
		t.Fatalf("respawn=%s", got)
	}
	failed := f
	failed.env = append(append([]string{}, f.env...), "JAX_TEST_STATUS_FAIL=1")
	failed.run(t, "", 0, "pass")
	if got := cliValue(t, db, "SELECT last_state||'/'||spawn_gen||'/'||restarts FROM agent WHERE name='worker-1'"); got != "unknown/1/1" {
		t.Fatalf("status failure changed generation=%s", got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='side_effect' AND detail='runtime status worker-1'"); got != "1" {
		t.Fatalf("status failure logs=%s", got)
	}
	if _, err := db.Exec("UPDATE agent SET desired='stopped' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(requests)
	if err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "pass")
	after, err := os.ReadFile(requests)
	if err != nil {
		t.Fatal(err)
	}
	calls := string(after[len(before):])
	if strings.Count(calls, "status ") != 1 || strings.Count(calls, "stop ") != 1 || strings.Contains(calls, "spawn ") {
		t.Fatalf("stopped agent calls: %s", calls)
	}
	if got := cliValue(t, db, "SELECT COALESCE(handle,'NULL') FROM agent WHERE name='worker-1'"); got != "NULL" {
		t.Fatal(got)
	}
}
func TestPassExportFailure(t *testing.T) {
	f := passFixture(t)
	db := f.database(t)
	paths, _ := filepath.Glob(filepath.Join(f.home, "stores", "*", "jax.db"))
	root := filepath.Join(filepath.Dir(paths[0]), "export")
	if err := os.WriteFile(root, []byte("obstruction"), 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "pass")
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='side_effect' AND detail='export'"); got != "1" {
		t.Fatalf("export failure logs=%s", got)
	}
	if got := cliValue(t, db, "SELECT value FROM kv WHERE key='last_pass_at'"); got == "" {
		t.Fatal("export failure prevented completion")
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "pass")
	if _, err := os.Stat(filepath.Join(root, "snapshot.jsonl")); err != nil {
		t.Fatal(err)
	}
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shim := t.TempDir()
	script := `#!/bin/sh
for arg in "$@"; do if [ "$arg" = commit ]; then printf 'simulated commit failure' >&2; exit 42; fi; done
exec "$JAX_TEST_GIT_REAL" "$@"
`
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	failed := f
	failed.env = append(append([]string{}, f.env...), "JAX_TEST_GIT_REAL="+real, "PATH="+shim+string(os.PathListSeparator)+filepath.Dir(f.binary)+string(os.PathListSeparator)+os.Getenv("PATH"))
	failed.run(t, "", 0, "pass")
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='side_effect' AND detail='export' AND result LIKE '%simulated commit failure%'"); got != "1" {
		t.Fatalf("commit failure logs=%s", got)
	}
	f.run(t, "", 0, "pass")
}

func TestPassCrashAfterMerge(t *testing.T) {
	for _, kind := range []string{"current", "old", "unmerged-old"} {
		t.Run(kind, func(t *testing.T) {
			f := passFixture(t)
			head := doneCLI(t, f, "T-1", "worker-1", 17)
			if kind != "current" {
				f.run(t, "", 0, "assign", "T-1", "worker-2")
			}
			if kind == "old" {
				gitCLI(t, f.repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "late old-claim work")
				gitCLI(t, f.repo, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
			}
			if kind == "unmerged-old" {
				f.run(t, "worker-2", 0, "req", "start", "T-1", "--claim", "2")
				f.run(t, "worker-2", 0, "req", "done", "T-1", "--claim", "2", "--ref", "18", "--sha", head)
				gitCLI(t, f.repo, "push", "-q", "origin", head+":refs/heads/jax/T-1-c2")
				ghState(t, f, `{"17":{"branch":"jax/T-1-c1","state":"OPEN"},"18":{"branch":"jax/T-1-c2","state":"MERGED"}}`)
			} else {
				ghState(t, f, `{"17":{"branch":"jax/T-1-c1","state":"MERGED"}}`)
			}
			crashed := f
			crashed.env = append(append([]string{}, f.env...), "JAX_TEST_CRASH=after-merge")
			crashed.run(t, "timer", 86, "pass")
			db := f.database(t)
			paths, _ := filepath.Glob(filepath.Join(f.home, "stores", "*", "jax.db"))
			root := filepath.Join(f.home, "worktrees", filepath.Base(filepath.Dir(paths[0])))
			for _, claim := range []string{"1", "2"} {
				if claim == "2" && kind == "current" {
					continue
				}
				if _, err := os.Stat(filepath.Join(root, "T-1-c"+claim, ".git")); err != nil {
					t.Fatalf("worktree was removed before crash: %v", err)
				}
			}
			if got := cliValue(t, db, "SELECT count(*) FROM kv WHERE key='last_pass_at'"); got != "0" {
				t.Fatal("crashed pass marked complete")
			}
			if got := cliValue(t, db, "SELECT count(*) FROM assignment WHERE ticket='T-1' AND pr_merged_seen=1"); got != "1" {
				t.Fatalf("merge lost on crash=%s", got)
			}
			f.run(t, "timer", 0, "pass")
			for _, claim := range []string{"1", "2"} {
				if claim == "2" && (kind == "current" || kind == "old") {
					continue
				}
				if _, err := os.Stat(filepath.Join(root, "T-1-c"+claim)); !os.IsNotExist(err) {
					t.Fatalf("merged worktree c%s not repaired: %v", claim, err)
				}
			}
			if kind == "old" {
				if _, err := os.Stat(filepath.Join(root, "T-1-c2", ".git")); err != nil {
					t.Fatalf("live current worktree removed: %v", err)
				}
				if got := cliValue(t, db, "SELECT count(*) FROM item WHERE kind='old_claim_merged'"); got != "1" {
					t.Fatalf("merge repeated=%s", got)
				}
			} else if got := cliValue(t, db, "SELECT count(*) FROM log WHERE result='merged_ungated'"); got != "1" {
				t.Fatalf("merge repeated=%s", got)
			}
			if got := cliValue(t, db, "SELECT status||'/'||owner FROM ticket WHERE id='T-2'"); got != "assigned/worker-1" {
				t.Fatalf("remaining pass not completed=%s", got)
			}
		})
	}
}
func TestPassCallerPermissions(t *testing.T) {
	f := passFixture(t)
	db := f.database(t)
	for _, actor := range []string{"worker-1", "dispatcher"} {
		if got := f.run(t, actor, 3, "pass"); got != "rejected:not allowed for "+actor {
			t.Fatalf("rejection=%s", got)
		}
	}
	if got := cliValue(t, db, "SELECT count(*) FROM kv WHERE key='last_pass_at'"); got != "0" {
		t.Fatal("refused caller ran pass")
	}
	f.run(t, "", 0, "pass")
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='violation' AND command='pass' AND actor='human/terminal'"); got != "1" {
		t.Fatalf("human pass violations=%s", got)
	}
	f.run(t, "timer", 0, "pass")
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='violation' AND command='pass'"); got != "1" {
		t.Fatalf("timer added violation=%s", got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='request' AND command='pass' AND actor='pass'"); got != "2" {
		t.Fatalf("internal pass actor=%s", got)
	}
}
