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
	t.Helper()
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

	EnsureCIPDBinary(t, checkout.CIPDPath())
	return ctx
}

// EnsureCIPDBinary ensures the CIPD binary is present at cipdPath, downloading
// it once into a shared temp cache and linking it into cipdPath.
func EnsureCIPDBinary(t *testing.T, cipdPath string) {
	t.Helper()
	downloadCIPDOnce.Do(func() {
		cachePath := filepath.Join(os.TempDir(), fmt.Sprintf("jiri-test-cipd-%d-%s", os.Getuid(), cipd.Version()))
		if fi, err := os.Stat(cachePath); err == nil && fi.Size() > 0 && fi.Mode()&0o111 != 0 {
			cipdBinaryPath = cachePath
			return
		}
		c := color.NewColor(color.ColorNever)
		logger := log.NewLogger(log.InfoLevel, c, false, 0, time.Second*100, io.Discard, io.Discard)
		fetchCtx := log.WithLogger(context.WithoutCancel(t.Context()), logger)
		if err := cipd.FetchBinary(fetchCtx, cachePath); err != nil {
			cipdDownloadErr = err
			return
		}
		cipdBinaryPath = cachePath
	})
	if cipdDownloadErr != nil {
		t.Fatal(cipdDownloadErr)
	}

	if _, err := os.Stat(cipdPath); err == nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(cipdPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(cipdBinaryPath, cipdPath); err != nil {
		b, readErr := os.ReadFile(cipdBinaryPath)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if err := os.WriteFile(cipdPath, b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}
