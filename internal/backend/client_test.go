package backend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCall(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "backend")
	script := `#!/bin/sh
case "$1" in
 ok) IFS= read -r request; printf '%s' "$request" > "$JAX_TEST_REQUEST"; printf '{"value":"%s"}' "$JAX_TEST_VALUE";;
 fail) printf '{"error":{"code":"not_found","message":"missing"}}'; exit 1;;
 bad) printf 'not JSON';;
 wait) exec /bin/sleep 30;;
esac
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JAX_TEST_VALUE", "inherited")
	request := filepath.Join(dir, "request")
	var response struct{ Value string }
	if err := Call(context.Background(), binary, "ok", 5*time.Second, map[string]string{"JAX_TEST_VALUE": "override", "JAX_TEST_REQUEST": request}, map[string]string{"name": "worker"}, &response); err != nil || response.Value != "override" {
		t.Fatalf("call=%+v %v", response, err)
	}
	if data, err := os.ReadFile(request); err != nil || string(data) != `{"name":"worker"}` {
		t.Fatalf("request=%q %v", data, err)
	}
	if err := Call(context.Background(), binary, "fail", time.Second, nil, struct{}{}, nil); err == nil || !strings.Contains(err.Error(), "not_found: missing") {
		t.Fatalf("error=%v", err)
	}
	if err := Call(context.Background(), binary, "bad", time.Second, nil, struct{}{}, nil); err == nil {
		t.Fatal("accepted malformed JSON")
	}
	if err := Call(context.Background(), binary, "wait", 30*time.Millisecond, nil, struct{}{}, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout=%v", err)
	}
}
