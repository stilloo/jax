package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stilloo/jax/contract"
)

// Each helper invocation forwards the runtime request to the test's process owner.
func TestRuntimeStub(t *testing.T) {
	if os.Getenv("JAX_CHECK_STUB") != "1" {
		return
	}
	op := os.Args[len(os.Args)-1]
	data, _ := io.ReadAll(os.Stdin)
	resp, err := http.Post(os.Getenv("JAX_CHECK_URL")+"/"+op, "application/json", bytes.NewReader(data))
	if err != nil {
		os.Exit(2)
	}
	defer resp.Body.Close()
	io.Copy(os.Stdout, resp.Body)
	if resp.StatusCode != 200 {
		os.Exit(1)
	}
	os.Exit(0)
}

type echoProcess struct {
	cmd   *exec.Cmd
	input io.WriteCloser
	mu    sync.Mutex
	text  bytes.Buffer
	done  chan struct{}
	code  int
}
type captureWriter struct{ p *echoProcess }

func (w captureWriter) Write(b []byte) (int, error) {
	w.p.mu.Lock()
	defer w.p.mu.Unlock()
	return w.p.text.Write(b)
}
func echoRuntime(t *testing.T, lose string) func() {
	t.Helper()
	var mu sync.Mutex
	stops := 0
	spawns := 0
	var childPID int
	if lose == "child" {
		child := exec.Command("sleep", "60")
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		childPID = child.Process.Pid
		t.Cleanup(func() { child.Process.Kill(); child.Wait() })
	}
	agents := map[string]*echoProcess{}
	stopped := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			contract.SpawnReq
			Handle   string
			Text     string
			TimeoutS int `json:"timeout_s"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		p := agents[req.Handle]
		var resp any = struct{}{}
		switch strings.TrimPrefix(r.URL.Path, "/") {
		case "spawn":
			spawns++
			if req.Headless != strings.Contains(strings.Join(req.Argv, " "), "--headless") {
				http.Error(w, "headless mismatch", 400)
				return
			}
			if lose != "" {
				for i, a := range req.Argv {
					if a == "35" {
						req.Argv[i] = "0"
					}
				}
			}
			if req.Env["JAX_KEY"] != "check" {
				http.Error(w, "missing JAX_KEY", 400)
				return
			}
			p = agents[req.Name]
			if p == nil {
				p = &echoProcess{done: make(chan struct{})}
				p.cmd = exec.Command(req.Argv[0], req.Argv[1:]...)
				p.cmd.Dir = req.Cwd
				p.cmd.Env = os.Environ()
				p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				p.cmd.Stdout = captureWriter{p}
				p.cmd.Stderr = captureWriter{p}
				var err error
				p.input, err = p.cmd.StdinPipe()
				if err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				if err = p.cmd.Start(); err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				agents[req.Name] = p
				go func(p *echoProcess) {
					err := p.cmd.Wait()
					if err != nil {
						if e, ok := err.(*exec.ExitError); ok {
							p.code = e.ExitCode()
						}
					}
					close(p.done)
				}(p)
			}
			handle := req.Name
			if lose == "idempotence" && spawns == 2 {
				handle += "-different"
			}
			resp = contract.SpawnResp{Handle: handle}
		case "capture":
			if p == nil {
				http.Error(w, "missing", 404)
				return
			}
			p.mu.Lock()
			text := p.text.String()
			if childPID > 0 {
				lines := strings.Split(text, "\n")
				for i, line := range lines {
					if strings.HasPrefix(line, "child: ") {
						lines[i] = fmt.Sprintf("child: %d", childPID)
					}
				}
				text = strings.Join(lines, "\n")
			}
			resp = contract.CaptureResp{Text: text}
			p.mu.Unlock()
		case "doorbell":
			if p == nil {
				http.Error(w, "missing", 404)
				return
			}
			if lose != "all" && !(lose == "busy" && req.Text == "after-busy") {
				fmt.Fprintln(p.input, req.Text)
			}
		case "status":
			state := contract.StateUnsupported
			if lose == "status" || (lose == "stop" && stops > 0) {
				state = contract.StateExited
			}
			if p == nil {
				state = contract.StateExited
			} else {
				select {
				case <-p.done:
					state = contract.StateExited
				default:
				}
			}
			if lose == "stopped-idle" && stops > 0 {
				state = contract.StateIdle
			}
			resp = contract.StatusResp{State: state}
		case "stop":
			stopped[req.Handle]++
			stops++
			if lose == "stop" && stops == 1 {
				break
			}
			if p != nil {
				p.cmd.Process.Signal(syscall.SIGTERM)
				select {
				case <-p.done:
				case <-time.After(time.Second):
					syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
					<-p.done
				}
				if lose != "group" {
					syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
				}
				deadline := time.Now().Add(time.Second)
				for lose != "group" && syscall.Kill(-p.cmd.Process.Pid, 0) == nil && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
			}
		case "wait":
			if p == nil {
				http.Error(w, "missing", 404)
				return
			}
			select {
			case <-p.done:
				code := p.code
				if lose == "exit" {
					code = 4
				}
				resp = contract.WaitResp{Exited: true, Code: code}
			case <-time.After(time.Duration(req.TimeoutS) * time.Second):
				resp = contract.WaitResp{}
			}
		default:
			http.Error(w, "unknown op", 400)
			return
		}
		json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(func() {
		server.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, p := range agents {
			syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		}
	})
	dir := t.TempDir()
	script := "#!/bin/sh\nexec \"$JAX_CHECK_BINARY\" -test.run=^TestRuntimeStub$ -- \"$1\"\n"
	if err := os.WriteFile(filepath.Join(dir, "jax-runtime-probe"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JAX_CHECK_BINARY", os.Args[0])
	t.Setenv("JAX_CHECK_STUB", "1")
	t.Setenv("JAX_CHECK_URL", server.URL)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() {
		mu.Lock()
		defer mu.Unlock()
		for name := range agents {
			if stopped[name] == 0 {
				t.Errorf("spawned handle not stopped: %s", name)
			}
		}
	}
}
func TestRuntimeCheckWithoutStore(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "jax")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	for _, lose := range []string{"", "all", "busy"} {
		t.Run(lose, func(t *testing.T) {
			for _, k := range []string{"HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
				t.Setenv(k, t.TempDir())
			}

			assertStopped := echoRuntime(t, lose)
			home := filepath.Join(t.TempDir(), "no-jax-home")
			t.Setenv("JAX_HOME", home)
			cmd := exec.Command(bin, "runtime", "check", "probe")
			cmd.Dir = t.TempDir()
			var out, stderr bytes.Buffer
			cmd.Stdout = &out
			cmd.Stderr = &stderr
			ctx, cancel := context.WithTimeout(context.Background(), 70*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- cmd.Run() }()
			var err error
			select {
			case err = <-done:
			case <-ctx.Done():
				cmd.Process.Kill()
				t.Fatal("runtime check hung")
			}
			if lose == "" {
				if err != nil || strings.Contains(out.String(), "FAIL") || strings.Count(out.String(), "PASS") != 8 {
					t.Fatalf("check: %v\n%s\n%s", err, &out, &stderr)
				}
			} else {
				label := "doorbell"
				if lose == "busy" {
					label = "busy doorbell"
				}
				if err == nil || !strings.Contains(out.String(), "FAIL "+label+":") {
					t.Fatalf("lost doorbell passed: %v %s", err, &out)
				}
			}
			assertStopped()
			if _, err := os.Stat(home); !os.IsNotExist(err) {
				t.Fatal("runtime check opened a store")
			}
		})
	}
}
func TestEchoAgentHeadlessAndBusy(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "jax")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	for _, k := range []string{"HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		t.Setenv(k, t.TempDir())
	}
	t.Setenv("JAX_HOME", filepath.Join(t.TempDir(), "missing"))

	cmd := exec.Command(bin, "__echo-agent", "--headless", "--exit", "3")
	out, err := cmd.CombinedOutput()
	if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 3 || strings.Contains(string(out), "echo>") {
		t.Fatalf("headless: %v %s", err, out)
	}
	if strings.Contains(string(out), "child:") {
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "child: ") {
				pid, _ := strconv.Atoi(strings.TrimPrefix(line, "child: "))
				if pid > 1 {
					syscall.Kill(pid, syscall.SIGKILL)
				}
			}
		}
		t.Fatal("headless run spawned a child")
	}
	cmd = exec.Command(bin, "__echo-agent")
	cmd.Stdin = strings.NewReader("sleep 3\nhello\nexit\n")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	start := time.Now()
	out, err = cmd.CombinedOutput()
	if err != nil || time.Since(start) < 3*time.Second || !strings.Contains(string(out), "echo: hello") || !strings.Contains(string(out), "echo>") {
		t.Fatalf("echo: %v %s", err, out)
	}
	defer syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	assertEchoChildSurvives(t, out)
	if _, err := os.Stat(os.Getenv("JAX_HOME")); !os.IsNotExist(err) {
		t.Fatal("echo agent opened store")
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"runtime", "check", "probe", "--rid", "x"}, &stdout, &stderr); code != 5 {
		t.Fatalf("runtime check accepted rid: %d", code)
	}
}

func TestRuntimeCheckRejectsBrokenContract(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "jax")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	for _, mode := range []string{"idempotence", "status", "stop", "child", "group", "stopped-idle", "exit", "long"} {
		t.Run(mode, func(t *testing.T) {
			for _, k := range []string{"HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
				t.Setenv(k, t.TempDir())
			}
			t.Setenv("JAX_HOME", filepath.Join(t.TempDir(), "missing"))
			assertStopped := echoRuntime(t, mode)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, "runtime", "check", "probe")
			cmd.Dir = t.TempDir()
			out, err := cmd.CombinedOutput()
			labels := map[string]string{"idempotence": "idempotent spawn", "status": "status", "stop": "stop and children", "child": "stop and children", "group": "stop and children", "stopped-idle": "stop and children", "exit": "headless exit", "long": "long wait"}
			if err == nil || !strings.Contains(string(out), "FAIL "+labels[mode]) {
				t.Fatalf("bad %s accepted: %v %s", mode, err, out)
			}
			assertStopped()
		})
	}
}

func assertEchoChildSurvives(t *testing.T, out []byte) {
	t.Helper()
	found := false
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "child: ") {
			found = true
			pid, _ := strconv.Atoi(strings.TrimPrefix(line, "child: "))
			if pid <= 1 {
				t.Fatal("invalid child pid")
			}
			if syscall.Kill(pid, 0) != nil {
				t.Fatal("agent reaped its child")
			}
			syscall.Kill(pid, syscall.SIGINT)
			syscall.Kill(pid, syscall.SIGTERM)
			syscall.Kill(pid, syscall.SIGHUP)
			time.Sleep(50 * time.Millisecond)
			if syscall.Kill(pid, 0) != nil {
				t.Fatal("child did not resist terminal signals")
			}
		}
	}
	if !found {
		t.Fatal("echo agent did not start a child")
	}
}
