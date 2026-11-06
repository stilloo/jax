package gh

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

type Check struct{ State, Status, Conclusion string }
type PR struct {
	HeadRefOID                                         string `json:"headRefOid"`
	State, MergedAt, Body, Mergeable, MergeStateStatus string
	StatusCheckRollup                                  []Check
}

func call(ctx context.Context, gitDir string, resp any, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Dir = filepath.Dir(gitDir)
	cmd.Env = append(os.Environ(), "GIT_DIR="+gitDir)
	cmd.WaitDelay = time.Second
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("gh %s: %w: %s", args[0], err, stderr.String())
	}
	if resp != nil {
		return json.Unmarshal(out.Bytes(), resp)
	}
	return nil
}
func View(ctx context.Context, gitDir string, pr int) (PR, error) {
	var p PR
	err := call(ctx, gitDir, &p, "pr", "view", strconv.Itoa(pr), "--json", "headRefOid,state,mergedAt,body,statusCheckRollup,mergeable,mergeStateStatus")
	return p, err
}
func Edit(ctx context.Context, gitDir string, pr int, body string) error {
	return call(ctx, gitDir, nil, "pr", "edit", strconv.Itoa(pr), "--body", body)
}
func Status(ctx context.Context, gitDir, sha, state, description string) error {
	return call(ctx, gitDir, nil, "api", "-X", "POST", "repos/{owner}/{repo}/statuses/"+sha, "-f", "state="+state, "-f", "context=jax/ready", "-f", "description="+description)
}
