package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/stilloo/jax/contract"
)

var opTimeout = 30 * time.Second
var promptTimeout = 25 * time.Second
var termGrace = 5 * time.Second
var killGroup = syscall.Kill
var doorbellPause = pause
var doorbellNow = time.Now

// Rex state -> runtime state. Done and error leave the CLI at its input prompt;
// blocked includes questions, permission requests, and authentication prompts.
var programStates = map[string]string{
	"working":         contract.StateWorking,
	"idle":            contract.StateIdle,
	"done":            contract.StateIdle,
	"error":           contract.StateIdle,
	"blocked":         contract.StateBlocked,
	"waiting-on-user": contract.StateBlocked,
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
func rexPath() string {
	if path, err := exec.LookPath("rex"); err == nil {
		return path
	}
	if path := os.Getenv("REX_BIN"); path != "" {
		return path
	}
	return filepath.Join(os.Getenv("HOME"), "Library/Application Support/com.superlogical.rex/RexServer/Versions/Current/Rex Server.app/Contents/MacOS/rex")
}
func rex(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, rexPath(), append([]string{"--timeout", "10s"}, args...)...)
	var out, stderr strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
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

type session struct {
	ID      string `json:"session_id"`
	Label   string
	Windows []struct {
		Blocks []string `json:"block_ids"`
	} `json:"initial_windows"`
}

func sessions(ctx context.Context) ([]session, error) {
	var r struct{ Sessions []session }
	err := query(ctx, &r, "session", "ls", "--json")
	return r.Sessions, err
}

type block struct {
	ID    string `json:"block_id"`
	Label string `json:"label"`
}

func blocks(ctx context.Context, id string) ([]block, error) {
	var r struct{ Blocks []block }
	err := query(ctx, &r, "block", "list", "-s", id, "--json")
	if err != nil {
		known, e := sessions(ctx)
		if e == nil && !slices.ContainsFunc(known, func(s session) bool { return s.ID == id }) {
			return nil, nil
		}
	}
	return r.Blocks, err
}
func hasBlock(bs []block, id string) bool {
	return slices.ContainsFunc(bs, func(b block) bool { return b.ID == id })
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
	known, err := sessions(ctx)
	if err != nil {
		return resp, err
	}
	sid := ""
	for _, s := range known {
		if s.Label == "jax-"+r.Env["JAX_KEY"] {
			sid = s.ID
			break
		}
	}
	if sid == "" {
		var made session
		if err := query(ctx, &made, "new", "jax-"+r.Env["JAX_KEY"], "--json"); err != nil {
			return resp, err
		}
		sid = made.ID
		if sid == "" {
			return resp, fmt.Errorf("rex new returned no session")
		}
		for _, w := range made.Windows {
			for _, id := range w.Blocks {
				if _, err := rex(ctx, "block", "close", "-s", sid, id); err != nil {
					return resp, err
				}
			}
		}
	}
	bs, err := blocks(ctx, sid)
	if err != nil {
		return resp, err
	}
	id := ""
	for _, b := range bs {
		if b.Label == r.Name {
			p, err := inspect(ctx, sid, b.ID)
			if err != nil {
				return resp, err
			}
			if p.LastExit == nil {
				id = b.ID
				break
			}
		}
	}
	if id == "" {
		args := []string{"run", "-s", sid, "--label", r.Name, "-c", r.Cwd, "--focus=false", "--json", "--shell=none"}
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
		id = made.IDs[0]
	}
	resp.Handle = sid + "/" + id
	if r.Headless {
		return resp, nil
	}
	return resp, awaitPrompt(ctx, sid, id, r.Argv[0])
}
func awaitPrompt(ctx context.Context, sid, id, cli string) error {
	ctx, cancel := context.WithTimeout(ctx, promptTimeout)
	defer cancel()
	prompt := "echo>"
	switch filepath.Base(cli) {
	case "claude":
		prompt = "❯"
	case "codex":
		prompt = "›"
	}
	screen := ""
	for {
		out, err := rex(ctx, "capture", "-s", sid, "-b", id, "--trim")
		if err != nil {
			return fmt.Errorf("prompt: %w\n%s", err, tail(screen, 20))
		}
		screen = out
		for _, line := range strings.Split(screen, "\n") {
			if strings.HasPrefix(line, prompt) {
				return nil
			}
		}
		if err := pause(ctx, 500*time.Millisecond); err != nil {
			return fmt.Errorf("prompt: %w\n%s", err, tail(screen, 20))
		}
	}
}

var composerOption = regexp.MustCompile(`^[ \t]*[0-9]+\.`)
var composerSpinner = regexp.MustCompile(`(?m)^[✢✳✶✻✽✴*·].*(· thought for|tokens)`)

func composerState(screen, text string) string {
	lines := strings.Split(screen, "\n")
	for i, line := range lines {
		if text != "" && strings.HasPrefix(line, "❯") && strings.TrimSpace(strings.TrimPrefix(line, "❯")) == text {
			for _, hint := range lines[i+1 : min(i+3, len(lines))] {
				if strings.Contains(hint, "ctrl+enter to send now") {
					return "submitted"
				}
			}
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		marker := ""
		for _, candidate := range []string{"❯", "›", "echo>"} {
			if strings.HasPrefix(lines[i], candidate) {
				marker = candidate
				break
			}
		}
		if marker == "" {
			continue
		}
		body := strings.TrimSpace(strings.TrimPrefix(lines[i], marker))
		if composerOption.MatchString(body) || strings.ContainsAny(lines[i], "│┃║┌┐└┘╭╮╰╯") {
			return "unknown"
		}
		if marker == "❯" && body == "Press up to edit queued messages" {
			return "submitted"
		}
		pending := "pending"
		if ((marker == "❯" || marker == "›") && strings.Contains(screen, "esc to interrupt")) || (marker == "❯" && composerSpinner.MatchString(screen)) {
			pending = "queued"
		}
		for j, line := range lines[i:] {
			if j == 0 {
				line = body
			}
			if strings.HasPrefix(strings.TrimSpace(line), "[Pasted") {
				return pending
			}
		}
		if marker == "›" && body == "Ask Codex to do anything" {
			return "submitted"
		}
		wanted := strings.Join(strings.Fields(text), "")
		if wanted != "" && strings.Contains(strings.Join(strings.Fields(strings.Join(lines[i:], "")), ""), wanted) {
			return pending
		}
		if body == "" {
			return "submitted"
		}
		return "unknown"
	}
	return "unknown"
}
func doorbell(ctx context.Context, s, b, text string) error {
	screen, err := rex(ctx, "capture", "-s", s, "-b", b, "--trim")
	if err != nil {
		return err
	}
	if composerState(screen, text) == "queued" {
		return nil
	}
	if composerState(screen, text) != "pending" {
		if _, err := rex(ctx, "send", "-s", s, "-b", b, text); err != nil {
			return err
		}
		if err := doorbellPause(ctx, 1500*time.Millisecond); err != nil {
			return err
		}
	}
	for attempt, budget := range []time.Duration{5 * time.Second, 3 * time.Second} {
		if attempt == 0 || composerState(screen, text) == "pending" {
			if _, err := rex(ctx, "send-key", "-s", s, "-b", b, "enter"); err != nil {
				return err
			}
		}
		deadline := doorbellNow().Add(budget)
		for {
			out, err := rex(ctx, "capture", "-s", s, "-b", b, "--trim")
			if err != nil {
				return err
			}
			screen = out
			if state := composerState(screen, text); state == "submitted" || state == "queued" {
				return nil
			}
			if !doorbellNow().Before(deadline) {
				break
			}
			if err := doorbellPause(ctx, 500*time.Millisecond); err != nil {
				return err
			}
		}
	}
	return fmt.Errorf("doorbell submission unconfirmed\n%s", tail(screen, 10))
}
func status(ctx context.Context, s, b string) (contract.StatusResp, error) {
	resp := contract.StatusResp{State: contract.StateUnsupported}
	bs, err := blocks(ctx, s)
	if err != nil {
		return resp, err
	}
	if !hasBlock(bs, b) {
		resp.State = contract.StateExited
		return resp, nil
	}
	p, err := inspect(ctx, s, b)
	if err != nil {
		return resp, err
	}
	if p.LastExit != nil {
		resp.State = contract.StateExited
		_, err := rex(ctx, "block", "close", "-s", s, b)
		return resp, err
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
func waitGone(ctx context.Context, group int, deadline time.Time) error {
	for group > 1 && killGroup(-group, 0) == nil {
		if !time.Now().Before(deadline) {
			return context.DeadlineExceeded
		}
		if err := pause(ctx, 20*time.Millisecond); err != nil {
			return err
		}
	}
	return nil
}
func removeEmpty(ctx context.Context, s string, bs []block) error {
	if len(bs) > 0 {
		return nil
	}
	known, err := sessions(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(known, func(item session) bool { return item.ID == s }) {
		_, err = rex(ctx, "kill", s)
	}
	return err
}
func stop(ctx context.Context, s, b string) error {
	bs, err := blocks(ctx, s)
	if err != nil {
		return err
	}
	if !hasBlock(bs, b) {
		return removeEmpty(ctx, s, bs)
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
	if group > 1 && killGroup(-group, 0) == nil {
		if err := killGroup(-group, syscall.SIGTERM); err != nil && err != syscall.ESRCH {
			return err
		}
		if err := waitGone(ctx, group, time.Now().Add(termGrace)); err != nil {
			if err != context.DeadlineExceeded {
				return err
			}
			if err := killGroup(-group, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
				return err
			}
		}
		deadline, _ := ctx.Deadline()
		if err := waitGone(ctx, group, deadline); err != nil {
			return err
		}
	}
	for {
		bs, err = blocks(ctx, s)
		if err != nil {
			return err
		}
		if !hasBlock(bs, b) {
			return removeEmpty(ctx, s, bs)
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
		return struct{}{}, doorbell(ctx, s, b, r.Text)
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
