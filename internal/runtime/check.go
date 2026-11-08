package runtime

import (
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/stilloo/jax/contract"
)

func Check(ctx context.Context, name, binary string, out io.Writer) error {
	dir, err := os.MkdirTemp("", "jax-runtime-check-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	req := contract.SpawnReq{Name: fmt.Sprintf("jax-check-%d", time.Now().UnixNano()), Cwd: dir, Argv: []string{binary, "__echo-agent"}, Env: map[string]string{"JAX_KEY": "check"}}
	var handles []string
	defer func() {
		for _, handle := range handles {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			Call(cleanup, name, "stop", contract.StopReq{Handle: handle}, nil)
			cancel()
		}
	}()
	spawn := func(r contract.SpawnReq) (string, error) {
		var resp contract.SpawnResp
		err := Call(ctx, name, "spawn", r, &resp)
		if err == nil && resp.Handle == "" {
			err = fmt.Errorf("empty handle")
		}
		if err == nil {
			handles = append(handles, resp.Handle)
		}
		return resp.Handle, err
	}
	capture := func(handle string) (string, error) {
		var resp contract.CaptureResp
		err := Call(ctx, name, "capture", contract.CaptureReq{Handle: handle, Lines: 200}, &resp)
		return resp.Text, err
	}
	doorbell := func(handle, text string) error {
		return Call(ctx, name, "doorbell", contract.DoorbellReq{Handle: handle, Text: text}, nil)
	}
	poll := func(handle, needle string, timeout time.Duration) (string, error) {
		deadline := time.Now().Add(timeout)
		for {
			text, err := capture(handle)
			if err != nil {
				return text, err
			}
			if strings.Contains(text, needle) {
				return text, nil
			}
			if !time.Now().Before(deadline) {
				return text, fmt.Errorf("capture missing %q", needle)
			}
			select {
			case <-ctx.Done():
				return text, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	step := func(label string, fn func() error) error {
		if err := fn(); err != nil {
			fmt.Fprintf(out, "FAIL %s: %v\n", label, err)
			return err
		}
		fmt.Fprintln(out, "PASS", label)
		return nil
	}
	var handle, screen string
	if err := step("prompt", func() error {
		var err error
		handle, err = spawn(req)
		if err != nil {
			return err
		}
		screen, err = poll(handle, "echo>", 30*time.Second)
		return err
	}); err != nil {
		return err
	}
	if err := step("doorbell", func() error {
		if err := doorbell(handle, "hello"); err != nil {
			return err
		}
		_, err := poll(handle, "echo: hello", 5*time.Second)
		return err
	}); err != nil {
		return err
	}
	if err := step("idempotent spawn", func() error {
		other, err := spawn(req)
		if err == nil && other != handle {
			err = fmt.Errorf("different handle")
		}
		return err
	}); err != nil {
		return err
	}
	if err := step("status", func() error {
		var resp contract.StatusResp
		err := Call(ctx, name, "status", contract.StatusReq{Handle: handle}, &resp)
		if err == nil && (resp.State == "" || resp.State == contract.StateExited) {
			err = fmt.Errorf("agent not live: %s", resp.State)
		}
		return err
	}); err != nil {
		return err
	}
	if err := step("busy doorbell", func() error {
		if err := doorbell(handle, "sleep 3"); err != nil {
			return err
		}
		if _, err := poll(handle, "busy", 5*time.Second); err != nil {
			return err
		}
		if err := doorbell(handle, "after-busy"); err != nil {
			return err
		}
		text, err := poll(handle, "echo: after-busy", 10*time.Second)
		if err == nil && (!strings.Contains(text, "awake") || strings.Index(text, "awake") > strings.Index(text, "echo: after-busy")) {
			err = fmt.Errorf("doorbell was not held until awake")
		}
		return err
	}); err != nil {
		return err
	}
	if err := step("stop and children", func() error {
		if err := Call(ctx, name, "stop", contract.StopReq{Handle: handle}, nil); err != nil {
			return err
		}
		matches := regexp.MustCompile(`(?m)^(agent|child): ([0-9]+)`).FindAllStringSubmatch(screen, -1)
		if len(matches) != 2 {
			return fmt.Errorf("missing agent or child pid")
		}
		for _, m := range matches {
			pid, _ := strconv.Atoi(m[2])
			if pid <= 1 || syscall.Kill(pid, 0) == nil {
				return fmt.Errorf("%s pid %d still alive", m[1], pid)
			}
		}
		var resp contract.StatusResp
		if err := Call(ctx, name, "status", contract.StatusReq{Handle: handle}, &resp); err != nil {
			return err
		}
		if resp.State != contract.StateExited {
			return fmt.Errorf("stopped status %s", resp.State)
		}
		return nil
	}); err != nil {
		return err
	}
	req.Headless = true
	req.Name += "-headless"
	req.Argv = append(req.Argv, "--headless", "--exit", "3")
	if err := step("headless exit", func() error {
		h, err := spawn(req)
		if err != nil {
			return err
		}
		var resp contract.WaitResp
		err = Call(ctx, name, "wait", contract.WaitReq{Handle: h, TimeoutS: 5}, &resp)
		if err == nil && (!resp.Exited || resp.Code != 3) {
			err = fmt.Errorf("wait=%+v", resp)
		}
		return err
	}); err != nil {
		return err
	}
	req.Name += "-long"
	req.Argv = []string{binary, "__echo-agent", "--headless", "--delay", "35", "--exit", "0"}
	return step("long wait", func() error {
		h, err := spawn(req)
		if err != nil {
			return err
		}
		var resp contract.WaitResp
		started := time.Now()
		err = Call(ctx, name, "wait", contract.WaitReq{Handle: h, TimeoutS: 40}, &resp)
		if err == nil && (!resp.Exited || resp.Code != 0 || time.Since(started) < 30*time.Second) {
			err = fmt.Errorf("long wait=%+v", resp)
		}
		return err
	})
}
