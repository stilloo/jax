package core

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

func gitOutput(ctx context.Context, dir, input string, env []string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.WaitDelay = time.Second
	cmd.Env = env
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func repoGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return gitOutput(ctx, "", "", nil, append([]string{"--git-dir=" + dir}, args...)...)
}
