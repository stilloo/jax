package forge

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckRejectsUnsafeRepoBeforeCommands(t *testing.T) {
	dir := t.TempDir()
	record := filepath.Join(dir, "commands")
	for _, name := range []string{"git", "gh"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nprintf called > \"$JAX_TEST_CHECK_CALLS\"\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("JAX_TEST_CHECK_CALLS", record)
	var out bytes.Buffer
	err := Check(context.Background(), "github", "owner/production", nil, &out)
	if err == nil || !strings.Contains(err.Error(), "jax-forge-check") {
		t.Fatalf("%v %s", err, &out)
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatal("unsafe check executed a command")
	}
}
