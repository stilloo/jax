package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenHookConnectionPolicy(t *testing.T) {
	s, repo := fixture(t)
	home := filepath.Join(s.Home, "homes", s.Key, "worker")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	hook, err := OpenHook(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer hook.Close()
	for i := 0; i < 2; i++ {
		conn, err := hook.DB.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var timeout int
		if err := conn.QueryRowContext(context.Background(), "PRAGMA busy_timeout").Scan(&timeout); err != nil || timeout != 500 {
			t.Fatalf("busy timeout=%d %v", timeout, err)
		}
	}
	if got := scalar(t, s.DB, "PRAGMA busy_timeout"); got != "5000" {
		t.Fatal("ordinary store timeout changed: " + got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if opened, err := OpenHook(ctx, home); !errors.Is(err, context.Canceled) {
		if opened != nil {
			opened.Close()
		}
		t.Fatalf("open ignored context: %v", err)
	}
	if opened, err := OpenHook(context.Background(), repo); err == nil {
		opened.Close()
		t.Fatal("hook opened repo cwd")
	}
	missing := filepath.Join(s.Home, "homes", "missing-key", "worker")
	if err := os.MkdirAll(missing, 0700); err != nil {
		t.Fatal(err)
	}
	if opened, err := OpenHook(context.Background(), missing); err == nil {
		opened.Close()
		t.Fatal("hook created store")
	}
	if _, err := os.Stat(filepath.Join(s.Home, "stores", "missing-key")); !os.IsNotExist(err) {
		t.Fatal("missing hook store initialized")
	}
}
