// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package integrationtests

import (
	"os"
	"path/filepath"
	"testing"

	"go.fuchsia.dev/jiri/project"
)

func TestPackageCacheToggle(t *testing.T) {
	t.Parallel()

	remoteDir := t.TempDir()
	setupGitRepo(t, remoteDir, map[string]any{
		"manifest": project.Manifest{
			Packages: []project.Package{
				{
					Name:    "gn/gn/${platform}",
					Path:    "prebuilt/third_party/gn",
					Version: "git_revision:bdb0fd02324b120cacde634a9235405061c8ea06",
				},
			},
		},
	})

	root := t.TempDir()
	jiriRun := jiriInit(t, root, "-enable-lockfile=false")
	jiriRun("import", "manifest", remoteDir)

	// 1. Update with cache enabled (default)
	jiriRun("update")

	resolvedPath := "prebuilt/third_party/gn"
	destDir := filepath.Join(root, resolvedPath)

	// Verify it is a directory, not a symlink
	fi, err := os.Lstat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		t.Fatalf("Expected directory, got symlink or non-dir at %s", destDir)
	}

	gnBinary := filepath.Join(destDir, "gn")
	if _, err := os.Stat(gnBinary); err != nil {
		t.Fatalf("Expected gn binary at %s: %v", gnBinary, err)
	}

	// Verify .jiri_cache_hash file exists by default
	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	if _, err := os.Stat(hashFile); err != nil {
		t.Errorf("Expected .jiri_cache_hash to exist by default, got error: %v", err)
	}

	// 2. Opt-out: Disable cache (preserve lockfile=false)
	jiriRun("init", "-package-cache=false")

	jiriRun("update")

	// Verify destDir is a directory again
	fi, err = os.Lstat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("Expected directory, got symlink at %s after opt-out", destDir)
	}

	// Verify .jiri_cache_hash was detached
	if _, err := os.Stat(hashFile); !os.IsNotExist(err) {
		t.Errorf("Expected .jiri_cache_hash to be removed after opt-out, err: %v", err)
	}

	// Verify gn binary remains intact after opt-out
	if _, err := os.Stat(gnBinary); err != nil {
		t.Fatalf("Expected gn binary to remain after opt-out: %v", err)
	}

	// 3. Opt-in: Re-enable cache (preserve lockfile=false)
	jiriRun("init", "-package-cache=true")

	jiriRun("update")

	// Verify destDir is now a directory (hard links)
	fi, err = os.Lstat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		t.Fatalf("Expected directory, got symlink or non-dir at %s", destDir)
	}

	// Verify .jiri_cache_hash file exists
	if _, err := os.Stat(hashFile); err != nil {
		t.Errorf("Expected .jiri_cache_hash to exist, got error: %v", err)
	}

	// Verify gn binary exists in hardlink forest
	if _, err := os.Stat(gnBinary); err != nil {
		t.Fatalf("Expected gn binary in destDir after opt-in: %v", err)
	}
}
