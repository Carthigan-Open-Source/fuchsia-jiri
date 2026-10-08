// Copyright 2015 The Vanadium Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package xtest provides utilities for testing jiri functionality.
package xtest

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cipd"
	"go.fuchsia.dev/jiri/cmdline"
	"go.fuchsia.dev/jiri/color"
	"go.fuchsia.dev/jiri/log"
)

var (
	downloadCIPDOnce sync.Once
	cipdBinaryPath   string
	cipdDownloadErr  error
)

// NewContext is similar to jiri.NewContext, but is meant for usage in a
// testing environment. The checkout lives in a temporary directory.
func NewContext(t *testing.T) context.Context {
	env := cmdline.EnvFromOS()
	// Don't write test output to the global stdout/stderr, since it causes
	// noise.
	env.Stdout = io.Discard
	env.Stderr = io.Discard
	c := color.NewColor(color.ColorNever)
	logger := log.NewLogger(log.InfoLevel, c, false, 0, time.Second*100, env.Stdout, env.Stderr)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, jiri.RootMetaDir), 0o700); err != nil {
		t.Fatalf("TempDir() failed: %v", err)
	}
	checkout := &jiri.Checkout{
		Root:            root,
		Cwd:             root,
		Jobs:            jiri.DefaultJobs,
		Attempts:        1,
		LockfileEnabled: false,
	}
	ctx := cmdline.AddEnvToContext(t.Context(), env)
	ctx = jiri.WithRunState(ctx)
	ctx = log.WithLogger(ctx, logger)
	ctx = color.WithColor(ctx, c)
	ctx = jiri.WithCheckout(ctx, checkout)

	downloadCIPDOnce.Do(func() {
		cachePath := filepath.Join(os.TempDir(), fmt.Sprintf("jiri-test-cipd-%d-%s", os.Getuid(), cipd.Version()))
		if fi, err := os.Stat(cachePath); err == nil && fi.Size() > 0 && fi.Mode()&0o111 != 0 {
			cipdBinaryPath = cachePath
			return
		}
		if err := cipd.FetchBinary(context.WithoutCancel(ctx), cachePath); err != nil {
			cipdDownloadErr = err
			return
		}
		cipdBinaryPath = cachePath
	})
	if cipdDownloadErr != nil {
		t.Fatal(cipdDownloadErr)
	}

	if err := os.MkdirAll(filepath.Dir(checkout.CIPDPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(cipdBinaryPath, checkout.CIPDPath()); err != nil {
		b, readErr := os.ReadFile(cipdBinaryPath)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if err := os.WriteFile(checkout.CIPDPath(), b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return ctx
}
