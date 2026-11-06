package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"
	"github.com/stilloo/jax/contract"
)

type agent struct {
	Handle    string            `json:"handle"`
	Cwd       string            `json:"cwd"`
	Argv      []string          `json:"argv"`
	Env       map[string]string `json:"env"`
	State     string            `json:"state"`
	Cursor    int               `json:"cursor"`
	Doorbells []string          `json:"doorbells"`
}
type step struct {
	On   string     `toml:"on"`
	Cd   string     `toml:"cd"`
	Run  [][]string `toml:"run"`
	Exit []int      `toml:"exit"`
}
type scenario struct {
	Agent map[string]struct {
		Step []step `toml:"step"`
	} `toml:"agent"`
}
type event struct {
	Op     string   `json:"op"`
	Name   string   `json:"name"`
	Text   string   `json:"text"`
	Cwd    string   `json:"cwd"`
	Argv   []string `json:"argv"`
	Code   int      `json:"code"`
	Output string   `json:"output"`
}

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		json.NewEncoder(os.Stdout).Encode(contract.ErrorResp{Error: contract.Error{Code: "fake", Message: err.Error()}})
		os.Exit(1)
	}
}
func lock(dir string) (func(), error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(dir, "state.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		file.Close()
		return nil, err
	}
	return func() { syscall.Flock(int(file.Fd()), syscall.LOCK_UN); file.Close() }, nil
}
func appendLog(dir string, e event) error {
	file, err := os.OpenFile(filepath.Join(dir, "log.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(file).Encode(e)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	return closeErr
}
func save(dir string, state map[string]*agent) error {
	file, err := os.CreateTemp(dir, ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(state)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), filepath.Join(dir, "state.json"))
}

var generation = regexp.MustCompile(`-g[0-9]+$`)
var worktree = regexp.MustCompile(`^\{worktree ([^ ]+) ([0-9]+)\}$`)

func scenarioName(name string) string {
	prefix := "jax-" + os.Getenv("JAX_FAKE_KEY") + "-"
	if strings.HasPrefix(name, prefix) {
		return generation.ReplaceAllString(strings.TrimPrefix(name, prefix), "")
	}
	return name
}
func run(args []string, input io.Reader, output io.Writer) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: jax-runtime-fake <op>")
	}
	op := args[0]
	if op == "capabilities" {
		return json.NewEncoder(output).Encode(contract.CapabilitiesResp{Contract: contract.Version, Ops: []string{"capabilities", "spawn", "doorbell", "status", "stop"}, Hosts: false})
	}
	var req struct {
		contract.SpawnReq
		Handle string `json:"handle"`
		Text   string `json:"text"`
	}
	if err := json.NewDecoder(input).Decode(&req); err != nil {
		return err
	}
	dir := os.Getenv("JAX_FAKE_DIR")
	if dir == "" {
		return fmt.Errorf("JAX_FAKE_DIR is not set")
	}
	unlock, err := lock(dir)
	if err != nil {
		return err
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	state := make(map[string]*agent)
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err == nil {
		if err = json.Unmarshal(data, &state); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	var resp any = struct{}{}
	var next *step
	var selected *agent
	var failure error
	switch op {
	case "spawn":
		selected = state[req.Name]
		if selected == nil || selected.State == contract.StateExited {
			selected = &agent{Handle: req.Name, Cwd: req.Cwd, Argv: req.Argv, Env: req.Env, State: contract.StateIdle, Doorbells: []string{}}
			state[req.Name] = selected
		}
		resp = contract.SpawnResp{Handle: selected.Handle}
	case "status":
		status := contract.StateExited
		if a := state[req.Handle]; a != nil {
			status = a.State
		}
		resp = contract.StatusResp{State: status}
	case "stop":
		if a := state[req.Handle]; a != nil {
			a.State = contract.StateExited
		}
	case "doorbell":
		if err := appendLog(dir, event{Op: "doorbell", Name: req.Handle, Text: req.Text}); err != nil {
			return err
		}
		selected = state[req.Handle]
		if selected == nil {
			return fmt.Errorf("unknown handle: %s", req.Handle)
		}
		selected.Doorbells = append(selected.Doorbells, req.Text)
		var plan scenario
		if _, err := toml.DecodeFile(filepath.Join(dir, "scenario.toml"), &plan); err != nil && !os.IsNotExist(err) {
			failure = err
			break
		}
		steps := plan.Agent[scenarioName(req.Handle)].Step
		if selected.Cursor < len(steps) {
			candidate := steps[selected.Cursor]
			if !strings.Contains(req.Text, candidate.On) {
				failure = fmt.Errorf("doorbell %q does not match next step %q", req.Text, candidate.On)
				break
			}
			if len(candidate.Exit) > 0 && len(candidate.Exit) != len(candidate.Run) {
				failure = fmt.Errorf("exit list must match run entries")
				break
			}
			selected.Cursor++
			next = &candidate
		}
	default:
		return fmt.Errorf("unsupported op: %s", op)
	}
	if err := save(dir, state); err != nil {
		return err
	}
	unlock()
	unlock = nil
	if failure != nil {
		return failure
	}
	if next != nil {
		cwd := selected.Cwd
		if next.Cd != "" {
			cwd = next.Cd
			if match := worktree.FindStringSubmatch(cwd); match != nil {
				cwd = filepath.Join(os.Getenv("JAX_HOME"), "worktrees", os.Getenv("JAX_FAKE_KEY"), match[1]+"-c"+match[2])
			}
		}
		env := make(map[string]string)
		for _, entry := range os.Environ() {
			key, value, _ := strings.Cut(entry, "=")
			env[key] = value
		}
		for key, value := range selected.Env {
			env[key] = value
		}
		delete(env, "JAX_AGENT")
		var entries []string
		for key, value := range env {
			entries = append(entries, key+"="+value)
		}
		for i, argv := range next.Run {
			if len(argv) == 0 {
				return fmt.Errorf("empty run entry")
			}
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Dir = cwd
			cmd.Env = entries
			out, err := cmd.CombinedOutput()
			code := 0
			if err != nil {
				code = -1
				if exit, ok := err.(*exec.ExitError); ok {
					code = exit.ExitCode()
				}
			}
			release, lockErr := lock(dir)
			if lockErr != nil {
				return lockErr
			}
			logErr := appendLog(dir, event{Op: "run", Name: req.Handle, Cwd: cwd, Argv: argv, Code: code, Output: string(out)})
			release()
			if logErr != nil {
				return logErr
			}
			want := 0
			if len(next.Exit) > 0 {
				want = next.Exit[i]
			}
			if code != want {
				return fmt.Errorf("run %v exited %d, expected %d: %s", argv, code, want, out)
			}
		}
	}
	return json.NewEncoder(output).Encode(resp)
}
