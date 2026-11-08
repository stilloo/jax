package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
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
