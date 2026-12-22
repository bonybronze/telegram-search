package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func botWorkerLockPair(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bot.lock")
	open := func() *os.File {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	holder, contender := open(), open()
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	return holder, contender
}

func TestBotWorkerLockWaitsForHandoff(t *testing.T) {
	holder, contender := botWorkerLockPair(t)
	result := make(chan error, 1)
	go func() { result <- acquireBotWorkerLock(t.Context(), contender, 2*time.Second) }()
	select {
	case err := <-result:
		t.Fatalf("returned before the previous worker released its lock: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("successor did not retain exclusive ownership: %v", err)
	}
}

func TestBotWorkerLockTimeoutAndCancellation(t *testing.T) {
	_, contender := botWorkerLockPair(t)
	if err := acquireBotWorkerLock(t.Context(), contender, 40*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lock timeout: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	timer := time.AfterFunc(40*time.Millisecond, cancel)
	defer timer.Stop()
	if err := acquireBotWorkerLock(ctx, contender, 2*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("lock cancellation: %v", err)
	}
	if err := contender.Close(); err != nil {
		t.Fatal(err)
	}
	if err := acquireBotWorkerLock(t.Context(), contender, 2*time.Second); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("non-contention error: %v", err)
	}
}
