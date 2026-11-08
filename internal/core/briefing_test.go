package core

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stilloo/jax/internal/store"
	"github.com/stilloo/jax/roles"
)

func TestSpawnWritesMissingRolesBeforeRuntimeAndPreservesEdits(t *testing.T) {
	f := sessionRuntime(t, remoteFactory(t))
	t.Setenv("JAX_TEST_SESSION_STATE", "exited")
	agentsPass(t, f)
	dir := filepath.Join(filepath.Dir(f.Store.Path), "roles")
	old := time.Unix(100, 0)
	for _, name := range []string{"worker.md", "dispatcher.md"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		shipped, readErr := roles.Files.ReadFile(name)
		if err != nil || readErr != nil || !bytes.Equal(data, shipped) {
			t.Fatal(name, string(data), err)
		}
		if err := os.Chtimes(filepath.Join(dir, name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	agentsPass(t, f)
	for _, name := range []string{"worker.md", "dispatcher.md"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || !info.ModTime().Equal(old) {
			t.Fatal("identical role rewritten", name, info, err)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(f.Store.RepoPath), "roles", name)); !os.IsNotExist(err) {
			t.Fatal("role written into repo", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("custom "+name), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(dir, name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("JAX_TEST_SESSION_STATE", "idle")
	human := Actor{"human", "human"}
	control(t, f, human, "down", "", "")
	control(t, f, human, "up", "", "")
	agentsPass(t, f)
	for _, name := range []string{"worker.md", "dispatcher.md"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		info, statErr := os.Stat(filepath.Join(dir, name))
		if err != nil || string(data) != "custom "+name || statErr != nil || !info.ModTime().Equal(old) {
			t.Fatal("edited role not preserved", name, err, statErr)
		}
	}
	if err := os.Remove(filepath.Join(dir, "dispatcher.md")); err != nil {
		t.Fatal(err)
	}
	control(t, f, human, "stop", "worker-1", "")
	control(t, f, human, "start", "worker-1", "")
	agentsPass(t, f)
	data, err := os.ReadFile(filepath.Join(dir, "dispatcher.md"))
	shipped, _ := roles.Files.ReadFile("dispatcher.md")
	if err != nil || !bytes.Equal(data, shipped) {
		t.Fatal("missing role not restored", err)
	}
	data, err = os.ReadFile(filepath.Join(dir, "worker.md"))
	if err != nil || string(data) != "custom worker.md" {
		t.Fatal("other role overwritten", err)
	}
}

func TestRoleFileFailureDefersSpawn(t *testing.T) {
	f := sessionRuntime(t, remoteFactory(t))
	path := filepath.Join(filepath.Dir(f.Store.Path), "roles", "worker.md")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	agentsPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM agent WHERE handle IS NOT NULL")
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='spawn'")
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='side_effect' AND detail LIKE 'role files worker-1%'")
}

func TestFirstDoorbellPerSpawnPrecedesReplay(t *testing.T) {
	f := sessionRuntime(t, remoteFactory(t))
	t.Setenv("JAX_TEST_SESSION_STATE", "idle")
	f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "dispatcher", Role: "dispatcher", CLI: []string{"agent"}})
	agentsPass(t, f)
	for _, a := range f.Config.Agents {
		text := "You are " + a.Name + " in jax. Read " + filepath.Join(filepath.Dir(f.Store.Path), "roles", a.Role+".md") + ", then run jax whoami"
		wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent=? AND text=? AND ticket IS NULL AND needs_worktree IS NULL AND delivered_at IS NOT NULL", a.Name, text)
	}
	assignTicket(t, f, "T-1", "worker-1")
	deliveredFixture(t, f, "worker-1", "T-1", "unconsumed assignment", "T-1/c1")
	t.Setenv("JAX_TEST_SESSION_STATE", "exited")
	agentsPass(t, f)
	wantState(t, f, "2", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text LIKE 'You are worker-1 in jax.%'")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text='unconsumed assignment' AND delivered_at IS NULL AND id>(SELECT MAX(id) FROM outbox WHERE agent='worker-1' AND text LIKE 'You are worker-1 in jax.%')")
	t.Setenv("JAX_TEST_SESSION_STATE", "idle")
	agentsPass(t, f)
	wantState(t, f, "2", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text LIKE 'You are worker-1 in jax.%'")
	runBookkeep(t, f, func(tx *store.Tx) error { _, err := tx.Exec("INSERT INTO agent(name) VALUES('timer')"); return err })
	f.Config.Agents = nil
	agentsPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE agent='timer'")
}

func TestRoleDeliveryFailureRetriedByPass(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	t.Setenv("JAX_LIVE_DOORBELL_FAIL", "1")
	warnings, err := f.passAgents(context.Background())
	if err != nil || len(warnings) != 1 {
		t.Fatal(warnings, err)
	}
	wantState(t, f, "1", "SELECT count(*) FROM agent WHERE handle IS NOT NULL")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE delivered_at IS NULL AND attempts=1")
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='side_effect' AND result LIKE 'failed:%'")
	t.Setenv("JAX_LIVE_DOORBELL_FAIL", "")
	if err := f.passRepairs(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE delivered_at IS NOT NULL AND attempts=1")
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM outbox")
	if calls(t, "doorbell") != 2 {
		t.Fatal("role delivery attempts", calls(t, "doorbell"))
	}
}

func TestRoleDoorbellUsesAppliedRole(t *testing.T) {
	f := liveRuntime(t, remoteFactory(t))
	r := assignTicket(t, f, "T-1", "worker-1")
	if warnings := f.AfterCommit(context.Background(), store.Request{Actor: "dispatcher", Command: "assign"}, r.Effects); len(warnings) != 0 {
		t.Fatal(warnings)
	}
	agentsPass(t, f)
	f.Config.Agents[0].Role = "dispatcher"
	t.Setenv("JAX_LIVE_STATE", "exited")
	agentsPass(t, f)
	wantState(t, f, "2", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text LIKE '%/roles/worker.md, then run jax whoami'")
}

func TestRoleDoorbellFailureRollsBackAdoption(t *testing.T) {
	f := liveRuntime(t, remoteFactory(t))
	execState(t, f, "CREATE TRIGGER fail_role BEFORE INSERT ON outbox WHEN NEW.text LIKE 'You are %' BEGIN SELECT RAISE(ABORT,'role failure');END")
	_, err := f.passAgents(context.Background())
	var coded interface{ Code() int }
	if !errors.As(err, &coded) || coded.Code() != 1811 {
		t.Fatal(err)
	}
	wantState(t, f, "0", "SELECT count(*) FROM agent WHERE handle IS NOT NULL")
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='spawn'")
	wantState(t, f, "0", "SELECT count(*) FROM outbox")
	if calls(t, "stop") != 1 {
		t.Fatal("failed adoption left spawned session live")
	}
	data, readErr := os.ReadFile(os.Getenv("JAX_LIVE_CALLS"))
	if readErr != nil || !strings.Contains(string(data), "stop {\"handle\":\"jax-"+f.Store.Key+"-worker-1-g0\"}") {
		t.Fatal(string(data), readErr)
	}
}

func TestRespawnReplacesOnlyUndeliveredRoleDoorbells(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	t.Setenv("JAX_LIVE_DOORBELL_FAIL", "1")
	agentsPass(t, f)
	queueDoorbell(t, f, "worker-2", "You are worker-2 in jax. Read worker.md", "", "")
	old := queueDoorbell(t, f, "worker-1", "You are worker-1 in jax. Read historical worker.md", "", "")
	execState(t, f, "UPDATE outbox SET delivered_at='old' WHERE id="+strconv.FormatInt(old, 10))
	queueDoorbell(t, f, "worker-1", "ordinary message", "", "")
	f.Config.Agents[0].Role = "dispatcher"
	t.Setenv("JAX_LIVE_STATE", "exited")
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text LIKE 'You are worker-1 in jax.%' AND delivered_at IS NULL")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text LIKE '%/roles/dispatcher.md, then run jax whoami' AND delivered_at IS NULL")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='worker-2' AND text LIKE 'You are %' AND delivered_at IS NULL")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text LIKE 'You are %' AND delivered_at='old'")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text='ordinary message' AND delivered_at IS NULL")
}

func TestFailedAdoptionCleanupPreservesErrorAndRetriesStop(t *testing.T) {
	f := liveRuntime(t, remoteFactory(t))
	execState(t, f, "CREATE TRIGGER fail_role BEFORE INSERT ON outbox WHEN NEW.text LIKE 'You are %' BEGIN SELECT RAISE(ABORT,'role failure');END")
	t.Setenv("JAX_LIVE_STOP_FAIL", "1")
	_, err := f.passAgents(context.Background())
	var coded interface{ Code() int }
	if !errors.As(err, &coded) || coded.Code() != 1811 {
		t.Fatal("cleanup hid adoption error", err)
	}
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='side_effect' AND result LIKE 'failed:%'")
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='stop' AND json_extract(detail,'$.reason')='unadopted' AND json_extract(detail,'$.pending')=1")
	execState(t, f, "DROP TRIGGER fail_role")
	agentsPass(t, f)
	if calls(t, "spawn") != 1 {
		t.Fatal("respawned before cleanup succeeded")
	}
	t.Setenv("JAX_LIVE_STOP_FAIL", "")
	agentsPass(t, f)
	if calls(t, "spawn") != 2 {
		t.Fatal("did not resume after cleanup")
	}
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='stop' AND json_extract(detail,'$.pending')=1")
}

func TestFailedAdoptionCleanupMetadataFailureLogged(t *testing.T) {
	f := liveRuntime(t, remoteFactory(t))
	execState(t, f, "CREATE TRIGGER fail_role BEFORE INSERT ON outbox WHEN NEW.text LIKE 'You are %' BEGIN SELECT RAISE(ABORT,'role failure');END; CREATE TRIGGER fail_stop BEFORE INSERT ON log WHEN NEW.kind='stop' BEGIN SELECT RAISE(ABORT,'stop failure');END")
	_, err := f.passAgents(context.Background())
	var coded interface{ Code() int }
	if !errors.As(err, &coded) || coded.Code() != 1811 || !strings.Contains(err.Error(), "role failure") {
		t.Fatal("cleanup replaced original error", err)
	}
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='side_effect' AND detail='unadopted worker-1' AND result LIKE '%stop failure%'")
}

func TestRoleCleanupFailureRollsBackRespawn(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	t.Setenv("JAX_LIVE_DOORBELL_FAIL", "1")
	agentsPass(t, f)
	execState(t, f, "CREATE TRIGGER fail_role_cleanup BEFORE DELETE ON outbox BEGIN SELECT RAISE(ABORT,'cleanup failure');END")
	t.Setenv("JAX_LIVE_STATE", "exited")
	_, err := f.passAgents(context.Background())
	var coded interface{ Code() int }
	if !errors.As(err, &coded) || coded.Code() != 1811 {
		t.Fatal(err)
	}
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text LIKE 'You are %' AND delivered_at IS NULL")
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='spawn'")
	if calls(t, "stop") != 1 {
		t.Fatal("failed cleanup left spawned process live")
	}
}

func TestWhoamiShowsFullUnreadMessagesWithoutConsuming(t *testing.T) {
	f := assignedFixture(t)
	execState(t, f, `INSERT INTO message(id,at,sender,recipient,body,reply_to,ticket,expect_by,read_at) VALUES
('M-1','old','dispatcher','worker-1','Please review this.
Second line.','M-9','T-1','2026-11-05T00:30:00Z',NULL),
('M-2','old','worker-2','worker-1','Simple message',NULL,NULL,NULL,NULL),
('M-3','old','dispatcher','worker-1','already read',NULL,NULL,NULL,'old'),
('M-4','old','dispatcher','worker-2','for someone else',NULL,NULL,NULL,NULL)`)
	var who bytes.Buffer
	actor := Actor{"worker-1", "worker"}
	if err := f.Read(context.Background(), actor, "whoami", "", false, &who); err != nil {
		t.Fatal(err)
	}
	want := "M-1 from dispatcher [re M-9] [T-1] [expect by 2026-11-05T00:30:00Z]\nPlease review this.\nSecond line.\n\nM-2 from worker-2\nSimple message\n\n"
	if !strings.Contains(who.String(), want) || strings.Contains(who.String(), "M-3") || strings.Contains(who.String(), "M-4") || strings.Contains(who.String(), "unread:") {
		t.Fatal(who.String())
	}
	wantState(t, f, "2", "SELECT count(*) FROM message WHERE recipient='worker-1' AND read_at IS NULL")
	ticketWrite(t, f, actor.Name, "inbox", func(tx *store.Tx) (string, error) {
		text, err := f.Inbox(tx, actor)
		if text != want {
			t.Fatal(text)
		}
		return "applied", err
	}, 0)
	wantState(t, f, "0", "SELECT count(*) FROM message WHERE recipient='worker-1' AND read_at IS NULL")
	who.Reset()
	if err := f.Read(context.Background(), Actor{"human/terminal", "human"}, "whoami", "", false, &who); err != nil || strings.Contains(who.String(), "M-") {
		t.Fatal(who.String(), err)
	}
}
