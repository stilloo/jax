package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stilloo/jax/contract"
)

type reply struct {
	Args []string
	Out  string
	Code int
}

func TestRexStub(t *testing.T) {
	if os.Getenv("REX_STUB_CHILD") != "1" {
		return
	}
	if delay := os.Getenv("REX_STUB_DELAY"); delay != "" {
		d, _ := time.ParseDuration(delay)
		time.Sleep(d)
	}
	data, err := os.ReadFile(os.Getenv("REX_STUB_PLAN"))
	if err != nil {
		os.Exit(90)
	}
	var plan []reply
	if len(data) == 2 && string(data) == "[]" && os.Getenv("REX_STUB_REPEAT") != "" {
		fmt.Print(os.Getenv("REX_STUB_REPEAT"))
		os.Exit(0)
	}
	if json.Unmarshal(data, &plan) != nil || len(plan) == 0 {
		os.Exit(91)
	}
	args := os.Args
	for i, s := range args {
		if s == "--" {
			args = args[i+1:]
			break
		}
	}
	want := append([]string{"--timeout", "10s"}, plan[0].Args...)
	if !reflect.DeepEqual(args, want) {
		fmt.Fprintf(os.Stderr, "rex args=%q want=%q", args, want)
		os.Exit(92)
	}
	if trace := os.Getenv("REX_STUB_CAPTURE_TIMES"); trace != "" && len(args) > 2 && args[2] == "capture" {
		file, _ := os.OpenFile(trace, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		fmt.Fprintln(file, time.Now().UnixNano())
		file.Close()
	}
	next, _ := json.Marshal(plan[1:])
	os.WriteFile(os.Getenv("REX_STUB_PLAN"), next, 0600)
	if strings.HasPrefix(plan[0].Out, "Error:") {
		fmt.Fprint(os.Stderr, plan[0].Out)
	} else {
		fmt.Print(plan[0].Out)
	}
	os.Exit(plan[0].Code)
}
func stub(t *testing.T, plan ...reply) string {
	t.Helper()
	dir := t.TempDir()
	for _, k := range []string{"HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		t.Setenv(k, t.TempDir())
	}
	file := filepath.Join(dir, "plan.json")
	data, _ := json.Marshal(plan)
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REX_STUB_PLAN", file)
	t.Setenv("REX_STUB_CHILD", "1")
	t.Setenv("REX_STUB_BINARY", os.Args[0])
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "rex"), []byte("#!/bin/sh\nexec \"$REX_STUB_BINARY\" -test.run=^TestRexStub$ -- \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return file
}
func finished(t *testing.T, file string) {
	t.Helper()
	data, _ := os.ReadFile(file)
	if string(data) != "[]" {
		t.Fatalf("unexecuted Rex calls: %s", data)
	}
}
func call(t *testing.T, op string, req any) any {
	t.Helper()
	data, _ := json.Marshal(req)
	resp, err := run(context.Background(), op, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}
func TestSpawnAndIdempotence(t *testing.T) {
	req := contract.SpawnReq{Name: "jax-key-worker-1-g0", Cwd: "/home", Argv: []string{"claude", "--user-option"}, Env: map[string]string{"JAX_KEY": "key", "Z": "a b", "A": "$(literal)"}}
	plan := []reply{
		{[]string{"session", "ls", "--json"}, `{"sessions":[]}`, 0},
		{[]string{"new", "jax-key", "--json"}, `{"session_id":"s","initial_windows":[{"block_ids":["initial"]}]}`, 0},
		{[]string{"block", "close", "-s", "s", "initial"}, `{}`, 0},
		{[]string{"block", "list", "-s", "s", "--json"}, `{"blocks":[]}`, 0},
		{[]string{"run", "-s", "s", "--label", req.Name, "-c", "/home", "--focus=false", "--json", "--shell=none", "--", "env", "--", "A=$(literal)", "JAX_KEY=key", "Z=a b", "claude", "--user-option"}, `{"block_ids":["b"]}`, 0},
		{[]string{"capture", "-s", "s", "-b", "b", "--trim"}, "loading: ❯ is quoted text", 0},
		{[]string{"capture", "-s", "s", "-b", "b", "--trim"}, "welcome\n❯ ", 0},
		{[]string{"session", "ls", "--json"}, `{"sessions":[{"session_id":"s","label":"jax-key"}]}`, 0},
		{[]string{"block", "list", "-s", "s", "--json"}, `{"blocks":[{"block_id":"b","label":"jax-key-worker-1-g0"}]}`, 0},
		{[]string{"block", "call", "-s", "s", "-b", "b", "process"}, `{"last_exit":null,"child":{"pid":1}}`, 0},
		{[]string{"capture", "-s", "s", "-b", "b", "--trim"}, "❯ ", 0},
	}
	file := stub(t, plan...)
	trace := filepath.Join(t.TempDir(), "captures")
	t.Setenv("REX_STUB_CAPTURE_TIMES", trace)
	for i := 0; i < 2; i++ {
		got := call(t, "spawn", req).(contract.SpawnResp)
		if got.Handle != "s/b" {
			t.Fatal(got)
		}
	}
	finished(t, file)
	data, _ := os.ReadFile(trace)
	var first, second int64
	fmt.Sscan(string(data), &first, &second)
	if second-first < int64(500*time.Millisecond) {
		t.Fatal("prompt poll interval too short", second-first)
	}
}
func TestSpawnHeadlessAndDeadLabel(t *testing.T) {
	req := contract.SpawnReq{Name: "agent", Cwd: "/home", Argv: []string{"jax", "__echo-agent", "--headless"}, Env: map[string]string{"JAX_KEY": "check"}, Headless: true}
	file := stub(t,
		reply{[]string{"session", "ls", "--json"}, `{"sessions":[{"session_id":"s","label":"jax-check"}]}`, 0},
		reply{[]string{"block", "list", "-s", "s", "--json"}, `{"blocks":[{"block_id":"old","label":"agent"}]}`, 0},
		reply{[]string{"block", "call", "-s", "s", "-b", "old", "process"}, `{"last_exit":{"exit_code":3}}`, 0},
		reply{[]string{"run", "-s", "s", "--label", "agent", "-c", "/home", "--focus=false", "--json", "--shell=none", "--keep-open", "--", "env", "--", "JAX_KEY=check", "jax", "__echo-agent", "--headless"}, `{"block_ids":["b"]}`, 0})
	if got := call(t, "spawn", req).(contract.SpawnResp); got.Handle != "s/b" {
		t.Fatal(got)
	}
	finished(t, file)
}
func TestPromptRecognitionAndTimeout(t *testing.T) {
	for _, tc := range []struct{ cli, prompt string }{{"codex", "› "}, {"jax", "echo> "}} {
		t.Run(tc.cli, func(t *testing.T) {
			file := stub(t, reply{[]string{"session", "ls", "--json"}, `{"sessions":[{"session_id":"s","label":"jax-key"}]}`, 0}, reply{[]string{"block", "list", "-s", "s", "--json"}, `{"blocks":[]}`, 0}, reply{[]string{"run", "-s", "s", "--label", "n", "-c", "/home", "--focus=false", "--json", "--shell=none", "--", "env", "--", "JAX_KEY=key", tc.cli}, `{"block_ids":["b"]}`, 0}, reply{[]string{"capture", "-s", "s", "-b", "b", "--trim"}, tc.prompt, 0})
			call(t, "spawn", contract.SpawnReq{Name: "n", Cwd: "/home", Argv: []string{tc.cli}, Env: map[string]string{"JAX_KEY": "key"}})
			finished(t, file)
		})
	}
	file := stub(t, reply{[]string{"session", "ls", "--json"}, `{"sessions":[{"session_id":"s","label":"jax-key"}]}`, 0}, reply{[]string{"block", "list", "-s", "s", "--json"}, `{"blocks":[]}`, 0}, reply{[]string{"run", "-s", "s", "--label", "n", "-c", "/home", "--focus=false", "--json", "--shell=none", "--", "env", "--", "JAX_KEY=key", "claude"}, `{"block_ids":["b"]}`, 0}, reply{[]string{"capture", "-s", "s", "-b", "b", "--trim"}, "discard\n" + strings.Repeat("loading\n", 19) + "last screen", 0})
	t.Setenv("REX_STUB_REPEAT", "discard\n"+strings.Repeat("loading\n", 19)+"last screen")
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	data, _ := json.Marshal(contract.SpawnReq{Name: "n", Cwd: "/home", Argv: []string{"claude"}, Env: map[string]string{"JAX_KEY": "key"}})
	_, err := run(ctx, "spawn", bytes.NewReader(data))
	if err == nil || !strings.Contains(err.Error(), "last screen") || strings.Contains(err.Error(), "discard") {
		t.Fatalf("prompt timeout=%v", err)
	}
	finished(t, file)
}
func TestDoorbellAndCapture(t *testing.T) {
	shortenDoorbellWaits(t)
	text := "hello 'literal' $(no-shell)"
	file := stub(t, reply{[]string{"capture", "-s", "s", "-b", "b", "--trim"}, "› ", 0}, reply{[]string{"send", "-s", "s", "-b", "b", text}, "", 0}, reply{[]string{"send-key", "-s", "s", "-b", "b", "enter"}, "", 0}, reply{[]string{"capture", "-s", "s", "-b", "b", "--trim"}, "› ", 0}, reply{[]string{"capture", "-s", "s", "-b", "b", "--trim"}, "old\nline\nlast\n", 0})
	call(t, "doorbell", contract.DoorbellReq{Handle: "s/b", Text: text})
	if got := call(t, "capture", contract.CaptureReq{Handle: "s/b", Lines: 2}).(contract.CaptureResp); got.Text != "line\nlast" {
		t.Fatal(got)
	}
	finished(t, file)
	file = stub(t, reply{[]string{"capture", "-s", "s", "-b", "b", "--trim"}, "› ", 0}, reply{[]string{"send", "-s", "s", "-b", "b", "hello"}, "Error: block gone", 3})
	_, err := run(context.Background(), "doorbell", strings.NewReader(`{"handle":"s/b","text":"hello"}`))
	if err == nil || !strings.Contains(err.Error(), "block gone") {
		t.Fatalf("missing block error: %v", err)
	}
	finished(t, file)
}
func TestStatusMapping(t *testing.T) {
	for _, tc := range []struct{ name, process, program, want string }{{"gone", "", "", "exited"}, {"exited", `{"last_exit":{"exit_code":0}}`, "", "exited"}, {"working", `{"last_exit":null}`, `{"records":[{"app":"claude-code","state":"working","updated_at":"now"}]}`, "working"}, {"idle", `{"last_exit":null}`, `{"records":[{"app":"claude-code","state":"idle","updated_at":"now"}]}`, "idle"}, {"blocked", `{"last_exit":null}`, `{"records":[{"app":"claude-code","state":"blocked","updated_at":"now"}]}`, "blocked"}, {"done", `{"last_exit":null}`, `{"records":[{"app":"claude-code","state":"done","updated_at":"now"}]}`, "idle"},
		{"error", `{"last_exit":null}`, `{"records":[{"app":"claude-code","state":"error","updated_at":"now"}]}`, "idle"},
		{"permission", `{"last_exit":null}`, `{"records":[{"app":"claude-code","state":"blocked","kind":"permission","updated_at":"now"}]}`, "blocked"},
		{"input", `{"last_exit":null}`, `{"records":[{"effective_app":"claude-code","state":"blocked","kind":"question","updated_at":"now"}]}`, "blocked"},
		{"waiting", `{"last_exit":null}`, `{"records":[{"app":"claude-code","state":"waiting-on-user","updated_at":"now"}]}`, "blocked"},
		{"unsupported", `{"last_exit":null}`, `{"records":[{"app":"codex","state":"idle"}]}`, "unsupported"}, {"unknown report", `{"last_exit":null}`, `{"records":[{"app":"claude-code","state":"future"}]}`, "unsupported"}} {
		t.Run(tc.name, func(t *testing.T) {
			blocks := `{"blocks":[{"block_id":"b"}]}`
			if tc.name == "gone" {
				blocks = `{"blocks":[]}`
			}
			plan := []reply{{[]string{"block", "list", "-s", "s", "--json"}, blocks, 0}}
			if tc.process != "" {
				plan = append(plan, reply{[]string{"block", "call", "-s", "s", "-b", "b", "process"}, tc.process, 0})
			}
			if tc.name == "exited" {
				plan = append(plan, reply{[]string{"block", "close", "-s", "s", "b"}, "", 0})
			}
			if tc.program != "" {
				plan = append(plan, reply{[]string{"block", "call", "-s", "s", "-b", "b", "program_status"}, tc.program, 0})
			}
			file := stub(t, plan...)
			got := call(t, "status", contract.StatusReq{Handle: "s/b"}).(contract.StatusResp)
			if got.State != tc.want || (tc.want == "working" || tc.want == "idle" || tc.want == "blocked") && got.Since != "now" {
				t.Fatal(got)
			}
			finished(t, file)
		})
	}
}
func TestWaitMapping(t *testing.T) {
	for _, tc := range []struct {
		out    string
		code   int
		exited bool
		want   int
	}{{`{"exit_code":3}`, 3, true, 3}, {`{"exit_code":0}`, 0, true, 0}, {"Error: wait timed out after 40s: context deadline exceeded", 1, false, 0}} {
		t.Run(fmt.Sprint(tc), func(t *testing.T) {
			file := stub(t, reply{[]string{"wait", "-s", "s", "b", "--for", "40s", "--json"}, tc.out, tc.code})
			got := call(t, "wait", contract.WaitReq{Handle: "s/b", TimeoutS: 40}).(contract.WaitResp)
			if got.Exited != tc.exited || got.Code != tc.want {
				t.Fatal(got)
			}
			finished(t, file)
		})
	}
}
func TestStopSequenceAndGroupCleanup(t *testing.T) {
	child := exec.Command("sleep", "60")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Process.Kill()
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	descendant := exec.Command("sleep", "60")
	descendant.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: child.Process.Pid}
	if err := descendant.Start(); err != nil {
		t.Fatal(err)
	}
	defer descendant.Process.Kill()
	descendantDone := make(chan error, 1)
	go func() { descendantDone <- descendant.Wait() }()
	file := stub(t, reply{[]string{"block", "list", "-s", "s", "--json"}, `{"blocks":[{"block_id":"b"}]}`, 0}, reply{[]string{"block", "call", "-s", "s", "-b", "b", "process"}, fmt.Sprintf(`{"last_exit":null,"child":{"pid":%d}}`, child.Process.Pid), 0}, reply{[]string{"send-key", "-s", "s", "-b", "b", "ctrl+c"}, "", 0}, reply{[]string{"send-key", "-s", "s", "-b", "b", "ctrl+c"}, "", 0}, reply{[]string{"block", "close", "-s", "s", "b"}, "", 0}, reply{[]string{"block", "list", "-s", "s", "--json"}, `{"blocks":[]}`, 0}, reply{[]string{"session", "ls", "--json"}, `{"sessions":[{"session_id":"s"}]}`, 0}, reply{[]string{"kill", "s"}, "", 0})
	start := time.Now()
	call(t, "stop", contract.StopReq{Handle: "s/b"})
	if elapsed := time.Since(start); elapsed < time.Second || elapsed > 3*time.Second {
		t.Fatal("interrupts were not spaced")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("child survives stop")
	}
	select {
	case <-descendantDone:
	default:
		t.Fatal("process group member survives stop")
	}
	finished(t, file)
}
func TestInvalidRequests(t *testing.T) {
	stub(t)
	for _, tc := range []struct{ op, json string }{{"spawn", `{"argv":["echo"],"env":{}}`}, {"spawn", `{"env":{"JAX_KEY":"key"}}`}, {"status", `{"handle":"no-session"}`}, {"capture", `{"handle":"s/b","lines":-1}`}, {"wait", `{"handle":"s/b","timeout_s":-1}`}, {"unknown", `{}`}, {"spawn", `{`}} {
		_, err := run(context.Background(), tc.op, strings.NewReader(tc.json))
		if err == nil {
			t.Fatalf("accepted %s %s", tc.op, tc.json)
		}
		if tc.op == "capture" && !strings.Contains(err.Error(), "negative lines") {
			t.Fatalf("invalid capture reached Rex: %v", err)
		}
		if tc.op == "wait" && !strings.Contains(err.Error(), "negative timeout") {
			t.Fatalf("invalid wait reached Rex: %v", err)
		}
		if tc.op == "spawn" && tc.json != "{" && !strings.Contains(err.Error(), "JAX_KEY and argv") {
			t.Fatalf("invalid spawn reached Rex: %v", err)
		}
	}
	got := call(t, "capabilities", struct{}{}).(contract.CapabilitiesResp)
	if got.Contract != 1 || got.Hosts || !reflect.DeepEqual(got.Ops, []string{"capabilities", "spawn", "doorbell", "capture", "stop", "wait", "status"}) {
		t.Fatal(got)
	}
}

func TestWaitHasIndependentDeadline(t *testing.T) {
	file := stub(t, reply{[]string{"wait", "-s", "s", "b", "--for", "1s", "--json"}, `{"exit_code":0}`, 0})
	t.Setenv("REX_STUB_DELAY", "1.1s")
	old := opTimeout
	opTimeout = 20 * time.Millisecond
	defer func() { opTimeout = old }()
	call(t, "wait", contract.WaitReq{Handle: "s/b", TimeoutS: 1})
	finished(t, file)
}
func TestStubbornChild(t *testing.T) {
	if os.Getenv("REX_STUB_STUBBORN") != "1" {
		return
	}
	signal.Ignore(syscall.SIGTERM)
	fmt.Println("ready")
	time.Sleep(time.Hour)
	os.Exit(0)
}
func TestStopEscalatesToKill(t *testing.T) {
	child := exec.Command(os.Args[0], "-test.run=^TestStubbornChild$")
	child.Env = append(os.Environ(), "REX_STUB_STUBBORN=1")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	pipe, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Process.Kill()
	if line, err := bufio.NewReader(pipe).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("child readiness: %q %v", line, err)
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	file := stub(t, reply{[]string{"block", "list", "-s", "s", "--json"}, `{"blocks":[{"block_id":"b"}]}`, 0}, reply{[]string{"block", "call", "-s", "s", "-b", "b", "process"}, fmt.Sprintf(`{"last_exit":null,"child":{"pid":%d}}`, child.Process.Pid), 0}, reply{[]string{"send-key", "-s", "s", "-b", "b", "ctrl+c"}, "", 0}, reply{[]string{"send-key", "-s", "s", "-b", "b", "ctrl+c"}, "", 0}, reply{[]string{"block", "close", "-s", "s", "b"}, "", 0}, reply{[]string{"block", "list", "-s", "s", "--json"}, `{"blocks":[]}`, 0}, reply{[]string{"session", "ls", "--json"}, `{"sessions":[{"session_id":"s"}]}`, 0}, reply{[]string{"kill", "s"}, "", 0})
	start := time.Now()
	call(t, "stop", contract.StopReq{Handle: "s/b"})
	if time.Since(start) < 6*time.Second {
		t.Fatal("TERM grace period omitted")
	}
	select {
	case <-done:
	default:
		t.Fatal("stop returned before process exit")
	}
	finished(t, file)
}

func TestStatusWhenSessionIsGone(t *testing.T) {
	file := stub(t, reply{[]string{"block", "list", "-s", "s", "--json"}, "Error: session not found", 1}, reply{[]string{"session", "ls", "--json"}, `{"sessions":[]}`, 0})
	if got := call(t, "status", contract.StatusReq{Handle: "s/b"}).(contract.StatusResp); got.State != contract.StateExited {
		t.Fatal(got)
	}
	finished(t, file)
	file = stub(t, reply{[]string{"block", "list", "-s", "s", "--json"}, "Error: cannot read blocks", 1}, reply{[]string{"session", "ls", "--json"}, `{"sessions":[{"session_id":"s"}]}`, 0})
	if _, err := run(context.Background(), "status", strings.NewReader(`{"handle":"s/b"}`)); err == nil {
		t.Fatal("runtime error reported as death")
	}
	finished(t, file)
}
func TestStopMissingBlock(t *testing.T) {
	file := stub(t, reply{[]string{"block", "list", "-s", "s", "--json"}, `{"blocks":[]}`, 0}, reply{[]string{"session", "ls", "--json"}, `{"sessions":[{"session_id":"s"}]}`, 0}, reply{[]string{"kill", "s"}, "", 0})
	call(t, "stop", contract.StopReq{Handle: "s/b"})
	finished(t, file)
}
