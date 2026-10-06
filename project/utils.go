// Copyright 2017 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/gitutil"
	"go.fuchsia.dev/jiri/log"
	"go.fuchsia.dev/jiri/osutil"
	"go.fuchsia.dev/jiri/retry"
)

func isFile(file string) (bool, error) {
	fileInfo, err := os.Stat(file)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmtError(err)
	}
	return !fileInfo.IsDir(), nil
}

func fmtError(err error) error {
	if err == nil {
		return nil
	}
	_, file, line, _ := runtime.Caller(1)
	return fmt.Errorf("%s:%d: %s", filepath.Base(file), line, err)
}

// errFromChannel converts a channel of errors into a single error using
// errors.Join().
func errFromChannel(c <-chan error) error {
	var errs []error
	for err := range c {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func SafeWriteFile(ctx context.Context, filename string, data []byte) error {
	// If the file already exists with identical contents, skip rewriting it.
	// This preserves existing inode and modification timestamps (mtime),
	// preventing downstream build systems (e.g. Ninja or Bazel) from treating
	// the file as dirty.
	if existing, err := os.ReadFile(filename); err == nil && bytes.Equal(existing, data) {
		return nil
	}
	tmp := filename + ".tmp"
	if err := os.MkdirAll(filepath.Dir(filename), 0755); err != nil {
		return fmtError(err)
	}
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return fmtError(err)
	}
	return fmtError(osutil.Rename(tmp, filename))
}

func isPathDir(dir string) bool {
	if dir != "" {
		if fi, err := os.Stat(dir); err == nil {
			return fi.IsDir()
		}
	}
	return false
}

func isEmpty(path string) (bool, error) {
	dir, err := os.Open(path)
	if err != nil {
		return false, fmtError(err)
	}
	defer dir.Close()

	if _, err = dir.Readdirnames(1); err != nil && err == io.EOF {
		return true, nil
	} else {
		return false, fmtError(err)
	}
}

// fmtRevision returns the first 8 chars of a revision hash.
func fmtRevision(r string) string {
	l := 8
	if len(r) < l {
		return r
	}
	return r[:l]
}

// clone is a wrapper that reattempts a git clone operation on failure.
func clone(ctx context.Context, repo, path string, opts ...gitutil.CloneOpt) error {
	checkout := jiri.CheckoutFromContext(ctx)
	msg := fmt.Sprintf("Cloning %s", repo)
	t := log.FromContext(ctx).TrackTime("%s", msg)
	defer t.Done()
	return retry.Function(ctx, func() error {
		return gitutil.New(ctx).Clone(ctx, repo, path, opts...)
	}, msg, retry.AttemptsOpt(checkout.Attempts))
}

// fetch is a wrapper that reattempts a git fetch operation on failure.
func fetch(ctx context.Context, path, remote string, opts ...gitutil.FetchOpt) error {
	checkout := jiri.CheckoutFromContext(ctx)
	msg := fmt.Sprintf("Fetching for %s", path)
	t := log.FromContext(ctx).TrackTime("%s", msg)
	defer t.Done()
	return retry.Function(ctx, func() error {
		return gitutil.New(ctx, gitutil.RootDirOpt(path)).Fetch(ctx, remote, opts...)
	}, msg, retry.AttemptsOpt(checkout.Attempts))
}
