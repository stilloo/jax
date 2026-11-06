package core

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func TestResolveActor(t *testing.T) {
	home := t.TempDir()
	t.Setenv("JAX_HOME", home)
	repo := t.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	s, err := store.Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.DB.Exec("INSERT INTO assignment(ticket,claim,owner,base_sha,at) VALUES('T-1',2,'worker-1','abc','now')")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec("INSERT INTO assignment(ticket,claim,owner,base_sha,at) VALUES('T-cache',2,'worker-1','abc','now')"); err != nil {
		t.Fatal(err)
	}
	config := Config{Agents: []AgentConfig{{Name: "worker-1", Role: "worker"}, {Name: "dispatcher", Role: "dispatcher"}}}
	cases := []struct{ cwd, env, name, role string }{
		{filepath.Join(home, "worktrees", s.Key, "T-1-c2", "src"), "dispatcher", "worker-1", "worker"},
		{filepath.Join(home, "worktrees", s.Key, "T-cache-c2", "src"), "dispatcher", "worker-1", "worker"},
		{filepath.Join(home, "homes", s.Key, "dispatcher", "sub"), "worker-1", "dispatcher", "dispatcher"},
		{t.TempDir(), "worker-1", "worker-1", "worker"},
		{t.TempDir(), "timer", "timer", "timer"},
		{t.TempDir(), "unknown", "human/terminal", "human"},
		{filepath.Join(home, "worktrees", s.Key+"-other", "T-1-c2"), "dispatcher", "dispatcher", "dispatcher"},
		{filepath.Join(home, "homes", s.Key, "unknown"), "worker-1", "unknown", ""},
	}
	for _, tc := range cases {
		if err := os.MkdirAll(tc.cwd, 0700); err != nil {
			t.Fatal(err)
		}
		got, err := ResolveActor(context.Background(), s, tc.cwd, tc.env, config)
		if err != nil || got.Name != tc.name || got.Role != tc.role {
			t.Errorf("%s, %s => %+v, %v", tc.cwd, tc.env, got, err)
		}
	}
	claimPath := filepath.Join(home, "worktrees", s.Key, "T-1-c2")
	alias := filepath.Join(t.TempDir(), "claim-alias")
	if err := os.Symlink(claimPath, alias); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveActor(context.Background(), s, alias, "dispatcher", config)
	if err != nil || got.Name != "worker-1" {
		t.Fatalf("symlinked claim => %+v, %v", got, err)
	}
	config.Agents = append(config.Agents, AgentConfig{Name: "other"})
	got, err = ResolveActor(context.Background(), s, t.TempDir(), "other", config)
	if err != nil || got.Name != "other" {
		t.Fatalf("configured agent without role => %+v, %v", got, err)
	}
}
func TestAllowedTable(t *testing.T) {
	actors := []Actor{{"human/terminal", "human"}, {"dispatcher", "dispatcher"}, {"worker-1", "worker"}, {"worker-2", "worker"}, {"pass", "pass"}}
	cases := []struct {
		cmd           string
		args          PermissionArgs
		ok, violation string
	}{
		{"spec freeze", PermissionArgs{}, "10000", "00000"},
		{"spec reject", PermissionArgs{}, "10000", "00000"},
		{"spec accept", PermissionArgs{}, "10000", "00000"},
		{"spec accept", PermissionArgs{Clarification: true}, "11000", "00000"},
		{"spec propose", PermissionArgs{}, "11110", "00000"},
		{"ticket add", PermissionArgs{}, "11000", "10000"},
		{"assign", PermissionArgs{}, "11000", "10000"},
		{"assign", PermissionArgs{TicketStatus: "open"}, "11001", "10000"},
		{"req start", PermissionArgs{Owner: "worker-1", Claim: 2, CurrentClaim: 2}, "00100", "00000"},
		{"req done", PermissionArgs{Owner: "worker-1", Claim: 1, CurrentClaim: 2}, "00000", "00000"},
		{"req needs-user", PermissionArgs{Owner: "worker-1", Claim: 2, CurrentClaim: 2}, "00100", "00000"},
		{"req reread", PermissionArgs{Owner: "worker-1", Claim: 2, CurrentClaim: 2}, "00100", "00000"},
		{"answer", PermissionArgs{ItemKind: "question"}, "10000", "00000"},
		{"answer", PermissionArgs{ItemKind: "question", Source: "docs"}, "11000", "00000"},
		{"answer", PermissionArgs{ItemKind: "question", Rule: "T1"}, "11000", "00000"},
		{"answer", PermissionArgs{ItemKind: "stalled"}, "11000", "00000"},
		{"answer", PermissionArgs{ItemKind: "proposal"}, "00000", "00000"},
		{"answer", PermissionArgs{ItemKind: "clarified"}, "10000", "00000"},
		{"review", PermissionArgs{}, "11000", "10000"},
		{"review", PermissionArgs{HumanWaiverOnly: true}, "10000", "00000"},
		{"review", PermissionArgs{ReviewNeedsHuman: true}, "10000", "10000"},
		{"pass", PermissionArgs{}, "10000", "10000"},
		{"pass", PermissionArgs{Timer: true}, "10001", "10000"},
		{"stop", PermissionArgs{}, "10000", "00000"},
		{"start", PermissionArgs{}, "10000", "10000"},
		{"up", PermissionArgs{}, "10000", "10000"},
		{"up", PermissionArgs{FirstUp: true}, "10000", "00000"},
		{"down", PermissionArgs{}, "10000", "10000"},
		{"list", PermissionArgs{}, "11111", "00000"},
		{"needs-you", PermissionArgs{}, "11111", "00000"},
		{"whoami", PermissionArgs{}, "11111", "00000"},
		{"ready", PermissionArgs{}, "11111", "00000"},
		{"unknown", PermissionArgs{}, "00000", "00000"},
	}
	for _, tc := range cases {
		for i, a := range actors {
			ok, violation := Allowed(a, tc.cmd, tc.args)
			if ok != (tc.ok[i] == '1') || violation != (tc.violation[i] == '1') {
				t.Errorf("%+v %s %+v => %v,%v; want %c,%c", a, tc.cmd, tc.args, ok, violation, tc.ok[i], tc.violation[i])
			}
		}
	}
	if ok, v := Allowed(Actor{"timer", "timer"}, "pass", PermissionArgs{}); !ok || v {
		t.Fatal("timer cannot run pass")
	}
	if ok, v := Allowed(Actor{"reviewer", "reviewer"}, "spec propose", PermissionArgs{}); !ok || v {
		t.Fatal("other configured agent cannot propose")
	}
}

func TestRequestPermissions(t *testing.T) {
	for _, command := range []string{"req start", "req done", "req needs-user", "req reread"} {
		t.Run(command, func(t *testing.T) {
			for _, tc := range []struct {
				name, actor string
				claim       int
				want        bool
			}{
				{"current owner and claim", "worker-1", 2, true},
				{"stale claim", "worker-1", 1, false},
				{"different agent", "worker-2", 2, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ok, violation := Allowed(Actor{tc.actor, "worker"}, command, PermissionArgs{Owner: "worker-1", Claim: tc.claim, CurrentClaim: 2})
					if ok != tc.want || violation {
						t.Fatalf("allowed=%v violation=%v; want %v,false", ok, violation, tc.want)
					}
				})
			}
		})
	}
}
