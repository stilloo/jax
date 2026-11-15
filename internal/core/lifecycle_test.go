package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/contract"
	"github.com/stilloo/jax/internal/store"
	"github.com/stilloo/jax/internal/trust"
)

func control(t *testing.T, f Factory, actor Actor, command, name, rid string) store.Result {
	t.Helper()
	req := store.Request{Actor: actor.Name, Command: command, RID: rid}
	r, err := f.Store.Write(context.Background(), req, func(tx *store.Tx) (string, error) { return f.Control(tx, actor, command, name) })
	if err != nil {
		t.Fatal(err)
	}
	f.AfterCommit(context.Background(), req, r.Effects)
	return r
}
func TestLifecycleUpTimerAndDown(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	human := Actor{"human", "human"}
	runBookkeep(t, f, f.EnsureAgents)
	if _, err := f.Store.DB.Exec("UPDATE agent SET desired='stopped'"); err != nil {
		t.Fatal(err)
	}
	control(t, f, human, "up", "", "up-1")
	if calls(t, "spawn") != 1 {
		t.Fatal("up should spawn timer only")
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='violation'"); got != "0" {
		t.Fatal(got)
	}
	var spawn contract.SpawnReq
	b, _ := os.ReadFile(os.Getenv("JAX_LIVE_CALLS"))
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "spawn ") {
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "spawn ")), &spawn); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !spawn.Headless || spawn.Name != "jax-"+f.Store.Key+"-timer-g0" || spawn.Cwd != filepath.Dir(f.Store.RepoPath) || strings.Join(spawn.Argv, "|") != "sh|-c|"+timerScript(filepath.Dir(f.Store.Path), 120) || spawn.Env["JAX_AGENT"] != "timer" || spawn.Env["JAX_KEY"] != f.Store.Key || spawn.Env["JAX_HOME"] != f.Store.Home || !strings.HasPrefix(spawn.Env["PATH"], filepath.Join(f.Store.Home, "bin")+string(os.PathListSeparator)) {
		t.Fatalf("timer request: %+v", spawn)
	}
	if got := specValue(t, f.Store.DB, "SELECT value FROM kv WHERE key='timer_handle'"); got != spawn.Name {
		t.Fatal(got)
	}
	// Replaying a request produces no new violation or side effect.
	control(t, f, human, "up", "", "up-1")
	if calls(t, "spawn") != 1 {
		t.Fatal("replayed up spawned timer")
	}
	control(t, f, human, "stop", "worker-1", "")
	control(t, f, human, "up", "", "up-2")
	if got := specValue(t, f.Store.DB, "SELECT desired FROM agent WHERE name='worker-1'"); got != "running" {
		t.Fatal(got)
	}
	if calls(t, "spawn") != 1 {
		t.Fatal("live timer spawned twice")
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='violation'"); got != "2" {
		t.Fatal(got)
	}
	agentsPass(t, f)
	if calls(t, "spawn") != 2 {
		t.Fatal("pass did not spawn worker")
	}
	codex := filepath.Join(t.TempDir(), "config.toml")
	env := map[string]string{"CODEX_HOME": filepath.Dir(codex)}
	if err := trust.Ensure("codex", []string{f.Worktree("T-1", 1)}, f.Store.Key, env); err != nil {
		t.Fatal(err)
	}
	control(t, f, human, "down", "", "")
	if calls(t, "stop") != 2 {
		t.Fatal("down did not stop worker and timer")
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM agent WHERE desired<>'stopped' OR handle IS NOT NULL"); got != "0" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM kv WHERE key='timer_handle'"); got != "0" {
		t.Fatal(got)
	}
	data, _ := os.ReadFile(codex)
	if strings.Contains(string(data), "trust_level") {
		t.Fatal("trust not released")
	}
	control(t, f, human, "start", "worker-1", "")
	if calls(t, "spawn") != 2 {
		t.Fatal("start spawned directly")
	}
	agentsPass(t, f)
	if calls(t, "spawn") != 3 {
		t.Fatal("start not honored")
	}
}
func TestLifecyclePermissionsAndFailedStop(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	human := Actor{"human", "human"}
	agentsPass(t, f)
	for _, cmd := range []string{"up", "down", "stop", "start"} {
		for _, role := range []string{"worker", "dispatcher", "timer"} {
			r := control(t, f, Actor{"worker-1", role}, cmd, "worker-1", "")
			if r.Code != 3 {
				t.Fatal("nonhuman control", cmd, role)
			}
		}
	}
	if r := control(t, f, human, "stop", "missing", ""); r.Code != 3 {
		t.Fatal("accepted missing agent")
	}
	t.Setenv("JAX_LIVE_STOP_FAIL", "1")
	control(t, f, human, "stop", "worker-1", "")
	if got := specValue(t, f.Store.DB, "SELECT desired||'/'||COALESCE(handle,'NULL') FROM agent WHERE name='worker-1'"); !strings.HasPrefix(got, "stopped/jax-") {
		t.Fatal(got)
	}
	t.Setenv("JAX_LIVE_STOP_FAIL", "")
	agentsPass(t, f)
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM agent WHERE handle IS NOT NULL"); got != "0" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='violation'"); got != "1" {
		t.Fatal(got)
	}
}
func TestTimerRestartsThroughPass(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	control(t, f, Actor{"human", "human"}, "up", "", "")
	agentsPass(t, f)
	t.Setenv("JAX_LIVE_STATE", "exited")
	agentsPass(t, f)
	if got := specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name='timer'"); !strings.HasSuffix(got, "timer-g1") {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT value FROM kv WHERE key='timer_handle'"); got != specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name='timer'") {
		t.Fatal(got)
	}
}
func TestPassEveryValidation(t *testing.T) {
	t.Setenv("JAX_HOME", t.TempDir())
	p := filepath.Join(os.Getenv("JAX_HOME"), "config.toml")
	for _, tc := range []struct {
		value string
		valid bool
	}{{"", true}, {"2m", true}, {"1s", true}, {"1500ms", true}, {"999ms", false}, {"0s", false}, {"-1m", false}, {"bad", false}} {
		text := ""
		if tc.value != "" {
			text = "pass_every='" + tc.value + "'"
		}
		if err := os.WriteFile(p, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := LoadConfig()
		if (err == nil) != tc.valid {
			t.Fatalf("%s: %v", tc.value, err)
		}
		if tc.value == "" && c.PassEvery != "2m" {
			t.Fatal(c.PassEvery)
		}
	}
}

func TestUpWarnsWhenTimerStatusFails(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	human := Actor{"human", "human"}
	control(t, f, human, "up", "", "")
	t.Setenv("JAX_LIVE_STATUS_FAIL", "1")
	req := store.Request{Actor: "human", Command: "up"}
	r, err := f.Store.Write(context.Background(), req, func(tx *store.Tx) (string, error) { return f.Control(tx, human, "up", "") })
	if err != nil {
		t.Fatal(err)
	}
	warnings := f.AfterCommit(context.Background(), req, r.Effects)
	if r.Code != 0 || len(warnings) != 1 || !strings.Contains(warnings[0].Error(), "runtime status timer") {
		t.Fatalf("missing timer status warning: %v, %+v", warnings, r)
	}
	if calls(t, "spawn") != 1 {
		t.Fatal("spawned while live status unknown")
	}
}
