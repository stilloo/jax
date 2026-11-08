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

	"github.com/stilloo/jax/contract"
)

type fakeFixture struct {
	binary, dir, home string
	env               []string
}

func newFakeFixture(t *testing.T) fakeFixture {
	t.Helper()
	f := fakeFixture{binary: filepath.Join(t.TempDir(), "jax-runtime-fake"), dir: t.TempDir(), home: t.TempDir()}
	if out, err := exec.Command("go", "build", "-o", f.binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "JAX_") {
			f.env = append(f.env, entry)
		}
	}
	f.env = append(f.env, "JAX_FAKE_DIR="+f.dir, "JAX_HOME="+f.home, "JAX_FAKE_KEY=key", "JAX_AGENT=must-be-removed")
	return f
}
func (f fakeFixture) call(t *testing.T, op string, req, resp any, wantError bool) {
	t.Helper()
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.binary, op)
	cmd.Env = f.env
	cmd.Stdin = bytes.NewReader(data)
	out, err := cmd.CombinedOutput()
	if (err != nil) != wantError {
		t.Fatalf("%s: %v: %s", op, err, out)
	}
	if resp != nil {
		if err := json.Unmarshal(out, resp); err != nil {
			t.Fatalf("%s response: %v: %s", op, err, out)
		}
	}
}
func (f fakeFixture) scenario(t *testing.T, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, "scenario.toml"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}
func TestSpawnAndStatus(t *testing.T) {
	f := newFakeFixture(t)
	var capabilities contract.CapabilitiesResp
	f.call(t, "capabilities", struct{}{}, &capabilities, false)
	if capabilities.Contract != 1 || len(capabilities.Ops) != 5 || capabilities.Hosts {
		t.Fatalf("capabilities=%+v", capabilities)
	}
	req := contract.SpawnReq{Name: "worker-1", Cwd: f.home, Argv: []string{"worker"}, Env: map[string]string{"KEY": "value"}}
	var first, second contract.SpawnResp
	f.call(t, "spawn", req, &first, false)
	data, err := os.ReadFile(filepath.Join(f.dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]map[string]any
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	saved["worker-1"]["state"] = "working"
	saved["worker-1"]["cursor"] = 5
	data, err = json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "state.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	f.call(t, "spawn", req, &second, false)
	if first.Handle != "worker-1" || second.Handle != first.Handle {
		t.Fatalf("spawn handles=%+v %+v", first, second)
	}
	var status contract.StatusResp
	f.call(t, "status", contract.StatusReq{Handle: first.Handle}, &status, false)
	if status.State != contract.StateWorking {
		t.Fatalf("spawn reset live state=%s", status.State)
	}
	data, err = os.ReadFile(filepath.Join(f.dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if saved["worker-1"]["cursor"] != float64(5) {
		t.Fatal("spawn reset live cursor")
	}
	f.call(t, "stop", contract.StopReq{Handle: first.Handle}, &struct{}{}, false)
	f.call(t, "status", contract.StatusReq{Handle: first.Handle}, &status, false)
	if status.State != contract.StateExited {
		t.Fatalf("state=%s", status.State)
	}
	f.call(t, "status", contract.StatusReq{Handle: "missing"}, &status, false)
	if status.State != contract.StateExited {
		t.Fatalf("unknown state=%s", status.State)
	}
}

func TestSpawnAndStopReportEventLogFailure(t *testing.T) {
	for _, op := range []string{"spawn", "stop"} {
		t.Run(op, func(t *testing.T) {
			f := newFakeFixture(t)
			spawn := contract.SpawnReq{Name: "worker-1", Cwd: f.home}
			log := filepath.Join(f.dir, "log.jsonl")
			var req any = spawn
			if op == "stop" {
				f.call(t, "spawn", spawn, &contract.SpawnResp{}, false)
				if err := os.Remove(log); err != nil {
					t.Fatal(err)
				}
				req = contract.StopReq{Handle: "worker-1"}
			}
			if err := os.MkdirAll(log, 0700); err != nil {
				t.Fatal(err)
			}
			var response contract.ErrorResp
			f.call(t, op, req, &response, true)
			if !strings.Contains(response.Error.Message, "log.jsonl") {
				t.Fatal(response)
			}
		})
	}
}
func TestDoorbellMismatch(t *testing.T) {
	f := newFakeFixture(t)
	f.scenario(t, "[[agent.worker-1.step]]\non='expected'\nrun=[]\n")
	f.call(t, "spawn", contract.SpawnReq{Name: "worker-1", Cwd: f.home}, &contract.SpawnResp{}, false)
	var failure contract.ErrorResp
	f.call(t, "doorbell", contract.DoorbellReq{Handle: "worker-1", Text: "wrong"}, &failure, true)
	if failure.Error.Message == "" {
		t.Fatal("missing mismatch explanation")
	}
	f.call(t, "doorbell", contract.DoorbellReq{Handle: "worker-1", Text: "expected"}, &struct{}{}, false)
	f.call(t, "doorbell", contract.DoorbellReq{Handle: "worker-1", Text: "no steps left"}, &struct{}{}, false)
	data, err := os.ReadFile(filepath.Join(f.dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]struct {
		Cursor    int      `json:"cursor"`
		Doorbells []string `json:"doorbells"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	if state["worker-1"].Cursor != 1 || len(state["worker-1"].Doorbells) != 3 {
		t.Fatalf("state=%s", data)
	}
}
func TestNestedDoorbellStep(t *testing.T) {
	if os.Getenv("JAX_TEST_NESTED") == "1" {
		if os.Getenv("JAX_AGENT") != "" {
			os.Exit(9)
		}
		cmd := exec.Command(os.Getenv("JAX_TEST_FAKE_BIN"), "doorbell")
		cmd.Stdin = strings.NewReader(`{"handle":"jax-key-worker-1-g0","text":"nested"}`)
		if out, err := cmd.CombinedOutput(); err != nil {
			os.Stdout.Write(out)
			os.Exit(8)
		}
		os.Exit(0)
	}
	f := newFakeFixture(t)
	// JSON strings are also valid TOML strings for these filesystem paths.
	testBinary, _ := json.Marshal(os.Args[0])
	f.scenario(t, "[[agent.worker-1.step]]\non='outer'\nrun=[["+string(testBinary)+",'-test.run=^TestNestedDoorbellStep$']]\n[[agent.worker-1.step]]\non='nested'\nrun=[]\n")
	f.call(t, "spawn", contract.SpawnReq{Name: "jax-key-worker-1-g0", Cwd: f.home, Env: map[string]string{"JAX_TEST_NESTED": "1", "JAX_TEST_FAKE_BIN": f.binary, "JAX_AGENT": "remove-spawn-env-too"}}, &contract.SpawnResp{}, false)
	f.call(t, "doorbell", contract.DoorbellReq{Handle: "jax-key-worker-1-g0", Text: "outer"}, &struct{}{}, false)
	data, err := os.ReadFile(filepath.Join(f.dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]struct {
		Cursor int `json:"cursor"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	if state["jax-key-worker-1-g0"].Cursor != 2 {
		t.Fatalf("state=%s", data)
	}
	log, err := os.ReadFile(filepath.Join(f.dir, "log.jsonl"))
	if err != nil || !bytes.Contains(log, []byte("nested")) || !bytes.Contains(log, []byte("-test.run")) {
		t.Fatalf("log=%s, %v", log, err)
	}
}

func TestScenarioExitAndWorktree(t *testing.T) {
	f := newFakeFixture(t)
	cwd := filepath.Join(f.home, "worktrees", "key", "T-cache-c7")
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	f.scenario(t, `[[agent.worker-1.step]]
on='run'
cd='{worktree T-cache 7}'
run=[['/bin/sh','-c','printf expected-output; exit 3']]
exit=[3]
[[agent.worker-1.step]]
on='wrong exit'
run=[['/bin/sh','-c','printf failure-output; exit 2']]
exit=[0]
`)
	name := "jax-key-worker-1-g4"
	f.call(t, "spawn", contract.SpawnReq{Name: name, Cwd: f.home}, &contract.SpawnResp{}, false)
	f.call(t, "doorbell", contract.DoorbellReq{Handle: name, Text: "run"}, &struct{}{}, false)
	f.call(t, "doorbell", contract.DoorbellReq{Handle: name, Text: "wrong exit"}, &contract.ErrorResp{}, true)
	file, err := os.Open(filepath.Join(f.dir, "log.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	found := 0
	for decoder.More() {
		var e struct {
			Op, Cwd, Output string
			Code            int
		}
		if err := decoder.Decode(&e); err != nil {
			t.Fatal(err)
		}
		if e.Op != "run" {
			continue
		}
		found++
		if found == 1 && (e.Cwd != cwd || e.Code != 3 || e.Output != "expected-output") {
			t.Fatalf("first run=%+v", e)
		}
		if found == 2 && (e.Code != 2 || e.Output != "failure-output") {
			t.Fatalf("failed run=%+v", e)
		}
	}
	if found != 2 {
		t.Fatalf("run records=%d", found)
	}
}

func TestDoorbellExitedAndTerminalFailure(t *testing.T) {
	f := newFakeFixture(t)
	f.scenario(t, `[[agent.worker-1.step]]
on='first'
run=[['/bin/sh','-c','printf failure; exit 2']]
[[agent.worker-1.step]]
on='later'
run=[['/bin/sh','-c','printf must-not-run']]
`)
	req := contract.SpawnReq{Name: "worker-1", Cwd: f.home}
	f.call(t, "spawn", req, &contract.SpawnResp{}, false)
	f.call(t, "stop", contract.StopReq{Handle: "worker-1"}, &struct{}{}, false)
	var exited contract.ErrorResp
	f.call(t, "doorbell", contract.DoorbellReq{Handle: "worker-1", Text: "first"}, &exited, true)
	if !strings.Contains(exited.Error.Message, "exited") {
		t.Fatalf("exited failure=%s", exited.Error.Message)
	}
	f.call(t, "spawn", req, &contract.SpawnResp{}, false)
	var first contract.ErrorResp
	f.call(t, "doorbell", contract.DoorbellReq{Handle: "worker-1", Text: "first"}, &first, true)
	if !strings.Contains(first.Error.Message, "scenario failed at step 1:") {
		t.Fatalf("first failure=%s", first.Error.Message)
	}
	f.call(t, "spawn", req, &contract.SpawnResp{}, false)
	var later contract.ErrorResp
	f.call(t, "doorbell", contract.DoorbellReq{Handle: "worker-1", Text: "later"}, &later, true)
	if later.Error.Message != first.Error.Message {
		t.Fatalf("failure changed: %s -> %s", first.Error.Message, later.Error.Message)
	}
	f.call(t, "stop", contract.StopReq{Handle: "worker-1"}, &struct{}{}, false)
	f.call(t, "doorbell", contract.DoorbellReq{Handle: "worker-1", Text: "first"}, &later, true)
	if later.Error.Message != first.Error.Message {
		t.Fatalf("stopped failure changed: %s -> %s", first.Error.Message, later.Error.Message)
	}
	data, err := os.ReadFile(filepath.Join(f.dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var states map[string]struct {
		Failure string `json:"failure"`
		Cursor  int    `json:"cursor"`
	}
	if err := json.Unmarshal(data, &states); err != nil {
		t.Fatal(err)
	}
	if states["worker-1"].Failure != first.Error.Message || states["worker-1"].Cursor != 1 {
		t.Fatalf("failed scenario state=%s", data)
	}
	log, err := os.ReadFile(filepath.Join(f.dir, "log.jsonl"))
	if err != nil || bytes.Contains(log, []byte("must-not-run")) {
		t.Fatalf("later step ran: %s, %v", log, err)
	}
}

func TestScenarioHookUsesSessionEnvironmentAndHome(t *testing.T) {
	f := newFakeFixture(t)
	bin := t.TempDir()
	record := filepath.Join(bin, "hook")
	script := `#!/bin/sh
payload=$(cat)
printf '{"args":"%s","agent":"%s","payload":%s}' "$*" "$JAX_AGENT" "$payload" > "$JAX_TEST_HOOK_RECORD"
`
	if err := os.WriteFile(filepath.Join(bin, "jax"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "JAX_TEST_HOOK_RECORD="+record)
	f.scenario(t, "[[agent.worker-1.step]]\non='assigned'\nhook='prompt'\nrun=[]\n")
	f.call(t, "spawn", contract.SpawnReq{Name: "jax-key-worker-1-g0", Cwd: f.home, Env: map[string]string{"JAX_AGENT": "worker-1"}}, &contract.SpawnResp{}, false)
	f.call(t, "doorbell", contract.DoorbellReq{Handle: "jax-key-worker-1-g0", Text: "assigned"}, &struct{}{}, false)
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Args, Agent string
		Payload     struct{ Cwd string }
	}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	if result.Args != "__hook prompt" || result.Agent != "worker-1" || result.Payload.Cwd != f.home {
		t.Fatalf("%s", data)
	}
}
