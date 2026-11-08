package core

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// LifecycleLock serializes lifecycle changes with passes; pass acquisition is nonblocking.
func (f Factory) LifecycleLock(ctx context.Context, command string) (func(), error) {
	if command != "up" && command != "down" && command != "pass" {
		return func() {}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	file, err := os.OpenFile(filepath.Join(filepath.Dir(f.Store.Path), "pass.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { syscall.Flock(int(file.Fd()), syscall.LOCK_UN); file.Close() }, nil
		}
		if err != syscall.EWOULDBLOCK || command == "pass" {
			file.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			file.Close()
			return nil, ctx.Err()
		case <-tick.C:
		}
	}
}
