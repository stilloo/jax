package backend

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolvePrefersSiblingOfExecutable(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if executable, err = filepath.EvalSymlinks(executable); err != nil {
		t.Fatal(err)
	}
	name := "jax-runtime-resolve-test"
	sibling := filepath.Join(filepath.Dir(executable), name)
	if got := Resolve(name); got != name {
		t.Fatalf("Resolve without sibling = %q, want bare name", got)
	}
	if err := os.WriteFile(sibling, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(sibling) })
	if got := Resolve(name); got != sibling {
		t.Fatalf("Resolve with sibling = %q, want %q", got, sibling)
	}
}

func TestResolveIgnoresDirectoryNamedLikeBackend(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "jax-forge-git"), 0700); err != nil {
		t.Fatal(err)
	}
	if got := resolveIn(dir, "jax-forge-git"); got != "jax-forge-git" {
		t.Fatalf("resolveIn = %q, want bare name", got)
	}
}
