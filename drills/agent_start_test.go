package drills

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentStartupWithIsolatedProfiles(t *testing.T) {
	h := newHarness(t)
	claude := h.write(filepath.Join(h.bin, "claude"), "#!/bin/sh\nprintf '{\"oauthAccount\":{\"emailAddress\":\"fake@example.invalid\"}}' > \"$CLAUDE_CONFIG_DIR/.claude.json\"\n")
	codex := h.write(filepath.Join(h.bin, "codex"), "#!/bin/sh\ntest \"$1\" = login || exit 1\nprintf '{}' > \"$CODEX_HOME/auth.json\"\n")
	for _, path := range []string{claude, codex} {
		if err := os.Chmod(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	h.write(filepath.Join(h.home, "config.toml"), fmt.Sprintf(`runtime='fake'
forge='github'
test_clock=true
isolate_user_config=true
[[agent]]
name='dispatcher'
role='dispatcher'
cli=[%q]
[[agent]]
name='worker-1'
role='worker'
cli=[%q]
[[agent]]
name='worker-2'
role='worker'
cli=[%q]
`, claude, codex, codex))
	for _, dir := range []string{filepath.Join(h.env["HOME"], ".agents", "skills", "personal"), filepath.Join(h.home, "profiles", "codex")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	skill := h.write(filepath.Join(h.env["HOME"], ".agents", "skills", "personal", "SKILL.md"), "personal skill")
	h.write(filepath.Join(h.home, "profiles", "codex", "AGENTS.md"), "shared agent instructions")
	if output := h.run(h.repo, 3, "up"); !strings.Contains(output, "jax auth claude") {
		t.Fatal(output)
	}
	h.run(h.repo, 0, "auth", "claude")
	if output := h.run(h.repo, 3, "up"); !strings.Contains(output, "jax auth codex") {
		t.Fatal(output)
	}
	h.run(h.repo, 0, "auth", "codex")
	var scenario strings.Builder
	jax := filepath.Join(h.bin, "jax")
	for _, name := range []string{"dispatcher", "worker-1", "worker-2"} {
		fmt.Fprintf(&scenario, "[[agent.%s.step]]\non='You are %s in jax.'\nhook='start'\nrun=[[%q,'whoami']]\n", name, name, jax)
	}
	h.write(filepath.Join(h.fake, "scenario.toml"), scenario.String())
	h.run(h.repo, 0, "up")
	h.pass()
	var state map[string]struct {
		Cwd string
		Env map[string]string
	}
	data, err := os.ReadFile(filepath.Join(h.fake, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"dispatcher", "worker-1", "worker-2"} {
		checkout := filepath.Join(h.agentHome(name), "repo")
		a := state["jax-"+h.key+"-"+name+"-g0"]
		if a.Cwd != checkout {
			t.Fatalf("%s cwd=%s", name, a.Cwd)
		}
		h.ran(name, checkout, jax, "whoami")
		for _, event := range h.events() {
			if event.Op == "run" && event.Cwd == checkout && !strings.HasPrefix(event.Output, name+"\n") {
				t.Fatalf("identity=%s", event.Output)
			}
		}
		h.want(checkout, "SELECT last_hook_cwd FROM agent WHERE name=?", name)
		if got := h.git(checkout, "remote", "get-url", "origin"); got != h.git(h.repo, "remote", "get-url", "origin") {
			t.Fatal(got)
		}
		if got := h.git(checkout, "status", "--porcelain"); got != "" {
			t.Fatal(got)
		}
		key, cli := "CODEX_HOME", "codex"
		if name == "dispatcher" {
			key, cli = "CLAUDE_CONFIG_DIR", "claude"
		}
		if a.Env[key] != filepath.Join(h.home, "profiles", cli) {
			t.Fatalf("profile=%v", a.Env)
		}
	}
	config, err := os.ReadFile(filepath.Join(h.home, "profiles", "codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(config), skill) || !strings.Contains(string(config), "enabled = false") {
		t.Fatalf("skills=%s", config)
	}
	for _, dir := range []string{h.env["CLAUDE_CONFIG_DIR"], h.env["CODEX_HOME"]} {
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("personal profile changed: %v %v", entries, err)
		}
	}
}

func TestCheckoutFailureNeedsYouRecovery(t *testing.T) {
	h := newHarness(t)
	h.write(filepath.Join(h.home, "config.toml"), `runtime='fake'
forge='github'
test_clock=true
[[agent]]
name='worker-1'
role='worker'
cli=['scripted-worker']
`)
	origin := h.git(h.repo, "remote", "get-url", "origin")
	missing := filepath.Join(h.root, "missing.git")
	h.git(h.repo, "remote", "set-url", "origin", missing)
	for attempt := 0; attempt < 2; attempt++ {
		h.pass()
		needs := h.digest()
		if len(needs.Items) != 1 || needs.Items[0].Kind != "agent_checkout" || !strings.HasPrefix(needs.Items[0].Body, "worker-1: clone:") || !strings.Contains(needs.Items[0].Body, missing) {
			t.Fatalf("needs-you=%+v", needs)
		}
		h.want("1", "SELECT count(*) FROM item WHERE kind='agent_checkout'")
		h.want("0", "SELECT count(*) FROM agent WHERE handle IS NOT NULL")
	}
	h.expectedSideEffects = "2"
	h.want("2", "SELECT count(*) FROM log WHERE kind='side_effect' AND result LIKE 'failed:%' AND detail='agent checkout worker-1'")
	h.git(h.repo, "remote", "set-url", "origin", origin)
	h.pass()
	if needs := h.digest(); len(needs.Items) != 0 {
		t.Fatalf("needs-you=%+v", needs)
	}
	h.want("1", "SELECT count(*) FROM item WHERE kind='agent_checkout' AND state='answered' AND answer='checkout succeeded' AND answered_by='pass' AND answered_at IS NOT NULL")
	h.want("1", "SELECT count(*) FROM agent WHERE name='worker-1' AND handle IS NOT NULL")
}
