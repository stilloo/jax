package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stilloo/jax/contract"
)

func spawnPlan(reused bool, screen string) []reply {
	list := `{"blocks":[]}`
	if reused {
		list = `{"blocks":[{"block_id":"b","label":"agent"}]}`
	}
	plan := []reply{{[]string{"session", "ls", "--json"}, `{"sessions":[{"session_id":"s","label":"jax-key"}]}`, 0}, {[]string{"block", "list", "-s", "s", "--json"}, list, 0}}
	if reused {
		plan = append(plan, reply{[]string{"block", "call", "-s", "s", "-b", "b", "process"}, `{"last_exit":null}`, 0})
	} else {
		plan = append(plan, reply{[]string{"run", "-s", "s", "--label", "agent", "-c", "/home", "--focus=false", "--json", "--shell=none", "--", "env", "--", "JAX_KEY=key", "claude"}, `{"block_ids":["b"]}`, 0})
	}
	return append(plan, reply{[]string{"capture", "-s", "s", "-b", "b", "--trim"}, screen, 0})
}
func spawnInput() *bytes.Reader {
	data, _ := json.Marshal(contract.SpawnReq{Name: "agent", Cwd: "/home", Argv: []string{"claude"}, Env: map[string]string{"JAX_KEY": "key"}})
	return bytes.NewReader(data)
}
func TestReusedAndNewSpawnRespectPromptBudget(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		t.Run(map[bool]string{false: "new", true: "reused"}[reuse], func(t *testing.T) {
			file := stub(t, spawnPlan(reuse, "still loading")...)
			t.Setenv("REX_STUB_REPEAT", "still loading")
			old := promptTimeout
			promptTimeout = time.Second
			defer func() { promptTimeout = old }()
			started := time.Now()
			_, err := run(context.Background(), "spawn", spawnInput())
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "still loading") {
				t.Fatalf("prompt budget: %v after %v", err, time.Since(started))
			}
			finished(t, file)
		})
	}
}
func TestSpawnIgnoresOtherAgentsLabel(t *testing.T) {
	plan := spawnPlan(false, "❯ ")
	plan[1].Out = `{"blocks":[{"block_id":"someone-else","label":"other-agent"}]}`
	file := stub(t, plan...)
	if got := call(t, "spawn", contract.SpawnReq{Name: "agent", Cwd: "/home", Argv: []string{"claude"}, Env: map[string]string{"JAX_KEY": "key"}}).(contract.SpawnResp); got.Handle != "s/b" {
		t.Fatal(got)
	}
	finished(t, file)
}
func TestPromptCaptureErrorIsReturned(t *testing.T) {
	plan := spawnPlan(false, "Error: capture failed")
	plan[len(plan)-1].Code = 1
	file := stub(t, plan...)
	if _, err := run(context.Background(), "spawn", spawnInput()); err == nil || !strings.Contains(err.Error(), "capture failed") {
		t.Fatalf("capture error=%v", err)
	}
	finished(t, file)
}
func TestWaitNonTimeoutErrorIsReturned(t *testing.T) {
	file := stub(t, reply{[]string{"wait", "-s", "s", "b", "--for", "1s", "--json"}, "Error: server disconnected", 1})
	if _, err := run(context.Background(), "wait", strings.NewReader(`{"handle":"s/b","timeout_s":1}`)); err == nil || !strings.Contains(err.Error(), "server disconnected") {
		t.Fatalf("wait error=%v", err)
	}
	finished(t, file)
}
func TestSpawnRejectsEqualsInEnvKey(t *testing.T) {
	plan := spawnPlan(false, "❯ ")
	file := stub(t, plan[:2]...)
	req := contract.SpawnReq{Name: "agent", Cwd: "/home", Argv: []string{"claude"}, Env: map[string]string{"JAX_KEY": "key", "BAD=KEY": "value"}}
	data, _ := json.Marshal(req)
	if _, err := run(context.Background(), "spawn", bytes.NewReader(data)); err == nil || !strings.Contains(err.Error(), "invalid env key") {
		t.Fatalf("env error=%v", err)
	}
	finished(t, file)
}
func TestStopRefusesOwnProcessGroup(t *testing.T) {
	file := stub(t, reply{[]string{"block", "list", "-s", "s", "--json"}, `{"blocks":[{"block_id":"b"}]}`, 0}, reply{[]string{"block", "call", "-s", "s", "-b", "b", "process"}, `{"last_exit":null,"child":{"pid":` + jsonPID(os.Getpid()) + `}}`, 0})
	old := killGroup
	killGroup = func(int, syscall.Signal) error { return os.ErrPermission }
	defer func() { killGroup = old }()
	if _, err := run(context.Background(), "stop", strings.NewReader(`{"handle":"s/b"}`)); err == nil || !strings.Contains(err.Error(), "own process group") {
		t.Fatalf("own-group error=%v", err)
	}
	finished(t, file)
}
func jsonPID(pid int) string { data, _ := json.Marshal(pid); return string(data) }
func TestOrdinaryOperationDeadline(t *testing.T) {
	stub(t, reply{[]string{"block", "list", "-s", "s", "--json"}, `{"blocks":[]}`, 0})
	t.Setenv("REX_STUB_DELAY", "200ms")
	old := opTimeout
	opTimeout = 30 * time.Millisecond
	defer func() { opTimeout = old }()
	if _, err := run(context.Background(), "status", strings.NewReader(`{"handle":"s/b"}`)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ordinary deadline=%v", err)
	}
}
func TestStatusClosesExitedBlock(t *testing.T) {
	file := stub(t, reply{[]string{"block", "list", "-s", "s", "--json"}, `{"blocks":[{"block_id":"b"}]}`, 0}, reply{[]string{"block", "call", "-s", "s", "-b", "b", "process"}, `{"last_exit":{"exit_code":3}}`, 0}, reply{[]string{"block", "close", "-s", "s", "b"}, "", 0})
	if got := call(t, "status", contract.StatusReq{Handle: "s/b"}).(contract.StatusResp); got.State != contract.StateExited {
		t.Fatal(got)
	}
	finished(t, file)
}

func TestStopSessionCleanup(t *testing.T) {
	for _, state := range []string{"empty", "other blocks", "already closed"} {
		t.Run(state, func(t *testing.T) {
			blocks := `{"blocks":[{"block_id":"b"}]}`
			if state == "already closed" {
				blocks = `{"blocks":[]}`
			}
			plan := []reply{{[]string{"block", "list", "-s", "s", "--json"}, blocks, 0}}
			if state != "already closed" {
				plan = append(plan, reply{[]string{"block", "call", "-s", "s", "-b", "b", "process"}, `{"last_exit":null}`, 0}, reply{[]string{"send-key", "-s", "s", "-b", "b", "ctrl+c"}, "", 0}, reply{[]string{"send-key", "-s", "s", "-b", "b", "ctrl+c"}, "", 0}, reply{[]string{"block", "close", "-s", "s", "b"}, "", 0})
				last := `{"blocks":[]}`
				if state == "other blocks" {
					last = `{"blocks":[{"block_id":"other"}]}`
				}
				plan = append(plan, reply{[]string{"block", "list", "-s", "s", "--json"}, last, 0})
			}
			if state != "other blocks" {
				plan = append(plan, reply{[]string{"session", "ls", "--json"}, `{"sessions":[{"session_id":"s","label":"jax-key"}]}`, 0}, reply{[]string{"kill", "s"}, "", 0})
			}
			file := stub(t, plan...)
			call(t, "stop", contract.StopReq{Handle: "s/b"})
			finished(t, file)
		})
	}
}
func TestStopWaitsAfterKill(t *testing.T) {
	child := exec.Command("sleep", "60")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { child.Process.Kill(); child.Wait() }()
	file := stub(t, reply{[]string{"block", "list", "-s", "s", "--json"}, `{"blocks":[{"block_id":"b"}]}`, 0}, reply{[]string{"block", "call", "-s", "s", "-b", "b", "process"}, `{"last_exit":null,"child":{"pid":` + jsonPID(child.Process.Pid) + `}}`, 0}, reply{[]string{"send-key", "-s", "s", "-b", "b", "ctrl+c"}, "", 0}, reply{[]string{"send-key", "-s", "s", "-b", "b", "ctrl+c"}, "", 0}, reply{[]string{"block", "close", "-s", "s", "b"}, "", 0}, reply{[]string{"block", "list", "-s", "s", "--json"}, `{"blocks":[{"block_id":"another"}]}`, 0})
	oldKill, oldGrace := killGroup, termGrace
	defer func() { killGroup = oldKill; termGrace = oldGrace }()
	termGrace = 10 * time.Millisecond
	killed := time.Time{}
	polls := 0
	killGroup = func(_ int, sig syscall.Signal) error {
		if sig == syscall.SIGKILL {
			killed = time.Now()
		}
		if sig == 0 && !killed.IsZero() {
			polls++
			if time.Since(killed) >= 100*time.Millisecond {
				return syscall.ESRCH
			}
		}
		return nil
	}
	call(t, "stop", contract.StopReq{Handle: "s/b"})
	if killed.IsZero() || polls < 2 || time.Since(killed) < 100*time.Millisecond {
		t.Fatal("stop returned before post-KILL disappearance")
	}
	finished(t, file)
}

func TestPromptPollReturnsBeforeParentDeadline(t *testing.T) {
	file := stub(t, reply{[]string{"capture", "-s", "s", "-b", "b", "--trim"}, "loading without prompt", 0})
	t.Setenv("REX_STUB_REPEAT", "loading without prompt")
	if promptTimeout != 25*time.Second || opTimeout != 30*time.Second {
		t.Fatal("prompt budget must leave time to return its diagnostic")
	}
	old := promptTimeout
	promptTimeout = time.Second
	defer func() { promptTimeout = old }()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	started := time.Now()
	err := awaitPrompt(ctx, "s", "b", "claude")
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "loading without prompt") || time.Since(started) >= 3*time.Second {
		t.Fatalf("diagnostic did not precede caller deadline: %v", err)
	}
	finished(t, file)
}
