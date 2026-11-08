package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestRexPathFallbacks(t *testing.T) {
	for _, mode := range []string{"PATH", "REX_BIN", "standard install"} {
		t.Run(mode, func(t *testing.T) {
			plan := stub(t, reply{[]string{"capture", "-s", "s", "-b", "b", "--trim"}, "screen", 0})
			stubPath := filepath.Join(filepath.Dir(plan), "rex")
			t.Setenv("REX_BIN", "/unavailable/rex")
			want := stubPath
			if mode != "PATH" {
				t.Setenv("PATH", "")
			}
			if mode == "REX_BIN" {
				t.Setenv("REX_BIN", stubPath)
			}
			if mode == "standard install" {
				t.Setenv("REX_BIN", "")
				want = filepath.Join(os.Getenv("HOME"), "Library/Application Support/com.superlogical.rex/RexServer/Versions/Current/Rex Server.app/Contents/MacOS/rex")
				if err := os.MkdirAll(filepath.Dir(want), 0700); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(stubPath)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(want, data, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if got := rexPath(); got != want {
				t.Fatalf("rex path=%q want %q", got, want)
			}
			if out, err := rex(context.Background(), "capture", "-s", "s", "-b", "b", "--trim"); err != nil || out != "screen" {
				t.Fatalf("capture=%q %v", out, err)
			}
			finished(t, plan)
		})
	}
}
