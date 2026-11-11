// Package backend calls executable JSON backends.
package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/stilloo/jax/contract"
)

func Call(ctx context.Context, binary, op string, timeout time.Duration, env map[string]string, req, resp any) error {
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, op)
	cmd.Env = os.Environ()
	for key, value := range env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.Stdin = bytes.NewReader(append(data, '\n'))
	cmd.WaitDelay = time.Second
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	err = cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		var failure contract.ErrorResp
		if json.Unmarshal(out.Bytes(), &failure) == nil && failure.Error.Code != "" {
			return fmt.Errorf("%s: %s", failure.Error.Code, failure.Error.Message)
		}
		return fmt.Errorf("backend %s %s: %w: %s", binary, op, err, stderr.String())
	}
	if resp == nil {
		resp = new(json.RawMessage)
	}
	return json.Unmarshal(out.Bytes(), resp)
}

// Resolve prefers a backend installed next to the running jax executable,
// so a pass started from a shell without jax's bin directory on PATH can
// still spawn; otherwise exec searches PATH for name.
func Resolve(name string) string {
	executable, err := os.Executable()
	if err != nil {
		return name
	}
	if resolved, err := filepath.EvalSymlinks(executable); err == nil {
		executable = resolved
	}
	return resolveIn(filepath.Dir(executable), name)
}

func resolveIn(dir, name string) string {
	path := filepath.Join(dir, name)
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
		return path
	}
	return name
}
