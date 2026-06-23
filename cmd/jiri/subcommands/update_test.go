// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.fuchsia.dev/jiri/jiritest"
)

func TestUpdateGC(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)
	fake.X.Attempts = 1

	// Enable cache
	fake.X.PackageCacheEnabled = true
	cacheDir := fake.X.PackageCacheDir()

	// Create a fake package in cache
	pkgDir := filepath.Join(cacheDir, "hashbar")
	if err := os.MkdirAll(pkgDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Set its mtime to 8 days ago (more than 7 days default threshold)
	oldTime := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(pkgDir, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// Verify it exists before update
	if _, err := os.Stat(pkgDir); os.IsNotExist(err) {
		t.Fatalf("Fake package dir does not exist before update")
	}

	// Run update command with gc enabled
	cmd := &updateCmd{
		gc:            true,
		attempts:      1,
		fetchPkgs:     false,
		runHooks:      false,
		rebaseTracked: true,
	}

	if err := cmd.run(fake.X, []string{}); err != nil {
		t.Fatalf("update command failed: %v", err)
	}

	// Verify the package is deleted
	if _, err := os.Stat(pkgDir); !os.IsNotExist(err) {
		t.Errorf("Expected fake package dir to be deleted, but it still exists")
	}
}

func TestUpdateInWorktree(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)
	fake.X.Attempts = 1

	parentRoot := fake.X.Root
	wtRoot := filepath.Join(parentRoot, "fake_worktree")

	wtX := *fake.X
	wtX.Root = wtRoot
	wtX.Cwd = wtRoot
	wtX.WorktreeParentRoot = parentRoot

	cmd := &updateCmd{
		attempts:      1,
		fetchPkgs:     false,
		runHooks:      false,
		rebaseTracked: true,
	}

	if err := cmd.run(&wtX, []string{}); err != nil {
		t.Fatalf("update command in worktree failed: %v", err)
	}
}
