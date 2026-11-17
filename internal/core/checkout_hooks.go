package core

import (
	"context"
	"strings"
)

func trackedHookFile(ctx context.Context, checkout string) (bool, error) {
	out, err := gitOutput(ctx, checkout, "", nil, "ls-files", "--", ".codex/hooks.json")
	return strings.TrimSpace(string(out)) != "", err
}

func restoreManagedHooks(ctx context.Context, checkout string) error {
	out, err := gitOutput(ctx, checkout, "", nil, "ls-files", "-v", "--", ".codex/hooks.json")
	if err != nil || !strings.HasPrefix(string(out), "S ") {
		return err
	}
	if _, err := gitOutput(ctx, checkout, "", nil, "update-index", "--no-skip-worktree", "--", ".codex/hooks.json"); err != nil {
		return err
	}
	_, err = gitOutput(ctx, checkout, "", nil, "restore", "--worktree", "--", ".codex/hooks.json")
	return err
}
