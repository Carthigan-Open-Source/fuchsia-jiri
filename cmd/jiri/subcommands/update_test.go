// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"os"
	"path/filepath"
	"testing"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/jiritest"
)

func TestUpdateGC(t *testing.T) {
	t.Parallel()

	fake := jiritest.NewFakeJiriRoot(t)
	fake.Checkout.Attempts = 1

	// Enable cache
	fake.Checkout.PackageCacheEnabled = true

	// Create an obsolete cached prebuilt directory
	obsoleteDir := filepath.Join(fake.Checkout.Root, "prebuilt", "obsolete_tool")
	if err := os.MkdirAll(obsoleteDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(obsoleteDir, ".jiri_cache_hash"), []byte("hash"), 0644); err != nil {
		t.Fatal(err)
	}

	// Verify it exists before update
	if _, err := os.Stat(obsoleteDir); os.IsNotExist(err) {
		t.Fatalf("Obsolete prebuilt dir does not exist before update")
	}

	// Run update command with gc enabled
	cmd := &updateCmd{
		gc:            true,
		attempts:      1,
		fetchPkgs:     false,
		runHooks:      false,
		rebaseTracked: true,
	}

	if err := cmd.run(fake.Context(), []string{}); err != nil {
		t.Fatalf("update command failed: %v", err)
	}

	// Verify the obsolete prebuilt is deleted
	if _, err := os.Stat(obsoleteDir); !os.IsNotExist(err) {
		t.Errorf("Expected obsolete prebuilt dir to be deleted, but it still exists")
	}
}

func TestUpdateInWorktree(t *testing.T) {
	t.Parallel()

	fake := jiritest.NewFakeJiriRoot(t)
	fake.Checkout.Attempts = 1

	parentRoot := fake.Checkout.Root
	wtRoot := filepath.Join(parentRoot, "fake_worktree")

	wtX := *fake.Checkout
	wtX.Root = wtRoot
	wtX.Cwd = wtRoot
	wtX.WorktreeParentRoot = parentRoot

	cmd := &updateCmd{
		attempts:      1,
		fetchPkgs:     false,
		runHooks:      false,
		rebaseTracked: true,
	}

	if err := cmd.run(jiri.WithCheckout(fake.Context(), &wtX), []string{}); err != nil {
		t.Fatalf("update command in worktree failed: %v", err)
	}
}
