package core

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func TestUnspawnedRoleChangeWaitsForClaim(t *testing.T) {
	for _, status := range []string{"assigned", "done"} {
		t.Run(status, func(t *testing.T) {
			f := liveRuntime(t, remoteFactory(t))
			assignTicket(t, f, "T-1", "worker-1")
			execState(t, f, "UPDATE agent SET desired='stopped' WHERE name='worker-1'")
			execState(t, f, "UPDATE ticket SET status='"+status+"' WHERE id='T-1'")
			agentsPass(t, f)
			wantState(t, f, "0", "SELECT spawn_gen FROM agent WHERE name='worker-1'")
			f.Config.Agents[0].Role = "dispatcher"
			agentsPass(t, f)
			wantState(t, f, "1", "SELECT change_pending FROM agent WHERE name='worker-1'")
			actor, err := ResolveActor(context.Background(), f.Store, f.Store.Home, "worker-1", f.Config)
			if err != nil || actor.Role != "worker" {
				t.Fatal(actor, err)
			}
			if ok, _ := Allowed(actor, "ticket add", PermissionArgs{}); ok {
				t.Fatal("pending role grants ticket add")
			}
			execState(t, f, "UPDATE ticket SET status='merged' WHERE id='T-1'; UPDATE agent SET desired='running' WHERE name='worker-1'")
			agentsPass(t, f)
			actor, err = ResolveActor(context.Background(), f.Store, f.Store.Home, "worker-1", f.Config)
			if err != nil || actor.Role != "dispatcher" {
				t.Fatal(actor, err)
			}
			wantState(t, f, "0", "SELECT change_pending FROM agent WHERE name='worker-1'")
		})
	}
}

func TestDispatcherDigestPreservesHumanCursor(t *testing.T) {
	f := ticketFixture(t)
	if err := f.passConfigs(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.Config.Agents[0].Model = "changed"
	if err := f.passConfigs(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i, actor := range []Actor{{"dispatcher", "dispatcher"}, {"human", "human"}, {"human", "human"}} {
		var out bytes.Buffer
		if err := f.Read(context.Background(), actor, "needs-you", "", true, &out); err != nil {
			t.Fatal(err)
		}
		var n NeedsYou
		if err := json.Unmarshal(out.Bytes(), &n); err != nil {
			t.Fatal(err)
		}
		if (i < 2 && len(n.OrgChanges) == 0) || (i == 2 && len(n.OrgChanges) != 0) {
			t.Fatal("digest changes", i, out.String())
		}
		cursor := specValue(t, f.Store.DB, "SELECT count(*) FROM kv WHERE key IN('last_digest','last_digest_log_id')")
		if actor.Role == "dispatcher" && cursor != "0" {
			t.Fatal("dispatcher advanced human cursor")
		}
		if actor.Role == "dispatcher" && len(n.OrgChanges) == 0 {
			t.Fatal("dispatcher omitted changes")
		}
		if actor.Role == "human" && cursor != "2" {
			t.Fatal("human did not advance both cursors")
		}
	}
}

func TestReopensRechecksAtAccept(t *testing.T) {
	s, spec := specFixture(t)
	freezeSpec(t, s, spec)
	addSpecTicket(t, s, "T-1", "assigned", "worker-1")
	_, err := s.DB.Exec("INSERT INTO item(id,kind,body,spec_version,state,created_at,created_by) VALUES('N-1','question','why',1,'answered','old','human')")
	if err != nil {
		t.Fatal(err)
	}
	id := specWrite(t, s, func(tx *store.Tx) (string, error) {
		return spec.Propose(tx, "why", []string{"T-1"}, amendment, ProposalArgs{Reopens: []string{"N-1"}})
	}, 0).Result
	if _, err := s.DB.Exec("UPDATE item SET state='open' WHERE id='N-1'"); err != nil {
		t.Fatal(err)
	}
	before := domainSnapshot(t, s)
	text := specValue(t, s.DB, "SELECT text FROM spec ORDER BY version DESC LIMIT 1")
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, id) }, 3)
	if before != domainSnapshot(t, s) || specValue(t, s.DB, "SELECT count(*) FROM spec") != "1" || specValue(t, s.DB, "SELECT text FROM spec ORDER BY version DESC LIMIT 1") != text {
		t.Fatal("invalid reopen changed state")
	}
	if _, err := os.Stat(filepath.Join(spec.Dir, "v2.md")); !os.IsNotExist(err) {
		t.Fatal("invalid reopen published a version", err)
	}
}

func TestReopensTicketStatusTable(t *testing.T) {
	for _, status := range []string{"assigned", "in_progress", "done", "blocked", "merged", "cancelled", "open"} {
		t.Run(status, func(t *testing.T) {
			s, spec := specFixture(t)
			freezeSpec(t, s, spec)
			addSpecTicket(t, s, "T-1", "open", "")
			owner := "worker-1"
			if status == "open" {
				owner = ""
			}
			addSpecTicket(t, s, "T-2", status, owner)
			_, err := s.DB.Exec("INSERT INTO item(id,kind,ticket,body,spec_version,state,seen_at,pushed_at,created_at,created_by) VALUES('N-1','stalled','T-2','why',1,'answered','old','old','old','human')")
			if err != nil {
				t.Fatal(err)
			}
			id := specWrite(t, s, func(tx *store.Tx) (string, error) {
				return spec.Propose(tx, "why", []string{"T-1"}, amendment, ProposalArgs{Reopens: []string{"N-1"}})
			}, 0).Result
			specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, id) }, 0)
			want := status
			bells := "0"
			if status == "assigned" || status == "in_progress" || status == "done" || status == "blocked" {
				want = "needs_user"
				bells = "1"
			}
			if got := specValue(t, s.DB, "SELECT status FROM ticket WHERE id='T-2'"); got != want {
				t.Fatal(got, want)
			}
			if got := specValue(t, s.DB, "SELECT count(*) FROM outbox WHERE text='T-2 waiting on N-1, stop that thread' AND agent='worker-1' AND ticket IS NULL"); got != bells {
				t.Fatal("doorbells", got, bells)
			}
			if got := specValue(t, s.DB, "SELECT state||'/'||(seen_at IS NULL)||'/'||(pushed_at IS NULL) FROM item WHERE id='N-1'"); got != "open/1/1" {
				t.Fatal(got)
			}
		})
	}
}

func TestClarificationVetoInvalidatesAndRefusesClosed(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(map[bool]string{false: "invalidate", true: "closed"}[closed], func(t *testing.T) {
			s, spec := specFixture(t)
			freezeSpec(t, s, spec)
			addSpecTicket(t, s, "T-1", "assigned", "worker-1")
			id := specWrite(t, s, func(tx *store.Tx) (string, error) {
				return spec.Propose(tx, "why", []string{"T-1"}, amendment, ProposalArgs{Clarify: true})
			}, 0).Result
			specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, id) }, 0)
			clarified := specValue(t, s.DB, "SELECT id FROM item WHERE kind='clarified'")
			if _, err := s.DB.Exec("UPDATE ticket SET status='done',done_ref='ref' WHERE id='T-1';DELETE FROM outbox"); err != nil {
				t.Fatal(err)
			}
			if closed {
				specWrite(t, s, func(tx *store.Tx) (string, error) {
					return (Factory{Store: s}).Answer(tx, Actor{"human", "human"}, clarified, "ok", "", "")
				}, 0)
			}
			before := domainSnapshot(t, s)
			text := specValue(t, s.DB, "SELECT text FROM spec ORDER BY version DESC LIMIT 1")
			code := 0
			if closed {
				code = 3
			}
			specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Reject(tx, clarified, "veto") }, code)
			if closed {
				if before != domainSnapshot(t, s) || specValue(t, s.DB, "SELECT count(*) FROM spec") != "2" || specValue(t, s.DB, "SELECT text FROM spec ORDER BY version DESC LIMIT 1") != text {
					t.Fatal("closed veto changed state")
				}
				if _, err := os.Stat(filepath.Join(spec.Dir, "v3.md")); !os.IsNotExist(err) {
					t.Fatal("closed veto published a version", err)
				}
				return
			}
			if got := specValue(t, s.DB, "SELECT status||'/'||COALESCE(done_ref,'') FROM ticket WHERE id='T-1'"); got != "assigned/" {
				t.Fatal(got)
			}
			if got := specValue(t, s.DB, "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text='spec v3, reread' AND ticket='T-1'"); got != "1" {
				t.Fatal(got)
			}
		})
	}
}

func TestInitialConfigObservationPreservesAppliedRole(t *testing.T) {
	f := liveRuntime(t, assignedFixture(t))
	raw, _ := configBlock(f.Config.Agents[0])
	runBookkeep(t, f, func(tx *store.Tx) error {
		return setKV(tx, "agent_config:worker-1", raw)
	})
	execState(t, f, "UPDATE agent SET desired='stopped' WHERE name='worker-1'")
	f.Config.Agents[0].Role = "dispatcher"
	agentsPass(t, f)
	wantState(t, f, raw, "SELECT value FROM kv WHERE key='agent_config:worker-1'")
	wantState(t, f, "1", "SELECT change_pending FROM agent WHERE name='worker-1'")
}

func TestRoleChangeRemainsPendingAtSpawnWithAssignedClaim(t *testing.T) {
	f := liveRuntime(t, assignedFixture(t))
	agentsPass(t, f)
	f.Config.Agents[0].Role = "dispatcher"
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT change_pending FROM agent WHERE name='worker-1'")
	t.Setenv("JAX_LIVE_STATE", "exited")
	agentsPass(t, f)
	a, err := ResolveActor(context.Background(), f.Store, f.Store.Home, "worker-1", f.Config)
	if err != nil || a.Role != "worker" {
		t.Fatal("assigned claim allowed new role at spawn", a, err)
	}
	wantState(t, f, "1", "SELECT change_pending FROM agent WHERE name='worker-1'")
}

func TestPeekMissingHandlesAndInvalidLines(t *testing.T) {
	f := ticketFixture(t)
	runBookkeep(t, f, f.EnsureAgents)
	human := Actor{"human", "human"}
	execState(t, f, "INSERT INTO agent(name,handle) VALUES('missing','orphan')")
	for _, tc := range []struct {
		name        string
		lines, code int
	}{{"missing", 40, 4}, {"worker-1", 40, 4}} {
		if err := f.Peek(context.Background(), human, tc.name, tc.lines, io.Discard); store.ExitCode(err) != tc.code {
			t.Fatal(tc, err)
		}
	}
	execState(t, f, "UPDATE agent SET handle='live' WHERE name='worker-1'")
	if err := f.Peek(context.Background(), human, "worker-1", 0, io.Discard); store.ExitCode(err) != 3 {
		t.Fatal(err)
	}
}

func TestInitialObservationPreservesExistingAppliedConfig(t *testing.T) {
	f := liveRuntime(t, remoteFactory(t))
	agentsPass(t, f)
	assignTicket(t, f, "T-1", "worker-1")
	execState(t, f, "DELETE FROM kv WHERE key='agent_seen:worker-1'")
	f.Config.Agents[0].Role = "dispatcher"
	agentsPass(t, f)
	actor, err := ResolveActor(context.Background(), f.Store, f.Store.Home, "worker-1", f.Config)
	if err != nil || actor.Role != "worker" {
		t.Fatal(actor, err)
	}
	wantState(t, f, "1", "SELECT change_pending FROM agent WHERE name='worker-1'")
}
