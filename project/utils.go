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
	return fetchRevision(ctx, path, remote, "", "", opts...)
}

// fetchRevision fetches refspec from remote and ensures that revision (if set
// and not "HEAD") is available locally, retrying on failure.
func fetchRevision(ctx context.Context, path, remote, refspec, revision string, opts ...gitutil.FetchOpt) error {
	checkout := jiri.CheckoutFromContext(ctx)
	msg := fmt.Sprintf("Fetching for %s", path)
	if refspec != "" {
		msg = fmt.Sprintf("Fetching for %s:%s", path, refspec)
	}
	t := log.FromContext(ctx).TrackTime("%s", msg)
	defer t.Done()
	scm := gitutil.New(ctx, gitutil.RootDirOpt(path))
	return retry.Function(ctx, func() error {
		if err := scm.FetchRefspec(ctx, remote, refspec, opts...); err != nil {
			return err
		}
		return ensureRevisionFetched(ctx, scm, remote, refspec, revision, opts...)
	}, msg, retry.AttemptsOpt(checkout.Attempts))
}

// ensureRevisionFetched ensures that revision is available locally in scm,
// falling back to fetching the revision directly and then fetching all tags
// (for full checkouts) if it was not retrieved by an initial branch fetch.
func ensureRevisionFetched(ctx context.Context, scm *gitutil.Git, remote, refspec, revision string, opts ...gitutil.FetchOpt) error {
	if revision == "" || revision == "HEAD" {
		return nil
	}
	if _, err := scm.Show(ctx, revision, ""); err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	log.Debugf(ctx, "Revision %s not available after branch fetch, trying direct revision fetch", revision)
	fetchRevErr := scm.FetchRefspec(ctx, remote, revision, opts...)
	if fetchRevErr == nil {
		if _, err := scm.Show(ctx, revision, ""); err == nil {
			return nil
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	// Gitiles sometimes doesn't return revisions that are only reachable from
	// tags rather than branches, so fall back to fetching all tags on full
	// checkouts.
	depth := 0
	for _, opt := range opts {
		if d, ok := opt.(gitutil.DepthOpt); ok {
			depth = int(d)
		}
	}
	if depth == 0 {
		log.Debugf(ctx, "Revision %s not available after direct fetch, trying tag fetch fallback", revision)
		if err := scm.FetchRefspec(ctx, remote, refspec, append(opts, gitutil.TagsOpt(true))...); err != nil {
			return fmt.Errorf("failed to fetch tags after direct fetch of %s failed (%v): %w", revision, fetchRevErr, err)
		}
	}
	if _, err := scm.Show(ctx, revision, ""); err != nil {
		if fetchRevErr != nil {
			return fmt.Errorf("revision %s not found after fetching: %w", revision, fetchRevErr)
		}
		return fmt.Errorf("revision %s not found after fetching: %w", revision, err)
	}
	return nil
}
