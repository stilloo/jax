package gh

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCalls(t *testing.T) {
	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	t.Setenv("GH_REPO", "owner/repo")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("JAX_TEST_GH_LOG", filepath.Join(dir, "calls"))
	script := `#!/bin/sh
printf '%s\n' "$PWD|$GIT_DIR|$GH_REPO|$*" >> "$JAX_TEST_GH_LOG"
if [ "$JAX_TEST_GH_FAIL" = 1 ]; then printf failure >&2; exit 1; fi
if [ "$JAX_TEST_GH_SLEEP" = 1 ]; then exec sleep 3; fi
if [ "$JAX_TEST_GH_BAD_JSON" = 1 ]; then printf nope; exit 0; fi
printf '{"headRefOid":"head","state":"MERGED","mergedAt":"now","body":"body","statusCheckRollup":[{"conclusion":"SUCCESS"}],"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN"}'
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	pr, err := View(context.Background(), gitDir, 17)
	if err != nil || pr.HeadRefOID != "head" || pr.State != "MERGED" || pr.Body != "body" || len(pr.StatusCheckRollup) != 1 {
		t.Fatalf("view=%+v %v", pr, err)
	}
	if err := Edit(context.Background(), gitDir, 17, "new body"); err != nil {
		t.Fatal(err)
	}
	if err := Status(context.Background(), gitDir, "head", "success", "ready"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{gitDir + "|owner/repo|pr view 17 --json headRefOid,state,mergedAt,body,statusCheckRollup,mergeable,mergeStateStatus", "pr edit 17 --body new body", "api -X POST repos/{owner}/{repo}/statuses/head -f state=success -f context=jax/ready -f description=ready"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("calls missing %q: %s", want, data)
		}
	}
	t.Setenv("JAX_TEST_GH_BAD_JSON", "1")
	if _, err := View(context.Background(), gitDir, 17); err == nil {
		t.Fatal("malformed JSON accepted")
	}
	t.Setenv("JAX_TEST_GH_BAD_JSON", "0")
	t.Setenv("JAX_TEST_GH_FAIL", "1")
	if _, err := View(context.Background(), gitDir, 17); err == nil {
		t.Fatal("gh failure accepted")
	}
	t.Setenv("JAX_TEST_GH_FAIL", "0")
	t.Setenv("JAX_TEST_GH_SLEEP", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := View(ctx, gitDir, 17); err == nil {
		t.Fatal("timeout accepted")
	}
}
