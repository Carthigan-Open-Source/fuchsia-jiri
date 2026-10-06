// Copyright 2015 The Vanadium Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package xtest provides utilities for testing jiri functionality.
package xtest

import (
	"context"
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
	downloadCIPDOnce   sync.Once
	cipdBinaryContents []byte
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
		binaryPath := filepath.Join(t.TempDir(), "cipd")
		if err := cipd.FetchBinary(ctx, binaryPath); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(binaryPath)
		if err != nil {
			t.Fatal(err)
		}

		// Set global variable.
		cipdBinaryContents = b
	})

	if err := os.MkdirAll(filepath.Dir(checkout.CIPDPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(checkout.CIPDPath(), cipdBinaryContents, 0o755); err != nil {
		t.Fatal(err)
	}
	return ctx
}
