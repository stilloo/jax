package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stilloo/jax/internal/core"
)

func hookCLI(t *testing.T, f cliFixture, cwd, agent, event, payload string) (string, string) {
	t.Helper()
	cmd := exec.Command(f.binary, "__hook", event)
	cmd.Dir = cwd
	cmd.Env = append(append([]string{}, f.env...), "JAX_AGENT="+agent)
	cmd.Stdin = strings.NewReader(payload)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("hook blocked CLI: %v %s", err, &stderr)
	}
	return out.String(), stderr.String()
}
func TestHookCLIIdentityAndPayload(t *testing.T) {
	f, key := liveCLIFixture(t)
	f.run(t, "", 0, "assign", "T-1", "worker-1")
	db := f.database(t)
	workerHome := filepath.Join(f.home, "homes", key, "worker-1")
	dispatcherHome := filepath.Join(f.home, "homes", key, "dispatcher")
	unconfiguredHome := filepath.Join(f.home, "homes", key, "outsider")
	worktree := filepath.Join(f.home, "worktrees", key, "T-1-c1")
	for _, dir := range []string{workerHome, dispatcherHome, unconfiguredHome} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	big := strings.Repeat("界", 200)
	for _, tc := range []struct{ where, actor, payloadCwd, want string }{
		{workerHome, "worker-1", worktree, "worker-1"},
		{worktree, "dispatcher", worktree, "dispatcher"},
		{dispatcherHome, "", dispatcherHome, "dispatcher"},
		{workerHome, "", workerHome, "worker-1"},
		{dispatcherHome, "unknown", dispatcherHome, "dispatcher"},
		{worktree, "", worktree, ""},
		{workerHome, "unknown", worktree, ""},
		{workerHome, "", unconfiguredHome, ""},
		{workerHome, "unknown", unconfiguredHome, ""},
	} {
		t.Run(tc.actor+tc.payloadCwd, func(t *testing.T) {
			before := cliValue(t, db, "SELECT count(*) FROM log")
			payload, _ := json.Marshal(map[string]any{"session_id": "session-1", "cwd": tc.payloadCwd, "hook_event_name": "PreToolUse", "tool_name": "Bash", "tool_input": map[string]string{"command": big}, "extra": "retained"})
			out, stderr := hookCLI(t, f, tc.where, tc.actor, "pre_tool", string(payload))
			if out != "" || stderr != "" {
				t.Fatalf("output %q %q", out, stderr)
			}
			if tc.want == "" {
				if cliValue(t, db, "SELECT count(*) FROM log") != before {
					t.Fatal("unowned hook logged")
				}
				return
			}
			if got := cliValue(t, db, "SELECT actor||'/'||result FROM log WHERE kind='hook' ORDER BY id DESC LIMIT 1"); got != tc.want+"/pre_tool" {
				t.Fatal(got)
			}
			if got := cliValue(t, db, "SELECT last_hook||'/'||last_hook_cwd FROM agent WHERE name=?", tc.want); got != "pre_tool/"+tc.payloadCwd {
				t.Fatal(got)
			}
			if got := cliValue(t, db, "SELECT last_hook_at FROM agent WHERE name=?", tc.want); got != "2026-11-05T00:00:00Z" {
				t.Fatal(got)
			}
			var detail map[string]any
			if err := json.Unmarshal([]byte(cliValue(t, db, "SELECT detail FROM log WHERE kind='hook' ORDER BY id DESC LIMIT 1")), &detail); err != nil {
				t.Fatal(err)
			}
			value, ok := detail["tool_input"].(string)
			if !ok || len(value) > 500 || len(value) < 497 || !utf8.ValidString(value) || detail["extra"] != "retained" {
				t.Fatalf("%+v", detail)
			}
		})
	}
	before := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='request'")
	for _, event := range []string{"start", "prompt", "post_tool", "stop"} {
		payload := `{"cwd":"recorded","tool_input":{"command":"pwd"},"unknown":true}`
		hookCLI(t, f, workerHome, "worker-1", event, payload)
	}
	if cliValue(t, db, "SELECT count(*) FROM log WHERE kind='request'") != before {
		t.Fatal("hook used request transaction")
	}
	var detail map[string]any
	json.Unmarshal([]byte(cliValue(t, db, "SELECT detail FROM log WHERE kind='hook' ORDER BY id DESC LIMIT 1")), &detail)
	if _, ok := detail["tool_input"].(map[string]any); !ok {
		t.Fatal("small input changed type")
	}
}
func TestHookErrorsNeverBlockAndNeverCreateStores(t *testing.T) {
	f, key := liveCLIFixture(t)
	home := filepath.Join(f.home, "homes", key, "worker-1")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	for _, where := range []string{f.repo, home} {
		t.Run(where, func(t *testing.T) {
			broken := f
			if where == home {
				broken.env = append(append([]string{}, f.env...), "JAX_HOME="+t.TempDir())
			}
			out, stderr := hookCLI(t, broken, where, "worker-1", "prompt", `{"cwd":"unrelated"}`)
			if out != "" || stderr == "" {
				t.Fatalf("%q %q", out, stderr)
			}
		})
	}
	db := f.database(t)
	if _, err := db.Exec("UPDATE kv SET value='0' WHERE key='schema_version'"); err != nil {
		t.Fatal(err)
	}
	out, stderr := hookCLI(t, f, home, "worker-1", "stop", `{"cwd":"home"}`)
	if out != "" || stderr == "" {
		t.Fatalf("broken store: %q %q", out, stderr)
	}
	if got := cliValue(t, db, "SELECT value FROM kv WHERE key='schema_version'"); got != "0" {
		t.Fatal(got)
	}
}
func TestHookHiddenFromUsage(t *testing.T) {
	var out, stderr bytes.Buffer
	if run([]string{"--help"}, &out, &stderr) != 0 || strings.Contains(out.String(), "__hook") {
		t.Fatalf("%s %s", &out, &stderr)
	}
}

func TestHookTransactionAndMalformedInput(t *testing.T) {
	f, key := liveCLIFixture(t)
	f.run(t, "", 0, "assign", "T-1", "worker-1")
	home := filepath.Join(f.home, "homes", key, "worker-1")
	db := f.database(t)
	out, stderr := hookCLI(t, f, home, "worker-1", "start", "{}")
	if out != "" || stderr != "" {
		t.Fatalf("environment actor needs no reported cwd: %q %q", out, stderr)
	}
	before := cliValue(t, db, "SELECT count(*) FROM log")
	missing := exec.Command(f.binary, "__hook")
	missing.Dir = home
	missing.Env = append(f.env, "JAX_AGENT=worker-1")
	if raw, err := missing.CombinedOutput(); err != nil || !strings.Contains(string(raw), "usage: jax __hook") {
		t.Fatalf("missing event: %v %s", err, raw)
	}
	for _, tc := range []struct{ event, payload string }{{"bad", `{}`}, {"stop", "{"}} {
		out, stderr = hookCLI(t, f, home, "worker-1", tc.event, tc.payload)
		if out != "" || stderr == "" {
			t.Fatalf("%q %q", out, stderr)
		}
	}
	if _, err := db.Exec("CREATE TRIGGER fail_hook BEFORE UPDATE OF last_hook ON agent BEGIN SELECT RAISE(ABORT,'hook field failure');END"); err != nil {
		t.Fatal(err)
	}
	out, stderr = hookCLI(t, f, home, "worker-1", "stop", `{"cwd":"after"}`)
	if out != "" || !strings.Contains(stderr, "hook field failure") {
		t.Fatalf("%q %q", out, stderr)
	}
	if cliValue(t, db, "SELECT count(*) FROM log") != before || cliValue(t, db, "SELECT last_hook FROM agent WHERE name='worker-1'") != "start" {
		t.Fatal("hook bookkeeping partially committed")
	}
}

func TestHookCannotCreateOrSelectAnotherStore(t *testing.T) {
	f, key := liveCLIFixture(t)
	home := filepath.Join(f.home, "homes", key, "dispatcher")
	other := filepath.Join(f.home, "homes", "other-key", "dispatcher")
	for _, dir := range []string{home, other} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	db := f.database(t)
	before := cliValue(t, db, "SELECT count(*) FROM log")
	payload, _ := json.Marshal(map[string]string{"cwd": other})
	out, stderr := hookCLI(t, f, home, "", "prompt", string(payload))
	if out != "" || stderr != "" || cliValue(t, db, "SELECT count(*) FROM log") != before {
		t.Fatalf("selected another store: %q %q", out, stderr)
	}
	fresh := t.TempDir()
	config, err := os.ReadFile(filepath.Join(f.home, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fresh, "config.toml"), config, 0600); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "JAX_HOME="+fresh)
	out, stderr = hookCLI(t, f, f.repo, "worker-1", "start", `{"cwd":"ignored"}`)
	if out != "" || stderr == "" {
		t.Fatalf("%q %q", out, stderr)
	}
	if _, err := os.Stat(filepath.Join(fresh, "stores")); !os.IsNotExist(err) {
		t.Fatal("hook created a store")
	}
}

func TestConfiguredHookRunsBuiltBinary(t *testing.T) {
	f, key := liveCLIFixture(t)
	f.run(t, "", 0, "assign", "T-1", "worker-1")
	t.Setenv("JAX_HOME", f.home)
	if err := core.WriteHookConfigs(key, "worker-1"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.home, "bin", "jax")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if raw, err := exec.Command("go", "build", "-o", path, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, raw)
	}
	data, err := os.ReadFile(filepath.Join(f.home, "stores", key, "hooks", "claude.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Hooks map[string][]struct{ Hooks []struct{ Command string } }
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", cfg.Hooks["UserPromptSubmit"][0].Hooks[0].Command)
	cmd.Dir = filepath.Join(f.home, "homes", key, "worker-1")
	cmd.Env = append(f.env, "JAX_AGENT=worker-1")
	cmd.Stdin = strings.NewReader(`{"cwd":"session-home","session_id":"real-shaped","prompt":"continue"}`)
	if raw, err := cmd.CombinedOutput(); err != nil || len(raw) != 0 {
		t.Fatalf("%v %s", err, raw)
	}
	if got := cliValue(t, f.database(t), "SELECT count(*) FROM log WHERE kind='hook' AND result='prompt' AND actor='worker-1'"); got != "1" {
		t.Fatal(got)
	}
}

func TestHookContentionReturnsPromptly(t *testing.T) {
	f, key := liveCLIFixture(t)
	f.run(t, "", 0, "assign", "T-1", "worker-1")
	db := f.database(t)
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	started := time.Now()
	out, stderr := hookCLI(t, f, filepath.Join(f.home, "homes", key, "worker-1"), "worker-1", "prompt", `{"cwd":"home"}`)
	if out != "" || stderr == "" {
		t.Fatalf("contention diagnostic: %q %q", out, stderr)
	}
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Fatalf("hook blocked CLI for %v", elapsed)
	}
}
func TestHookDeadlineInterruptsSQL(t *testing.T) {
	f, key := liveCLIFixture(t)
	f.run(t, "", 0, "assign", "T-1", "worker-1")
	db := f.database(t)
	if _, err := db.Exec(`CREATE TRIGGER slow_hook BEFORE INSERT ON log WHEN NEW.kind='hook' BEGIN
 SELECT sum(n) FROM (WITH RECURSIVE count(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM count WHERE n<100000000) SELECT n FROM count); END`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.binary, "__hook", "prompt")
	cmd.Dir = filepath.Join(f.home, "homes", key, "worker-1")
	cmd.Env = append(f.env, "JAX_AGENT=worker-1")
	cmd.Stdin = strings.NewReader(`{"cwd":"home"}`)
	started := time.Now()
	raw, err := cmd.CombinedOutput()
	if err != nil || len(raw) == 0 {
		t.Fatalf("deadline must diagnose and exit zero: %v %s", err, raw)
	}
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Fatalf("hook deadline exceeded: %v", elapsed)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='hook'"); got != "0" {
		t.Fatal("timed-out hook committed")
	}
}

func TestHookUsesShortBusyTimeout(t *testing.T) {
	f, key := liveCLIFixture(t)
	db := f.database(t)
	if _, err := db.Exec(`CREATE TRIGGER hook_timeout BEFORE INSERT ON log
 WHEN NEW.kind='hook' AND (SELECT * FROM pragma_busy_timeout)<>500
 BEGIN SELECT RAISE(ABORT,'unexpected hook busy timeout');END`); err != nil {
		t.Fatal(err)
	}
	out, stderr := hookCLI(t, f, filepath.Join(f.home, "homes", key, "worker-1"), "worker-1", "prompt", `{"cwd":"home"}`)
	if out != "" || stderr != "" {
		t.Fatalf("hook: %q %q", out, stderr)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='hook'"); got != "1" {
		t.Fatal("hook did not use short-timeout connection: " + got)
	}
}
