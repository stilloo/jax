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
	Failure   string            `json:"failure,omitempty"`
	Doorbells []string          `json:"doorbells"`
}
type step struct {
	On   string     `toml:"on"`
	Hook string     `toml:"hook"`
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
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "state.json"), data, 0600)
}
func load(dir string) (map[string]*agent, error) {
	state := make(map[string]*agent)
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err == nil {
		err = json.Unmarshal(data, &state)
	} else if os.IsNotExist(err) {
		err = nil
	}
	return state, err
}
func failStep(dir, name string, number int, cause error) error {
	unlock, err := lock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	state, err := load(dir)
	if err != nil {
		return err
	}
	a := state[name]
	if a.Failure == "" {
		a.Failure = fmt.Sprintf("scenario failed at step %d: %v", number, cause)
	}
	if err := save(dir, state); err != nil {
		return err
	}
	return fmt.Errorf("%s", a.Failure)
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
	state, err := load(dir)
	if err != nil {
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
		if err := appendLog(dir, event{Op: "spawn", Name: req.Name, Cwd: req.Cwd, Argv: req.Argv}); err != nil {
			return err
		}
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
		if err := appendLog(dir, event{Op: "stop", Name: req.Handle}); err != nil {
			return err
		}
	case "doorbell":
		if err := appendLog(dir, event{Op: "doorbell", Name: req.Handle, Text: req.Text}); err != nil {
			return err
		}
		selected = state[req.Handle]
		if selected == nil {
			return fmt.Errorf("unknown handle: %s", req.Handle)
		}
		if selected.Failure != "" {
			return fmt.Errorf("%s", selected.Failure)
		}
		if selected.State == contract.StateExited {
			return fmt.Errorf("handle exited: %s", req.Handle)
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
		var entries []string
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(entry, "JAX_AGENT=") {
				entries = append(entries, entry)
			}
		}
		for key, value := range selected.Env {
			if key != "JAX_AGENT" {
				entries = append(entries, key+"="+value)
			}
		}
		if next.Hook != "" {
			payload, _ := json.Marshal(map[string]string{"cwd": selected.Cwd})
			cmd := exec.Command("jax", "__hook", next.Hook)
			cmd.Dir = selected.Cwd
			cmd.Stdin = strings.NewReader(string(payload))
			cmd.Env = append(append([]string{}, entries...), "JAX_AGENT="+selected.Env["JAX_AGENT"])
			out, err := cmd.CombinedOutput()
			if err != nil {
				return failStep(dir, req.Handle, selected.Cursor, fmt.Errorf("hook: %w: %s", err, out))
			}
			if err := appendLog(dir, event{Op: "hook", Name: req.Handle, Cwd: selected.Cwd, Argv: []string{"jax", "__hook", next.Hook}, Output: string(out)}); err != nil {
				return err
			}
		}
		for i, argv := range next.Run {
			if len(argv) == 0 {
				return failStep(dir, req.Handle, selected.Cursor, fmt.Errorf("empty run entry"))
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
			if err := appendLog(dir, event{Op: "run", Name: req.Handle, Cwd: cwd, Argv: argv, Code: code, Output: string(out)}); err != nil {
				return err
			}
			want := 0
			if i < len(next.Exit) {
				want = next.Exit[i]
			}
			if code != want {
				return failStep(dir, req.Handle, selected.Cursor, fmt.Errorf("run %v exited %d, expected %d: %s", argv, code, want, out))
			}
		}
	}
	return json.NewEncoder(output).Encode(resp)
}
