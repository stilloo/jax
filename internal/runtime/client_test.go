package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stilloo/jax/contract"
)

func TestCall(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jax-runtime-test")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := `#!/bin/sh
case "$1" in
 spawn) IFS= read -r request; printf '%s' "$request" > "$JAX_TEST_REQUEST"; printf '{"handle":"opaque"}';;
 fail) printf '{"error":{"code":"not_found","message":"unknown handle"}}'; exit 1;;
 bad) printf 'not JSON';;
 wait) exec /bin/sleep 30;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	reqPath := filepath.Join(t.TempDir(), "request")
	t.Setenv("JAX_TEST_REQUEST", reqPath)
	var response contract.SpawnResp
	if err := Call(context.Background(), "test", "spawn", contract.SpawnReq{Name: "worker-1", Cwd: "/repo", Argv: []string{"worker"}}, &response); err != nil {
		t.Fatal(err)
	}
	if response.Handle != "opaque" {
		t.Fatalf("response=%+v", response)
	}
	data, err := os.ReadFile(reqPath)
	if err != nil || !strings.Contains(string(data), `"name":"worker-1"`) {
		t.Fatalf("request=%s, %v", data, err)
	}
	if err := Call(context.Background(), "test", "fail", contract.StopReq{Handle: "missing"}, nil); err == nil || !strings.Contains(err.Error(), "not_found") || !strings.Contains(err.Error(), "unknown handle") {
		t.Fatalf("backend error=%v", err)
	}
	if err := Call(context.Background(), "test", "bad", struct{}{}, &response); err == nil {
		t.Fatal("accepted malformed JSON")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := Call(ctx, "test", "wait", struct{}{}, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline error=%v", err)
	}
}
