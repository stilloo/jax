package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stilloo/jax/internal/store"
)

func sessionRuntime(t *testing.T, f Factory) Factory {
	t.Helper()
	ensureTestOrigin(t, f)
	f.Config.Runtime = "session"
	f.Config.Agents = []AgentConfig{{Name: "worker-1", Role: "worker", Family: "openai", CLI: []string{"agent"}}}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("JAX_TEST_KEY", f.Store.Key)
	script := `#!/bin/sh
request=$(cat)
case "$1" in
status) printf '{"state":"%s"}' "$JAX_TEST_SESSION_STATE";;
spawn)
test -f "$JAX_HOME/stores/$JAX_TEST_KEY/hooks/claude.json" || exit 1
test -f "$JAX_HOME/homes/$JAX_TEST_KEY/worker-1/repo/.codex/hooks.json" || exit 1
test -f "$JAX_HOME/stores/$JAX_TEST_KEY/roles/worker.md" || exit 1
test -f "$JAX_HOME/stores/$JAX_TEST_KEY/roles/dispatcher.md" || exit 1
name=$(printf '%s' "$request" | sed -n 's/.*"name":"\([^"]*\)".*/\1/p')
printf '{"handle":"%s"}' "$name";;
*) printf '{}';;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "jax-runtime-session"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return f
}
func deliveredFixture(t *testing.T, f Factory, agent, ticket, text, gate string) int64 {
	t.Helper()
	result, err := f.Store.DB.Exec("INSERT INTO outbox(agent,ticket,text,needs_worktree,created_at,delivered_at) VALUES(?,NULLIF(?,''),?,NULLIF(?,''),'2026-11-05T00:00:00Z','2026-11-05T00:00:00Z')", agent, ticket, text, gate)
	if err != nil {
		t.Fatal(err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	detail, _ := json.Marshal(map[string]int64{"outbox": id})
	return agentLog(t, f, agent, "delivered", "applied", ticket, string(detail))
}
func TestRespawnBoundaryAndReplay(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		t.Run(fmt.Sprint(rollback), func(t *testing.T) {
			f := sessionRuntime(t, remoteFactory(t))
			t.Setenv("JAX_TEST_SESSION_STATE", "exited")
			if _, err := f.passAgents(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='spawn' AND actor='worker-1'"); got != "1" {
				t.Fatal(got)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE delivered_at IS NULL AND ticket IS NOT NULL"); got != "0" {
				t.Fatal("fresh spawn replayed historical delivery: " + got)
			}
			if _, err := f.Store.DB.Exec("UPDATE ticket SET owner='worker-1',status='done'"); err != nil {
				t.Fatal(err)
			}
			deliveredFixture(t, f, "worker-1", "T-1", "consumed", "")
			agentLog(t, f, "worker-1", "hook", "prompt", "", "{}")
			deliveredFixture(t, f, "worker-1", "", "stop", "")
			deliveredFixture(t, f, "worker-1", "T-2", "pending-second", "T-2/c1")
			deliveredFixture(t, f, "worker-1", "T-1", "pending-first", "T-1/c1")
			deliveredFixture(t, f, "worker-2", "T-1", "other agent", "")
			agentLog(t, f, "worker-2", "hook", "prompt", "", "{}")
			agentLog(t, f, "worker-2", "spawn", "applied", "", "")
			agentLog(t, f, "worker-1", "hook", "stop", "", "{}")
			agentLog(t, f, "worker-1", "request", "prompt", "", "{}")
			deliveredFixture(t, f, "worker-2", "T-2", "other-pending", "T-2/c1")
			if rollback {
				if _, err := f.Store.DB.Exec("CREATE TRIGGER fail_replay BEFORE INSERT ON outbox WHEN NEW.text='pending-second' AND NEW.delivered_at IS NULL BEGIN SELECT RAISE(ABORT,'replay failure');END"); err != nil {
					t.Fatal(err)
				}
				_, err := f.passAgents(context.Background())
				var coded interface{ Code() int }
				if !errors.As(err, &coded) || coded.Code() != 1811 {
					t.Fatalf("expected SQLITE_CONSTRAINT_TRIGGER: %v", err)
				}
				if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='spawn' AND actor='worker-1'"); got != "1" {
					t.Fatal("spawn boundary committed without replay: " + got)
				}
				if got := specValue(t, f.Store.DB, "SELECT COALESCE(handle,'NULL') FROM agent WHERE name='worker-1'"); got != "NULL" {
					t.Fatal("handle committed without replay: " + got)
				}
				if _, err := f.Store.DB.Exec("DROP TRIGGER fail_replay"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.passAgents(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name='worker-1'"); !strings.HasSuffix(got, "-g1") {
				t.Fatal(got)
			}
			if got := specValue(t, f.Store.DB, "SELECT group_concat(text||'/'||ticket||'/'||needs_worktree,',') FROM (SELECT * FROM outbox WHERE delivered_at IS NULL ORDER BY id)"); got != "pending-second/T-2/T-2/c1,pending-first/T-1/T-1/c1" {
				t.Fatal(got)
			}
			t.Setenv("JAX_TEST_SESSION_STATE", "idle")
			if _, err := f.passAgents(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE delivered_at IS NULL AND ticket IS NOT NULL"); got != "2" {
				t.Fatal("replayed twice: " + got)
			}
			// A second death at the same timestamp must not replay the previous session.
			t.Setenv("JAX_TEST_SESSION_STATE", "exited")
			if _, err := f.passAgents(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE delivered_at IS NULL AND ticket IS NOT NULL"); got != "2" {
				t.Fatal("older session replayed again: " + got)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='spawn' AND actor='worker-1'"); got != "3" {
				t.Fatal(got)
			}
		})
	}
}
func TestAnswerAndRereadDoorbellTickets(t *testing.T) {
	f := completedFactory(t)
	request(t, f, "needs-user", RequestArgs{Claim: 1, Question: "Which?"}, 0)
	ticketWrite(t, f, "human", "answer", func(tx *store.Tx) (string, error) { return f.Answer(tx, Actor{"human", "human"}, "N-1", "go", "", "") }, 0)
	if got := specValue(t, f.Store.DB, "SELECT ticket FROM outbox WHERE text LIKE 'N-1 answered%'"); got != "T-1" {
		t.Fatal(got)
	}
	if _, err := f.Store.DB.Exec("UPDATE ticket SET status='in_progress';UPDATE agent SET last_state='idle',nudged_at=NULL;INSERT INTO spec SELECT 2,text,basis_commit,json_array('T-1'),reserved,created_at,actor FROM spec WHERE version=1"); err != nil {
		t.Fatal(err)
	}
	if err := f.passNudges(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT ticket FROM outbox WHERE text='T-1: spec v2, reread'"); got != "T-1" {
		t.Fatal(got)
	}
}

func TestSpawnStorageCASProtectsBoundary(t *testing.T) {
	for _, field := range []string{"handle", "generation"} {
		t.Run(field, func(t *testing.T) {
			f := sessionRuntime(t, remoteFactory(t))
			dir := t.TempDir()
			started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
			script := `#!/bin/sh
test "$1" = spawn || exit 1
: > "$JAX_TEST_STARTED"
while [ ! -e "$JAX_TEST_RELEASE" ];do sleep .01;done
printf '{"handle":"late"}'
`
			if err := os.WriteFile(filepath.Join(dir, "jax-runtime-session"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("JAX_TEST_STARTED", started)
			t.Setenv("JAX_TEST_RELEASE", release)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := f.passAgents(ctx); done <- err }()
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, err := os.Stat(started); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("spawn did not reach barrier")
				}
				time.Sleep(5 * time.Millisecond)
			}
			update := "handle='winner'"
			want := "winner"
			if field == "generation" {
				update = "spawn_gen=1"
				want = "NULL"
			}
			if _, err := f.Store.DB.Exec("UPDATE agent SET " + update + " WHERE name='worker-1'"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(release, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if got := specValue(t, f.Store.DB, "SELECT COALESCE(handle,'NULL') FROM agent WHERE name='worker-1'"); got != want {
				t.Fatal(got)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='spawn' AND actor='worker-1'"); got != "0" {
				t.Fatal("stale spawn created boundary: " + got)
			}
			wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE text LIKE 'You are %'")
		})
	}
}

func TestHookConfigFailureDefersSpawn(t *testing.T) {
	f := sessionRuntime(t, remoteFactory(t))
	path := filepath.Join(f.Store.Home, "stores", f.Store.Key, "hooks", "claude.json")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := f.passAgents(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='side_effect'"); got != "1" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='side_effect' AND detail='hook configs worker-1'"); got != "1" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='spawn' AND actor='worker-1'"); got != "0" {
		t.Fatal(got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := f.passAgents(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='spawn' AND actor='worker-1'"); got != "1" {
		t.Fatal(got)
	}
}

func TestReplayRequiresCurrentOwnership(t *testing.T) {
	for _, state := range []string{"owned", "reassigned", "merged", "cancelled"} {
		t.Run(state, func(t *testing.T) {
			f := sessionRuntime(t, remoteFactory(t))
			t.Setenv("JAX_TEST_SESSION_STATE", "exited")
			if _, err := f.passAgents(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := f.Store.DB.Exec("UPDATE ticket SET owner='worker-1',status='done'"); err != nil {
				t.Fatal(err)
			}
			deliveredFixture(t, f, "worker-1", "T-1", "pending", "")
			if state == "reassigned" {
				if _, err := f.Store.DB.Exec("UPDATE ticket SET owner='worker-2' WHERE id='T-1'"); err != nil {
					t.Fatal(err)
				}
			}
			if state == "merged" || state == "cancelled" {
				if _, err := f.Store.DB.Exec("UPDATE ticket SET status=? WHERE id='T-1'", state); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.passAgents(context.Background()); err != nil {
				t.Fatal(err)
			}
			want := "1"
			if state == "owned" {
				want = "2"
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE delivered_at IS NOT NULL AND text='pending'"); got != want {
				t.Fatalf("%s want %s", got, want)
			}
		})
	}
}
