// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

func wrapCacheLockWaitError(lockPath string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("timed out waiting for package cache lock at %s: %w", lockPath, err)
	}
	return fmt.Errorf("canceled while waiting for package cache lock at %s: %w", lockPath, err)
}

func openCacheLockFile(cacheRoot string) (*os.File, string, error) {
	if err := os.MkdirAll(cacheRoot, 0755); err != nil {
		return nil, "", err
	}
	lockPath := filepath.Join(cacheRoot, ".cache.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, "", err
	}
	return f, lockPath, nil
}

func unlockCacheLockFile(f *os.File) func() {
	return sync.OnceFunc(func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	})
}

// AcquireCacheLock implements fail-fast concurrency control across worktrees.
// If another worktree is currently synchronizing the shared cache, it returns an immediate error.
func AcquireCacheLock(cacheRoot string) (unlock func(), err error) {
	f, lockPath, err := openCacheLockFile(cacheRoot)
	if err != nil {
		return nil, err
	}
	// Non-blocking exclusive lock
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another Jiri process is currently synchronizing the package cache (lock held at %s); please wait and retry (error: %v)", lockPath, err)
	}
	return unlockCacheLockFile(f), nil
}

// AcquireCacheLockWithContext acquires an exclusive lock on .cache.lock within
// cacheRoot, polling until the lock becomes available or ctx is canceled.
// This is used by on-demand subset fetches (jiri fetch-package) where multiple
// build actions may concurrently materialize packages.
func AcquireCacheLockWithContext(ctx context.Context, cacheRoot string) (unlock func(), err error) {
	lockPath := filepath.Join(cacheRoot, ".cache.lock")
	if err := ctx.Err(); err != nil {
		return nil, wrapCacheLockWaitError(lockPath, err)
	}
	f, lockPath, err := openCacheLockFile(cacheRoot)
	if err != nil {
		return nil, err
	}
	for {
		flockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if flockErr == nil {
			break
		}
		if !errors.Is(flockErr, syscall.EWOULDBLOCK) && !errors.Is(flockErr, syscall.EAGAIN) && !errors.Is(flockErr, syscall.EINTR) {
			f.Close()
			return nil, fmt.Errorf("failed to acquire package cache lock at %s: %w", lockPath, flockErr)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, wrapCacheLockWaitError(lockPath, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	return unlockCacheLockFile(f), nil
}
