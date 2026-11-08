package core

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestConfigChangesApplyOnlyAtSpawnAndDeduplicate(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	f.Config.Agents[0].Model = "old"
	agentsPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='org_change'")
	wantState(t, f, "1", "SELECT count(*) FROM kv WHERE key='agent_seen:worker-1'")
	old := specValue(t, f.Store.DB, "SELECT config_sha FROM agent WHERE name='worker-1'")
	if len(old) != 64 {
		t.Fatal("missing canonical hash", old)
	}
	var applied AgentConfig
	if err := json.Unmarshal([]byte(specValue(t, f.Store.DB, "SELECT value FROM kv WHERE key='agent_config:worker-1'")), &applied); err != nil || applied.Model != "old" {
		t.Fatal(applied, err)
	}
	var first bytes.Buffer
	if err := f.Read(context.Background(), Actor{"human", "human"}, "needs-you", "", true, &first); err != nil {
		t.Fatal(err)
	}
	f.Config.Agents[0].Model = "new"
	agentsPass(t, f)
	agentsPass(t, f)
	wantState(t, f, old, "SELECT config_sha FROM agent WHERE name='worker-1'")
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='org_change' AND actor='worker-1'")
	detail := specValue(t, f.Store.DB, "SELECT detail FROM log WHERE kind='org_change' ORDER BY id DESC LIMIT 1")
	if !strings.Contains(detail, "old") || !strings.Contains(detail, "new") || !strings.Contains(detail, "model") {
		t.Fatal(detail)
	}
	var next bytes.Buffer
	if err := f.Read(context.Background(), Actor{"human", "human"}, "needs-you", "", true, &next); err != nil {
		t.Fatal(err)
	}
	var n NeedsYou
	if err := json.Unmarshal(next.Bytes(), &n); err != nil || len(n.OrgChanges) != 1 {
		t.Fatal(next.String(), err)
	}
	var empty bytes.Buffer
	if err := f.Read(context.Background(), Actor{"human", "human"}, "needs-you", "", true, &empty); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(empty.Bytes(), &n); err != nil || len(n.OrgChanges) != 0 {
		t.Fatal(empty.String(), err)
	}
	t.Setenv("JAX_LIVE_STATE", "exited")
	agentsPass(t, f)
	if got := specValue(t, f.Store.DB, "SELECT config_sha FROM agent WHERE name='worker-1'"); got == old {
		t.Fatal("spawn did not apply hash")
	}
	if !strings.Contains(specValue(t, f.Store.DB, "SELECT value FROM kv WHERE key='agent_config:worker-1'"), "new") {
		t.Fatal("spawn retained old model")
	}
}
func TestConfigPendingAndRoleWaitForAllLiveClaims(t *testing.T) {
	f := liveRuntime(t, remoteFactory(t))
	agentsPass(t, f)
	assignTicket(t, f, "T-1", "worker-1")
	request(t, f, "start", RequestArgs{Claim: 1}, 0)
	f.Config.Agents[0].Role = "dispatcher"
	f.Config.Agents[0].Model = "new"
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT change_pending FROM agent WHERE name='worker-1'")
	actor, err := ResolveActor(context.Background(), f.Store, f.Store.Home, "worker-1", f.Config)
	if err != nil {
		t.Fatal(err)
	}
	if actor.Role != "worker" {
		t.Fatal(actor)
	}
	if ok, _ := Allowed(actor, "ticket add", PermissionArgs{}); ok {
		t.Fatal("pending role granted permissions")
	}
	t.Setenv("JAX_LIVE_STATE", "exited")
	agentsPass(t, f)
	raw := specValue(t, f.Store.DB, "SELECT value FROM kv WHERE key='agent_config:worker-1'")
	var a AgentConfig
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		t.Fatal(err)
	}
	if a.Role != "worker" || a.Model != "new" {
		t.Fatal(raw)
	}
	execState(t, f, "UPDATE ticket SET status='done' WHERE id='T-1'")
	t.Setenv("JAX_LIVE_STATE", "idle")
	agentsPass(t, f)
	actor, err = ResolveActor(context.Background(), f.Store, f.Store.Home, "worker-1", f.Config)
	if err != nil || actor.Role != "worker" {
		t.Fatal(actor, err)
	}
	t.Setenv("JAX_LIVE_STATE", "exited")
	agentsPass(t, f)
	actor, err = ResolveActor(context.Background(), f.Store, f.Store.Home, "worker-1", f.Config)
	if err != nil || actor.Role != "worker" {
		t.Fatal("done claim allowed new role", actor, err)
	}
	execState(t, f, "UPDATE ticket SET status='merged' WHERE id='T-1'")
	setNow(t, 61)
	t.Setenv("JAX_LIVE_STATE", "exited")
	agentsPass(t, f)
	actor, err = ResolveActor(context.Background(), f.Store, f.Store.Home, "worker-1", f.Config)
	if err != nil || actor.Role != "dispatcher" {
		t.Fatal(actor, err)
	}
	if ok, _ := Allowed(actor, "ticket add", PermissionArgs{}); !ok {
		t.Fatal("applied role not used")
	}
	wantState(t, f, "0", "SELECT change_pending FROM agent WHERE name='worker-1'")
}
func TestNonRoleConfigAppliesDuringClaimAtNextSpawn(t *testing.T) {
	f := liveRuntime(t, remoteFactory(t))
	agentsPass(t, f)
	assignTicket(t, f, "T-1", "worker-1")
	request(t, f, "start", RequestArgs{Claim: 1}, 0)
	f.Config.Agents[0].Model = "changed"
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT change_pending FROM agent WHERE name='worker-1'")
	t.Setenv("JAX_LIVE_STATE", "exited")
	agentsPass(t, f)
	wantState(t, f, "0", "SELECT change_pending FROM agent WHERE name='worker-1'")
	raw := specValue(t, f.Store.DB, "SELECT value FROM kv WHERE key='agent_config:worker-1'")
	if !strings.Contains(raw, "changed") {
		t.Fatal(raw)
	}
}
func TestConfigCanonicalEnvironmentOrderAndPlainDigest(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	f.Config.Agents[0].Env = map[string]string{"B": "2", "A": "1"}
	agentsPass(t, f)
	f.Config.Agents[0].Env = map[string]string{"A": "1", "B": "2"}
	agentsPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='org_change'")
	f.Config.Agents[0].Model = "changed"
	agentsPass(t, f)
	var out bytes.Buffer
	if err := f.Read(context.Background(), Actor{"human", "human"}, "needs-you", "", false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Config changes") {
		t.Fatal(out.String())
	}
	wantState(t, f, "1", "SELECT count(*) FROM kv WHERE key='last_digest_log_id'")
}

func TestAppliedConfigDoesNotMergeUnappliedEnvironment(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	f.Config.Agents[0].Env = map[string]string{"OLD": "1"}
	agentsPass(t, f)
	next := f.Config.Agents[0]
	next.Env = map[string]string{"NEW": "2"}
	applied, err := appliedConfig(f.Store.DB, next)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied.Env) != 1 || applied.Env["OLD"] != "1" {
		t.Fatal("applied block merged pending fields", applied.Env)
	}
}

func TestEveryConfigFieldIsObservedAndApplied(t *testing.T) {
	for _, field := range []string{"role", "cli", "family", "model", "env"} {
		t.Run(field, func(t *testing.T) {
			f := liveRuntime(t, ticketFixture(t))
			agentsPass(t, f)
			a := &f.Config.Agents[0]
			switch field {
			case "role":
				a.Role = "dispatcher"
			case "cli":
				a.CLI = []string{"agent", "--new"}
			case "family":
				a.Family = "claude"
			case "model":
				a.Model = "new"
			case "env":
				a.Env = map[string]string{"KEY": "new"}
			}
			agentsPass(t, f)
			wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='org_change'")
			detail := specValue(t, f.Store.DB, "SELECT detail FROM log WHERE kind='org_change' ORDER BY id DESC LIMIT 1")
			if !strings.Contains(detail, `"`+field+`"`) {
				t.Fatal(detail)
			}
			t.Setenv("JAX_LIVE_STATE", "exited")
			agentsPass(t, f)
			applied, err := appliedConfig(f.Store.DB, *a)
			if err != nil {
				t.Fatal(err)
			}
			raw, hash := configBlock(*a)
			got, appliedHash := configBlock(applied)
			if got != raw || appliedHash != hash {
				t.Fatalf("unapplied %s: %s vs %s", field, got, raw)
			}
		})
	}
}

func TestPendingConfigRemainsUntilAppliedAfterWorkFinishes(t *testing.T) {
	f := liveRuntime(t, remoteFactory(t))
	agentsPass(t, f)
	assignTicket(t, f, "T-1", "worker-1")
	request(t, f, "start", RequestArgs{Claim: 1}, 0)
	f.Config.Agents[0].Model = "changed"
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT change_pending FROM agent WHERE name='worker-1'")
	execState(t, f, "UPDATE ticket SET status='done' WHERE id='T-1'")
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT change_pending FROM agent WHERE name='worker-1'")
	t.Setenv("JAX_LIVE_STATE", "exited")
	agentsPass(t, f)
	wantState(t, f, "0", "SELECT change_pending FROM agent WHERE name='worker-1'")
}
