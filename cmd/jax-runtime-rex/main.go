package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/stilloo/jax/contract"
)

var opTimeout = 30 * time.Second

// Rex state -> runtime state. Done and error leave the CLI at its input prompt;
// blocked includes questions, permission requests, and authentication prompts.
var programStates = map[string]string{
	"working": contract.StateWorking,
	"idle":    contract.StateIdle,
	"done":    contract.StateIdle,
	"error":   contract.StateIdle,
	"blocked": contract.StateBlocked,
}

func main() {
	var result any
	var err error
	if len(os.Args) != 2 {
		err = fmt.Errorf("usage: jax-runtime-rex <op>")
	} else {
		result, err = run(context.Background(), os.Args[1], os.Stdin)
	}
	if err != nil {
		json.NewEncoder(os.Stdout).Encode(contract.ErrorResp{Error: contract.Error{Code: "rex", Message: err.Error()}})
		os.Exit(1)
	}
	json.NewEncoder(os.Stdout).Encode(result)
}
func rex(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "rex", append([]string{"--timeout", "10s"}, args...)...)
	var out, stderr strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if err != nil {
		err = fmt.Errorf("rex %s: %w: %s", args[0], err, stderr.String())
	}
	return out.String(), err
}
func query(ctx context.Context, result any, args ...string) error {
	out, err := rex(ctx, args...)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(out), result)
}

type block struct {
	ID    string `json:"block_id"`
	Label string `json:"label"`
}

func blocks(ctx context.Context, session string) ([]block, error) {
	var r struct{ Blocks []block }
	err := query(ctx, &r, "block", "list", "-s", session, "--json")
	if err != nil {
		var known struct {
			Sessions []struct {
				ID string `json:"session_id"`
			}
		}
		if query(ctx, &known, "session", "ls", "--json") == nil && !slices.ContainsFunc(known.Sessions, func(s struct {
			ID string `json:"session_id"`
		}) bool {
			return s.ID == session
		}) {
			return nil, nil
		}
	}
	return r.Blocks, err
}
func present(ctx context.Context, session, id string) (bool, error) {
	bs, err := blocks(ctx, session)
	return slices.ContainsFunc(bs, func(b block) bool { return b.ID == id }), err
}

type process struct {
	LastExit *struct {
		Code int `json:"exit_code"`
	} `json:"last_exit"`
	Child *struct{ PID int }
}

func inspect(ctx context.Context, session, id string) (process, error) {
	var p process
	err := query(ctx, &p, "block", "call", "-s", session, "-b", id, "process")
	return p, err
}
func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
func tail(text string, n int) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if n > 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
func spawn(ctx context.Context, r contract.SpawnReq) (contract.SpawnResp, error) {
	var resp contract.SpawnResp
	if r.Env["JAX_KEY"] == "" || len(r.Argv) == 0 {
		return resp, fmt.Errorf("spawn requires JAX_KEY and argv")
	}
	var sessions struct {
		Sessions []struct {
			ID    string `json:"session_id"`
			Label string
		}
	}
	if err := query(ctx, &sessions, "session", "ls", "--json"); err != nil {
		return resp, err
	}
	session := ""
	for _, s := range sessions.Sessions {
		if s.Label == "jax-"+r.Env["JAX_KEY"] {
			session = s.ID
			break
		}
	}
	if session == "" {
		var made struct {
			ID      string `json:"session_id"`
			Windows []struct {
				Blocks []string `json:"block_ids"`
			} `json:"initial_windows"`
		}
		if err := query(ctx, &made, "new", "jax-"+r.Env["JAX_KEY"], "--json"); err != nil {
			return resp, err
		}
		session = made.ID
		if session == "" {
			return resp, fmt.Errorf("rex new returned no session")
		}
		for _, w := range made.Windows {
			for _, id := range w.Blocks {
				if _, err := rex(ctx, "block", "close", "-s", session, id); err != nil {
					return resp, err
				}
			}
		}
	}
	bs, err := blocks(ctx, session)
	if err != nil {
		return resp, err
	}
	for _, b := range bs {
		if b.Label == r.Name {
			p, err := inspect(ctx, session, b.ID)
			if err != nil {
				return resp, err
			}
			if p.LastExit == nil {
				return contract.SpawnResp{Handle: session + "/" + b.ID}, nil
			}
		}
	}
	args := []string{"run", "-s", session, "--label", r.Name, "-c", r.Cwd, "--focus=false", "--json", "--shell=none"}
	if r.Headless {
		args = append(args, "--keep-open")
	}
	args = append(args, "--", "env", "--")
	var names []string
	for k := range r.Env {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, k := range names {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return resp, fmt.Errorf("invalid env key")
		}
		args = append(args, k+"="+r.Env[k])
	}
	args = append(args, r.Argv...)
	var made struct {
		IDs []string `json:"block_ids"`
	}
	if err := query(ctx, &made, args...); err != nil {
		return resp, err
	}
	if len(made.IDs) == 0 {
		return resp, fmt.Errorf("rex run returned no block")
	}
	id := made.IDs[0]
	resp.Handle = session + "/" + id
	if r.Headless {
		return resp, nil
	}
	prompt := "echo>"
	switch filepath.Base(r.Argv[0]) {
	case "claude":
		prompt = "❯"
	case "codex":
		prompt = "›"
	}
	screen := ""
	for {
		out, err := rex(ctx, "capture", "-s", session, "-b", id, "--trim")
		if err != nil {
			return resp, fmt.Errorf("prompt: %w\n%s", err, tail(screen, 20))
		}
		screen = out
		for _, line := range strings.Split(screen, "\n") {
			if strings.HasPrefix(line, prompt) {
				return resp, nil
			}
		}
		if err := pause(ctx, 500*time.Millisecond); err != nil {
			return resp, fmt.Errorf("prompt: %w\n%s", err, tail(screen, 20))
		}
	}
}
func status(ctx context.Context, s, b string) (contract.StatusResp, error) {
	resp := contract.StatusResp{State: contract.StateUnsupported}
	live, err := present(ctx, s, b)
	if err != nil {
		return resp, err
	}
	if !live {
		resp.State = contract.StateExited
		return resp, nil
	}
	p, err := inspect(ctx, s, b)
	if err != nil {
		return resp, err
	}
	if p.LastExit != nil {
		resp.State = contract.StateExited
		return resp, nil
	}
	var reports struct {
		Records []struct {
			App          string
			EffectiveApp string `json:"effective_app"`
			State        string
			UpdatedAt    string `json:"updated_at"`
		}
	}
	if err := query(ctx, &reports, "block", "call", "-s", s, "-b", b, "program_status"); err != nil {
		return resp, err
	}
	for _, r := range reports.Records {
		if state, known := programStates[r.State]; (r.App == "claude-code" || r.EffectiveApp == "claude-code") && known {
			resp.State, resp.Since = state, r.UpdatedAt
			break
		}
	}
	return resp, nil
}
func stop(ctx context.Context, s, b string) error {
	live, err := present(ctx, s, b)
	if err != nil || !live {
		return err
	}
	p, err := inspect(ctx, s, b)
	if err != nil {
		return err
	}
	group := 0
	if p.Child != nil && p.Child.PID > 1 {
		group, _ = syscall.Getpgid(p.Child.PID)
		if group == syscall.Getpgrp() {
			return fmt.Errorf("refusing to stop own process group")
		}
	}
	rex(ctx, "send-key", "-s", s, "-b", b, "ctrl+c")
	if err := pause(ctx, time.Second); err != nil {
		return err
	}
	rex(ctx, "send-key", "-s", s, "-b", b, "ctrl+c")
	_, closeErr := rex(ctx, "block", "close", "-s", s, b)
	if group > 1 && syscall.Kill(-group, 0) == nil {
		if err := syscall.Kill(-group, syscall.SIGTERM); err != nil && err != syscall.ESRCH {
			return err
		}
		deadline := time.Now().Add(5 * time.Second)
		for syscall.Kill(-group, 0) == nil && time.Now().Before(deadline) {
			if err := pause(ctx, 20*time.Millisecond); err != nil {
				return err
			}
		}
		if syscall.Kill(-group, 0) == nil {
			if err := syscall.Kill(-group, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
				return err
			}
		}
	}
	for group > 1 && syscall.Kill(-group, 0) == nil {
		if err := pause(ctx, 20*time.Millisecond); err != nil {
			return err
		}
	}
	for {
		live, err = present(ctx, s, b)
		if err != nil {
			return err
		}
		if !live {
			return nil
		}
		if closeErr != nil {
			return closeErr
		}
		if err := pause(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}
}
func run(ctx context.Context, op string, input io.Reader) (any, error) {
	var r struct {
		contract.SpawnReq
		Handle   string
		Text     string
		Lines    int
		TimeoutS int `json:"timeout_s"`
	}
	if err := json.NewDecoder(input).Decode(&r); err != nil {
		return nil, err
	}
	timeout := opTimeout
	if op == "wait" {
		if r.TimeoutS < 0 {
			return nil, fmt.Errorf("negative timeout")
		}
		timeout = time.Duration(r.TimeoutS)*time.Second + 5*time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if op == "capabilities" {
		return contract.CapabilitiesResp{Contract: 1, Ops: []string{"capabilities", "spawn", "doorbell", "capture", "stop", "wait", "status"}}, nil
	}
	if op == "spawn" {
		return spawn(ctx, r.SpawnReq)
	}
	s, b, ok := strings.Cut(r.Handle, "/")
	if !ok || s == "" || b == "" {
		return nil, fmt.Errorf("invalid handle")
	}
	switch op {
	case "status":
		return status(ctx, s, b)
	case "stop":
		return struct{}{}, stop(ctx, s, b)
	case "capture":
		if r.Lines < 0 {
			return nil, fmt.Errorf("negative lines")
		}
		out, err := rex(ctx, "capture", "-s", s, "-b", b, "--trim")
		return contract.CaptureResp{Text: tail(out, r.Lines)}, err
	case "doorbell":
		live, err := present(ctx, s, b)
		if err != nil {
			return nil, err
		}
		if !live {
			return nil, fmt.Errorf("block gone")
		}
		if _, err := rex(ctx, "send", "-s", s, "-b", b, r.Text); err != nil {
			return nil, err
		}
		_, err = rex(ctx, "send-key", "-s", s, "-b", b, "enter")
		return struct{}{}, err
	case "wait":
		out, err := rex(ctx, "wait", "-s", s, b, "--for", fmt.Sprintf("%ds", r.TimeoutS), "--json")
		var exit struct {
			Code *int `json:"exit_code"`
		}
		if json.Unmarshal([]byte(out), &exit) == nil && exit.Code != nil {
			return contract.WaitResp{Exited: true, Code: *exit.Code}, nil
		}
		if err != nil && strings.Contains(err.Error(), "wait timed out after ") {
			return contract.WaitResp{}, nil
		}
		if err == nil {
			err = fmt.Errorf("wait returned no child exit")
		}
		return nil, err
	}
	return nil, fmt.Errorf("unknown op %s", op)
}
