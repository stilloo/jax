package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func liveRuntime(t *testing.T, f Factory) Factory {
	t.Helper()
	f.Config.Runtime = "live"
	f.Config.Agents = []AgentConfig{{Name: "worker-1", Role: "worker", CLI: []string{"agent"}}}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("JAX_LIVE_CALLS", filepath.Join(dir, "calls"))
	t.Setenv("JAX_LIVE_STATE", "idle")
	script := `#!/bin/sh
request=$(cat)
printf '%s %s\n' "$1" "$request" >> "$JAX_LIVE_CALLS"
case "$1" in
status) test "$JAX_LIVE_STATUS_FAIL" != 1 || exit 1; printf '{"state":"%s"}' "$JAX_LIVE_STATE";;
stop) test "$JAX_LIVE_STOP_FAIL" != 1 || exit 1; printf '{}';;
doorbell) test "$JAX_LIVE_DOORBELL_FAIL" != 1 || exit 1; printf '{}';;
spawn) if [ -n "$JAX_SPAWN_STARTED" ];then : > "$JAX_SPAWN_STARTED";while [ ! -e "$JAX_SPAWN_RELEASE" ];do sleep .01;done;fi; test "$JAX_LIVE_SPAWN_FAIL" != 1 || exit 1; name=$(printf '%s' "$request" | sed -n 's/.*"name":"\([^"]*\)".*/\1/p'); printf '{"handle":"%s"}' "$name";;
*) printf '{}';;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "jax-runtime-live"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return f
}
func calls(t *testing.T, op string) int {
	t.Helper()
	b, _ := os.ReadFile(os.Getenv("JAX_LIVE_CALLS"))
	n := 0
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, op+" ") {
			n++
		}
	}
	return n
}
func agentsPass(t *testing.T, f Factory) {
	t.Helper()
	if _, err := f.passAgents(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func TestRestartLimitDecidesBeforeSpawnAndExpires(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	agentsPass(t, f)
	t.Setenv("JAX_LIVE_STATE", "exited")
	for i := 0; i < 4; i++ {
		agentsPass(t, f)
	}
	if calls(t, "spawn") != 3 {
		t.Fatal("restart limit", calls(t, "spawn"))
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='restart'"); got != "2" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE kind='dead' AND body='worker-1 restarted 3 times in an hour'"); got != "1" {
		t.Fatal(got)
	}
	setNow(t, 60)
	agentsPass(t, f)
	if calls(t, "spawn") != 4 {
		t.Fatal("hour did not expire")
	}
}
func TestFailedReplacementRetriesSameDecision(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	agentsPass(t, f)
	t.Setenv("JAX_LIVE_STATE", "exited")
	t.Setenv("JAX_LIVE_SPAWN_FAIL", "1")
	agentsPass(t, f)
	agentsPass(t, f)
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='restart'"); got != "1" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT spawn_gen FROM agent WHERE name='worker-1'"); got != "1" {
		t.Fatal(got)
	}
	t.Setenv("JAX_LIVE_SPAWN_FAIL", "")
	agentsPass(t, f)
	if got := specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name='worker-1'"); !strings.HasSuffix(got, "-g1") {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='restart'"); got != "1" {
		t.Fatal(got)
	}
}
func TestStoppedAgentRetainsFailedStopAndRetries(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	agentsPass(t, f)
	if _, err := f.Store.DB.Exec("UPDATE agent SET desired='stopped'"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JAX_LIVE_STOP_FAIL", "1")
	agentsPass(t, f)
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM agent WHERE handle IS NOT NULL"); got != "1" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='side_effect'"); got != "1" {
		t.Fatal(got)
	}
	t.Setenv("JAX_LIVE_STOP_FAIL", "")
	agentsPass(t, f)
	if calls(t, "stop") != 2 || calls(t, "spawn") != 1 {
		t.Fatal("stop not retried")
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM agent WHERE handle IS NOT NULL"); got != "0" {
		t.Fatal(got)
	}
}
func TestHungThresholdsAndSilentRestart(t *testing.T) {
	for _, tc := range []struct {
		hook    string
		minute  int
		restart bool
	}{{"stop", 14, false}, {"stop", 15, false}, {"stop", 16, true}, {"pre_tool", 60, false}, {"pre_tool", 119, false}, {"pre_tool", 120, false}, {"pre_tool", 121, true}} {
		t.Run(fmt.Sprint(tc), func(t *testing.T) {
			f := liveRuntime(t, inProgressFixture(t))
			if _, err := f.Store.DB.Exec("UPDATE agent SET last_hook=? WHERE name='worker-1'", tc.hook); err != nil {
				t.Fatal(err)
			}
			setNow(t, tc.minute)
			agentsPass(t, f)
			want := 0
			if tc.restart {
				want = 1
			}
			if calls(t, "stop") != want || calls(t, "spawn") != want {
				t.Fatal("hung decision", calls(t, "stop"), calls(t, "spawn"))
			}
			if !tc.restart {
				return
			}
			setNow(t, tc.minute+15)
			agentsPass(t, f)
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE kind='dead'"); got != "0" {
				t.Fatal(got)
			}
			setNow(t, tc.minute+16)
			agentsPass(t, f)
			agentsPass(t, f)
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE body='worker-1 silent after restart'"); got != "1" {
				t.Fatal(got)
			}
			if calls(t, "spawn") != 1 {
				t.Fatal("silent agent restarted in loop")
			}
		})
	}
}
func TestHungSkipsWakeStaleStoppedAndUsesContinuingFloor(t *testing.T) {
	for _, mode := range []string{"wake", "floor", "stale", "stopped", "null-hook"} {
		t.Run(mode, func(t *testing.T) {
			f := liveRuntime(t, inProgressFixture(t))
			f = withWindow(t, f, 20, 0)
			switch mode {
			case "wake":
				f.window.Wake = true
			case "floor":
				f.window.Floor = parsed("2026-11-05T00:19:00Z")
			case "stale":
				amendTicket(t, f)
			case "stopped":
				if _, err := f.Store.DB.Exec("UPDATE agent SET desired='stopped'"); err != nil {
					t.Fatal(err)
				}
			case "null-hook":
				if _, err := f.Store.DB.Exec("UPDATE agent SET last_hook=NULL,last_hook_at=NULL"); err != nil {
					t.Fatal(err)
				}
			}
			agentsPass(t, f)
			want := 0
			if mode == "null-hook" {
				want = 1
			}
			if calls(t, "spawn") != want {
				t.Fatal(mode, calls(t, "spawn"))
			}
		})
	}
}
func TestHungFailedStopRetainsSession(t *testing.T) {
	f := liveRuntime(t, inProgressFixture(t))
	setNow(t, 16)
	t.Setenv("JAX_LIVE_STOP_FAIL", "1")
	agentsPass(t, f)
	if calls(t, "spawn") != 0 {
		t.Fatal("spawned before old session stopped")
	}
	if got := specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name='worker-1'"); got != "live" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='restart'"); got != "0" {
		t.Fatal(got)
	}
	t.Setenv("JAX_LIVE_STOP_FAIL", "")
	agentsPass(t, f)
	if calls(t, "spawn") != 1 {
		t.Fatal("hung stop not retried")
	}
}
func TestStopForActivityAndWorkingIn(t *testing.T) {
	for _, tc := range []struct {
		state, hook, at, reason string
		working, stop           bool
	}{
		{"working", "stop", "old", "lost", false, true}, {"unsupported", "pre_tool", "old", "lost", false, true}, {"idle", "post_tool", "recent", "lost", false, true}, {"idle", "stop", "old", "lost", false, false},
		{"unsupported", "post_tool", "old", "lost", false, false}, {"working", "stop", "old", "stall", true, true}, {"working", "stop", "old", "stall", false, false},
	} {
		t.Run(fmt.Sprint(tc), func(t *testing.T) {
			f := liveRuntime(t, ticketFixture(t))
			runBookkeep(t, f, f.EnsureAgents)
			at := "2026-11-05T00:00:00Z"
			if tc.at == "recent" {
				at = "2026-11-05T00:08:00Z"
			}
			setNow(t, 10)
			if tc.working {
				addTickets(t, f)
				assignTicket(t, f, "T-1", "worker-1")
			}
			if _, err := f.Store.DB.Exec("UPDATE agent SET handle='live',last_state=?,last_hook=?,last_hook_at=?,stop_for=? WHERE name='worker-1'", tc.state, tc.hook, at, "T-1/c1:"+tc.reason); err != nil {
				t.Fatal(err)
			}
			if err := f.passStops(context.Background()); err != nil {
				t.Fatal(err)
			}
			want := 0
			if tc.stop {
				want = 1
			}
			if calls(t, "stop") != want {
				t.Fatal("wrong stop decision")
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM agent WHERE stop_for IS NOT NULL"); got != "0" {
				t.Fatal(got)
			}
			if got := specValue(t, f.Store.DB, "SELECT json_extract(detail,'$.stopped') FROM log WHERE kind='stop'"); got != fmt.Sprint(want) {
				t.Fatal(got)
			}
			if got := specValue(t, f.Store.DB, "SELECT json_extract(detail,'$.for') FROM log WHERE kind='stop'"); got != "T-1/c1:"+tc.reason {
				t.Fatal(got)
			}
		})
	}
}
func TestFailedStopForClearsFlagButRetriesBeforeRespawn(t *testing.T) {
	f := liveRuntime(t, inProgressFixture(t))
	if _, err := f.Store.DB.Exec("UPDATE agent SET last_state='working',stop_for='T-1/c1:lost' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JAX_LIVE_STOP_FAIL", "1")
	if err := f.passStops(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT COALESCE(stop_for,'clear')||'/'||handle FROM agent WHERE name='worker-1'"); got != "clear/live" {
		t.Fatal(got)
	}
	agentsPass(t, f)
	if calls(t, "spawn") != 0 {
		t.Fatal("spawn during failed stop")
	}
	t.Setenv("JAX_LIVE_STOP_FAIL", "")
	agentsPass(t, f)
	if calls(t, "stop") != 3 || calls(t, "spawn") != 1 {
		t.Fatal("lost stop retry", calls(t, "stop"), calls(t, "spawn"))
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='restart'"); got != "1" {
		t.Fatal(got)
	}
}

func TestRestartDecisionAndHandleRetirementAreAtomic(t *testing.T) {
	f := liveRuntime(t, inProgressFixture(t))
	setNow(t, 16)
	if _, err := f.Store.DB.Exec("CREATE TRIGGER fail_restart BEFORE INSERT ON log WHEN NEW.kind='restart' BEGIN SELECT RAISE(ABORT,'restart failure');END"); err != nil {
		t.Fatal(err)
	}
	_, err := f.passAgents(context.Background())
	var coded interface{ Code() int }
	if !errors.As(err, &coded) || coded.Code() != 1811 {
		t.Fatalf("expected SQLITE_CONSTRAINT_TRIGGER: %v", err)
	}
	if got := specValue(t, f.Store.DB, "SELECT COALESCE(handle,'NULL')||'/'||spawn_gen FROM agent WHERE name='worker-1'"); got != "live/0" {
		t.Fatal("retired without restart decision", got)
	}
	if _, err := f.Store.DB.Exec("DROP TRIGGER fail_restart"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JAX_LIVE_STATE", "exited")
	agentsPass(t, f)
	if got := specValue(t, f.Store.DB, "SELECT json_extract(detail,'$.reason') FROM log WHERE kind='restart'"); got != "hung" {
		t.Fatal("lost restart reason", got)
	}
}

func TestFreshHookAfterHungRestartAllowsNewDetection(t *testing.T) {
	f := liveRuntime(t, inProgressFixture(t))
	setNow(t, 16)
	agentsPass(t, f)
	agentLog(t, f, "worker-1", "hook", "stop", "", "{}")
	if _, err := f.Store.DB.Exec("UPDATE agent SET last_hook='stop',last_hook_at='2026-11-05T00:16:00Z'"); err != nil {
		t.Fatal(err)
	}
	setNow(t, 32)
	agentsPass(t, f)
	if calls(t, "spawn") != 2 {
		t.Fatal("fresh hook ignored")
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE body='worker-1 silent after restart'"); got != "0" {
		t.Fatal(got)
	}
}
