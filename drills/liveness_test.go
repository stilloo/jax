package drills

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDrill3Liveness(t *testing.T) {
	h := staffedHarness(t)
	pass := func() {
		t.Helper()
		// Other sessions acknowledge their doorbells while the worker exercises hung recovery.
		for _, agent := range []string{"dispatcher", "worker-2"} {
			cmd := exec.Command(filepath.Join(h.bin, "jax"), "__hook", "prompt")
			cmd.Dir = h.agentHome(agent)
			cmd.Env = append(h.environment(false), "JAX_AGENT="+agent)
			cmd.Stdin = strings.NewReader("{}")
			if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 {
				t.Fatalf("%s prompt hook: %s %v", agent, out, err)
			}
		}
		h.pass()
	}
	config := filepath.Join(h.home, "config.toml")
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	// Keep deliberate clock advances inside the sleep-detection window.
	h.write(config, "pass_every='10m'\n"+string(data))
	scenario := `[[agent.worker-1.step]]
on='T-1 assigned'
cd='{worktree T-1 1}'
run=[['jax','req','start','T-1','--claim','1']]
[[agent.worker-1.step]]
on='from dispatcher; run jax inbox'
hook='pre_tool'
[[agent.worker-1.step]]
on='from dispatcher; run jax inbox'
hook='post_tool'
[[agent.worker-1.step]]
on='from dispatcher; run jax inbox'
hook='post_tool'
`
	h.scenario(scenario)
	h.assign("T-1", "worker-1")
	h.assign("T-2", "worker-2")
	// The hung phase concerns a working session, rather than idle doorbell recovery.
	statePath := filepath.Join(h.fake, "state.json")
	data, err = os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]map[string]any
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	handle := "jax-" + h.key + "-worker-1-g0"
	if state[handle] == nil {
		t.Fatal("worker session missing")
	}
	state[handle]["state"] = "working"
	data, err = json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	h.write(statePath, string(data))
	send := func(text string) {
		t.Helper()
		h.run(h.agentHome("dispatcher"), 0, "send", "worker-1", text)
		// The worker consumes peer messages, but no prompt hook consumes the ticket doorbell.
		h.run(h.agentHome("worker-1"), 0, "inbox")
	}
	send("pre-tool")
	send("post-tool")
	h.now = h.now.Add(10 * time.Minute)
	send("heartbeat")
	h.now = h.now.Add(10 * time.Minute)
	pass()
	h.want("0", "SELECT count(*) FROM log WHERE kind='restart'")
	h.want("0", "SELECT count(*) FROM item WHERE kind='dead'")
	h.want("1", "SELECT count(*) FROM log WHERE kind='hook' AND actor='worker-1' AND result='pre_tool'")
	h.want("2", "SELECT count(*) FROM log WHERE kind='hook' AND actor='worker-1' AND result='post_tool'")
	h.now = h.now.Add(6 * time.Minute) // Sixteen minutes since the last hook.
	pass()
	h.want("1", "SELECT count(*) FROM log WHERE kind='restart' AND actor='worker-1' AND json_extract(detail,'$.reason')='hung'")
	h.want("0", "SELECT count(*) FROM item WHERE kind='dead'")
	h.want("2", "SELECT count(*) FROM log WHERE command='req start' AND actor='worker-1'")
	h.want("1", "SELECT count(*) FROM log WHERE command='req start' AND actor='worker-1' AND result='no-op'")
	h.want("2", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text LIKE 'T-1 assigned,%' AND ticket='T-1' AND delivered_at IS NOT NULL")
	stop, spawn := -1, -1
	starts := 0
	for i, e := range h.events() {
		if e.Op == "stop" && e.Name == "jax-"+h.key+"-worker-1-g0" {
			stop = i
		}
		if e.Op == "spawn" && e.Name == "jax-"+h.key+"-worker-1-g1" {
			spawn = i
		}
		if e.Op == "run" && strings.Join(e.Argv, " ") == "jax req start T-1 --claim 1" {
			starts++
			if e.Code != 0 || (starts == 2 && strings.TrimSpace(e.Output) != "no-op") {
				t.Fatal("replayed start", e)
			}
		}
	}
	if stop < 0 || spawn <= stop || starts != 2 {
		t.Fatalf("stop=%d spawn=%d starts=%d", stop, spawn, starts)
	}
	// The new session repeats the hooks before continuing to progress monitoring.
	send("pre-tool")
	send("post-tool")
	send("heartbeat")
	h.scenario(scenario + `[[agent.worker-1.step]]
on='from dispatcher; run jax inbox'
hook='post_tool'
[[agent.worker-1.step]]
on='from dispatcher; run jax inbox'
hook='post_tool'
[[agent.worker-1.step]]
on='T-1: status? (no push for 1 h)'
hook='post_tool'
`)
	h.now = h.now.Add(19 * time.Minute)
	send("heartbeat")
	pass()
	h.now = h.now.Add(16 * time.Minute)
	send("heartbeat")
	pass()
	pass()
	h.want("1", "SELECT count(*) FROM outbox WHERE text='T-1: status? (no push for 1 h)' AND ticket='T-1' AND delivered_at IS NOT NULL")
	h.want("1", "SELECT count(*) FROM log WHERE kind='progress_asked' AND ticket='T-1'")
	h.want("1", "SELECT count(*) FROM log WHERE kind='restart' AND actor='worker-1'")
	h.want("0", "SELECT count(*) FROM log WHERE kind='wake'")
	h.want("0", "SELECT count(*) FROM item WHERE kind='dead'")
	for gen, want := range map[int]int{0: 5, 1: 8} {
		runs := 0
		for _, e := range h.events() {
			if e.Name == fmt.Sprintf("jax-%s-worker-1-g%d", h.key, gen) && (e.Op == "run" || e.Op == "hook") {
				runs++
			}
		}
		// The role step has no command; every other scripted step runs one.
		if runs != want-1 {
			t.Fatalf("generation %d executed %d steps, want %d", gen, runs, want-1)
		}
	}
}

func TestForgeCheckGit(t *testing.T) {
	h := newHarness(t)
	plugin := filepath.Join(h.bin, "jax-forge-git")
	if err := os.Rename(plugin, plugin+"-real"); err != nil {
		t.Fatal(err)
	}
	h.env["JAX_FORGE_CHECK_REAL"] = plugin + "-real"
	h.env["JAX_FORGE_CHECK_CALLS"] = filepath.Join(h.root, "forge-check-calls")
	h.write(plugin, "#!/bin/sh\nprintf '%s\\n' \"$1\" >> \"$JAX_FORGE_CHECK_CALLS\"\nexec \"$JAX_FORGE_CHECK_REAL\" \"$@\"\n")
	if err := os.Chmod(plugin, 0700); err != nil {
		t.Fatal(err)
	}
	out := h.run(h.repo, 0, "forge", "check", "git")
	want := "PASS open head\nPASS checks state\nPASS verdict idempotent\nPASS landed\nPASS closed"
	if out != want {
		t.Fatal(out)
	}
	calls, err := os.ReadFile(h.env["JAX_FORGE_CHECK_CALLS"])
	if err != nil || strings.Count(string(calls), "verdict\n") != 2 {
		t.Fatal("idempotent verdict calls", string(calls), err)
	}
}

func TestRoleDoorbellPrecedesHumanAssignment(t *testing.T) {
	h := newHarness(t)
	h.write(filepath.Join(h.fake, "scenario.toml"), `[[agent.dispatcher.step]]
on='You are dispatcher in jax.'
[[agent.worker-1.step]]
on='You are worker-1 in jax.'
[[agent.worker-1.step]]
on='T-1 assigned'
cd='{worktree T-1 2}'
run=[['jax','req','start','T-1','--claim','2']]
[[agent.worker-2.step]]
on='You are worker-2 in jax.'
[[agent.worker-2.step]]
on='T-1 assigned'
`)
	tickets := h.write(filepath.Join(h.root, "tickets.toml"), `[[ticket]]
id='T-1'
owns=['S-1']
[[ticket]]
id='T-2'
owns=['S-2']
deps=['T-1']
`)
	h.run(h.agentHome("dispatcher"), 0, "ticket", "add", tickets)
	// Keep T-1 owned and T-2 dependency-blocked so the pass cannot auto-assign.
	h.assign("T-1", "worker-2")
	h.pass()
	h.expectedViolations = "1"
	h.run(h.repo, 0, "assign", "T-1", "worker-1")
	role, assignment := -1, -1
	for i, e := range h.events() {
		if e.Op != "doorbell" || e.Name != "jax-"+h.key+"-worker-1-g0" {
			continue
		}
		if strings.HasPrefix(e.Text, "You are worker-1 in jax.") {
			role = i
		}
		if strings.HasPrefix(e.Text, "T-1 assigned,") {
			assignment = i
		}
	}
	if role < 0 || assignment <= role {
		t.Fatalf("role=%d assignment=%d", role, assignment)
	}
	h.want("1", "SELECT count(*) FROM log WHERE kind='violation' AND command='assign'")
}
