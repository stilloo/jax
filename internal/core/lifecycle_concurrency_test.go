package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stilloo/jax/internal/store"
)

func pausedSpawn(t *testing.T, f Factory) (<-chan error, func()) {
	t.Helper()
	dir := t.TempDir()
	started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	t.Setenv("JAX_SPAWN_STARTED", started)
	t.Setenv("JAX_SPAWN_RELEASE", release)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { _, err := f.passAgents(ctx); done <- err }()
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("spawn ended early: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	return done, func() {
		t.Helper()
		if err := os.WriteFile(release, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
}
func TestInFlightSpawnAfterDownIsStopped(t *testing.T) {
	for _, timer := range []bool{false, true} {
		t.Run(map[bool]string{false: "worker", true: "timer"}[timer], func(t *testing.T) {
			f := liveRuntime(t, ticketFixture(t))
			if timer {
				runBookkeep(t, f, func(tx *store.Tx) error { _, err := tx.Exec("INSERT INTO agent(name) VALUES('timer')"); return err })
				f.Config.Agents = nil
			}
			done, release := pausedSpawn(t, f)
			control(t, f, Actor{"human", "human"}, "down", "", "")
			release()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			wantState(t, f, "0", "SELECT count(*) FROM agent WHERE handle IS NOT NULL OR desired<>'stopped'")
			wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='timer_handle'")
			if calls(t, "stop") != 1 {
				t.Fatal("unadopted session was left live")
			}
		})
	}
}
func TestConcurrentUpSerializesTimerSpawn(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run := func() error {
		unlock, err := f.LifecycleLock(ctx, "up")
		if err != nil {
			return err
		}
		defer unlock()
		req := store.Request{Actor: "human", Command: "up"}
		r, err := f.Store.Write(ctx, req, func(tx *store.Tx) (string, error) { return f.Control(tx, Actor{"human", "human"}, "up", "") })
		if err != nil {
			return err
		}
		warnings := f.AfterCommit(ctx, req, r.Effects)
		if len(warnings) > 0 {
			return warnings[0]
		}
		return nil
	}
	done := make(chan error, 2)
	go func() { done <- run() }()
	go func() { done <- run() }()
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if calls(t, "spawn") != 1 {
		t.Fatal("duplicate timer spawn")
	}
	wantState(t, f, "1", "SELECT count(*) FROM agent WHERE name='timer' AND handle IS NOT NULL")
}
func TestLifecycleLockWaitsForPassAndHonorsDeadline(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	file, err := os.OpenFile(filepath.Join(filepath.Dir(f.Store.Path), "pass.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"up", "down"} {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		started := time.Now()
		unlock, err := f.LifecycleLock(ctx, command)
		elapsed := time.Since(started)
		cancel()
		if unlock != nil {
			unlock()
		}
		if !errors.Is(err, context.DeadlineExceeded) || elapsed < 20*time.Millisecond {
			t.Fatalf("%s did not wait: %v", command, err)
		}
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	unlock, err := f.LifecycleLock(context.Background(), "down")
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}
func TestTimerSpawnFailureReturnsItsOwnWarning(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	t.Setenv("JAX_LIVE_SPAWN_FAIL", "1")
	req := store.Request{Actor: "human", Command: "up"}
	r, err := f.Store.Write(context.Background(), req, func(tx *store.Tx) (string, error) { return f.Control(tx, Actor{"human", "human"}, "up", "") })
	if err != nil {
		t.Fatal(err)
	}
	warnings := f.AfterCommit(context.Background(), req, r.Effects)
	if len(warnings) != 1 || !strings.Contains(warnings[0].Error(), "runtime spawn timer") {
		t.Fatal(warnings)
	}
}

func TestUnadoptedSpawnStopFailureRetriesBeforeAnotherSpawn(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	done, release := pausedSpawn(t, f)
	control(t, f, Actor{"human", "human"}, "down", "", "")
	t.Setenv("JAX_LIVE_STOP_FAIL", "1")
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	control(t, f, Actor{"human", "human"}, "start", "worker-1", "")
	agentsPass(t, f)
	if calls(t, "spawn") != 1 {
		t.Fatal("spawned before failed orphan stop was repaired")
	}
	t.Setenv("JAX_LIVE_STOP_FAIL", "")
	agentsPass(t, f)
	if calls(t, "spawn") != 2 {
		t.Fatal("did not spawn after cleanup")
	}
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='stop' AND json_extract(detail,'$.pending')=1")
}
func TestUpReportsRealTimerRestartLimit(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	control(t, f, Actor{"human", "human"}, "up", "", "")
	agentsPass(t, f)
	t.Setenv("JAX_LIVE_STATE", "exited")
	for i := 0; i < 3; i++ {
		agentsPass(t, f)
	}
	before := calls(t, "spawn")
	err := f.startTimer(context.Background())
	if err == nil || !strings.Contains(err.Error(), "restart limited") {
		t.Fatal(err)
	}
	if calls(t, "spawn") != before {
		t.Fatal("spawned limited timer")
	}
}
