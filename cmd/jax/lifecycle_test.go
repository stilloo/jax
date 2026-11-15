package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stilloo/jax/roles"
)

func TestLifecycleCommandsCLI(t *testing.T) {
	f, _ := liveCLIFixture(t)
	db := f.database(t)
	for _, cmd := range []string{"up", "down", "stop", "start"} {
		args := []string{cmd}
		if cmd == "stop" || cmd == "start" {
			args = append(args, "worker-1")
		}
		f.run(t, "worker-1", 3, args...)
	}
	f.run(t, "", 0, "stop", "worker-1")
	if got := cliValue(t, db, "SELECT desired||'/'||COALESCE(handle,'NULL') FROM agent WHERE name='worker-1'"); got != "stopped/NULL" {
		t.Fatal(got)
	}
	f.run(t, "", 0, "start", "worker-1")
	if got := cliValue(t, db, "SELECT desired||'/'||COALESCE(handle,'NULL') FROM agent WHERE name='worker-1'"); got != "running/NULL" {
		t.Fatal(got)
	}
	f.run(t, "timer", 0, "pass")
	if got := cliValue(t, db, "SELECT spawn_gen FROM agent WHERE name='worker-1' AND handle IS NOT NULL"); got != "1" {
		t.Fatal(got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='violation' AND command IN ('stop','start')"); got != "2" {
		t.Fatal(got)
	}
	f.run(t, "", 0, "up")
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='violation' AND command='up'"); got != "0" {
		t.Fatal(got)
	}
	f.run(t, "", 0, "up")
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='violation' AND command='up'"); got != "1" {
		t.Fatal(got)
	}
	f.run(t, "", 0, "down")
	if got := cliValue(t, db, "SELECT count(*) FROM agent WHERE handle IS NOT NULL OR desired<>'stopped'"); got != "0" {
		t.Fatal(got)
	}
}

func TestUpDownCommandsWaitForPassLock(t *testing.T) {
	f, _ := liveCLIFixture(t)
	db := f.database(t)
	paths, err := filepath.Glob(filepath.Join(f.home, "stores", "*", "jax.db"))
	if err != nil || len(paths) != 1 {
		t.Fatal(err)
	}
	for _, command := range []string{"up", "down"} {
		file, err := os.OpenFile(filepath.Join(filepath.Dir(paths[0]), "pass.lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		cmd := exec.CommandContext(ctx, f.binary, command)
		cmd.Dir = f.repo
		cmd.Env = f.env
		done := make(chan error, 1)
		go func() {
			data, err := cmd.CombinedOutput()
			if err != nil {
				err = fmt.Errorf("%w: %s", err, data)
			}
			done <- err
		}()
		select {
		case err := <-done:
			file.Close()
			cancel()
			t.Fatalf("%s bypassed pass lock: %v", command, err)
		case <-time.After(150 * time.Millisecond):
		}
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN); err != nil {
			t.Fatal(err)
		}
		file.Close()
		err = <-done
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := cliValue(t, db, "SELECT count(*) FROM agent WHERE desired='running' OR handle IS NOT NULL"); got != "0" {
		t.Fatal(got)
	}
}

func TestUpReviewRoleWarningsCLI(t *testing.T) {
	for _, role := range []string{"architect", "dispatcher"} {
		t.Run(role, func(t *testing.T) {
			f, _ := liveCLIFixture(t)
			db := f.database(t)
			paths, err := filepath.Glob(filepath.Join(f.home, "stores", "*", "jax.db"))
			if err != nil || len(paths) != 1 {
				t.Fatalf("stores=%v: %v", paths, err)
			}
			dir := filepath.Join(filepath.Dir(paths[0]), "roles")
			if err := os.MkdirAll(filepath.Join(dir, ".shipped"), 0700); err != nil {
				t.Fatal(err)
			}
			shipped, err := roles.Files.ReadFile(role + ".md")
			if err != nil {
				t.Fatal(err)
			}
			write := func(path string, data []byte) {
				t.Helper()
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			custom := filepath.Join(f.home, "custom.md")
			write(custom, shipped)
			for _, mode := range []string{"resident", "subprocess"} {
				for _, source := range []string{"shipped", "edited", "role_file", "older shipped"} {
					t.Run(mode+"/"+source, func(t *testing.T) {
						copy, record := shipped, shipped
						if source == "edited" {
							copy = []byte("custom judge instructions")
						}
						if source == "older shipped" {
							copy, record = []byte("older shipped instructions"), []byte("older shipped instructions")
						}
						write(filepath.Join(dir, role+".md"), copy)
						write(filepath.Join(dir, ".shipped", role+".md"), record)
						// Other roles' edits never trigger this warning.
						write(filepath.Join(dir, "worker.md"), []byte("custom worker"))
						write(filepath.Join(dir, "reviewer.md"), []byte("custom reviewer"))
						config := "reviews='" + mode + "'\nruntime='fake'\ntest_clock=true\n[[agent]]\nname='worker-1'\nrole='worker'\n[[agent]]\nname='worker-2'\nrole='worker'\n"
						for _, name := range []string{"architect", "dispatcher"} {
							config += "[[agent]]\nname='" + name + "'\nrole='" + name + "'\n"
							if name == role && source == "role_file" {
								config += "role_file='" + custom + "'\n"
							}
						}
						config += "[[agent]]\nname='claude-r'\nrole='reviewer'\nfamily='claude'\n[[agent]]\nname='openai-r'\nrole='reviewer'\nfamily='openai'\n"
						write(filepath.Join(f.home, "config.toml"), []byte(config))
						previous := "resident"
						if mode == "resident" {
							previous = "subprocess"
						}
						if _, err := db.Exec("INSERT INTO kv(key,value) VALUES('review_mode',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", previous); err != nil {
							t.Fatal(err)
						}
						out := f.run(t, "", 0, "up")
						want := mode == "resident" && (source == "edited" || source == "role_file")
						warning := role + " role text is edited; check it uses review requests"
						if got := strings.Count(out, warning); got != map[bool]int{true: 1, false: 0}[want] {
							t.Fatalf("warning count=%d want warning=%t: %s", got, want, out)
						}
						if strings.Count(out, "role text is edited;") != strings.Count(out, warning) {
							t.Fatalf("unexpected role warning: %s", out)
						}
						if got := cliValue(t, db, "SELECT value FROM kv WHERE key='review_mode'"); got != mode {
							t.Fatalf("applied mode=%s want %s", got, mode)
						}
					})
				}
			}
		})
	}
}
