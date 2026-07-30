// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/jiritest"
	"go.fuchsia.dev/jiri/project"
)

func TestTransition(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)

	pkg := project.Package{
		Name:    "gn/gn/${platform}",
		Path:    "prebuilt/third_party/gn",
		Version: "git_revision:bdb0fd02324b120cacde634a9235405061c8ea06",
	}
	if err := fake.AddPackage(pkg); err != nil {
		t.Fatal(err)
	}

	// 1. Start with cache disabled
	fake.X.PackageCacheEnabled = false

	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	resolvedPath := "prebuilt/third_party/gn"
	destDir := filepath.Join(fake.X.Root, resolvedPath)

	// Verify it is a directory, not a symlink
	fi, err := os.Lstat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("Expected directory, got symlink at %s", destDir)
	}

	// Create a marker file to verify it is preserved
	markerFile := filepath.Join(destDir, "test_marker")
	markerContent := "preserved_content"
	if err := os.WriteFile(markerFile, []byte(markerContent), 0644); err != nil {
		t.Fatal(err)
	}

	// 2. Opt-in: Enable cache
	fake.X.PackageCacheEnabled = true
	configPath := filepath.Join(fake.X.Root, jiri.RootMetaDir, jiri.ConfigFile)
	configContent := `<config><package_cache><enabled>true</enabled></package_cache></config>`
	if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	// Verify destDir is now a directory (hard links)
	fi, err = os.Lstat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		t.Fatalf("Expected directory, got symlink or non-dir at %s", destDir)
	}

	// Verify .jiri_cache_hash file exists
	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	if _, err := os.Stat(hashFile); err != nil {
		t.Errorf("Expected .jiri_cache_hash to exist, got error: %v", err)
	}

	// Verify marker file is still there and has correct content
	markerInDest := filepath.Join(destDir, "test_marker")
	gotContent, err := os.ReadFile(markerInDest)
	if err != nil {
		t.Fatalf("Marker file lost during opt-in: %v", err)
	}
	if string(gotContent) != markerContent {
		t.Errorf("Marker content mismatch: got %q, want %q", string(gotContent), markerContent)
	}

	// 3. Opt-out: Disable cache
	fake.X.PackageCacheEnabled = false
	configContent = `<config><package_cache><enabled>false</enabled></package_cache></config>`
	if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	// Verify destDir is a directory again
	fi, err = os.Lstat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("Expected directory, got symlink at %s after opt-out", destDir)
	}

	// Verify marker file is still there
	gotContent, err = os.ReadFile(markerFile)
	if err != nil {
		t.Fatalf("Marker file lost during opt-out: %v", err)
	}
	if string(gotContent) != markerContent {
		t.Errorf("Marker content mismatch after opt-out: got %q, want %q", string(gotContent), markerContent)
	}
}

func TestTransitionInWorktree(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)

	parentRoot := t.TempDir()
	fake.X.WorktreeParentRoot = parentRoot

	pkg := project.Package{
		Name:    "gn/gn/${platform}",
		Path:    "prebuilt/third_party/gn",
		Version: "git_revision:bdb0fd02324b120cacde634a9235405061c8ea06",
	}
	if err := fake.AddPackage(pkg); err != nil {
		t.Fatal(err)
	}

	resolvedPath := "prebuilt/third_party/gn"
	destDir := filepath.Join(fake.X.Root, resolvedPath)

	// 1. Start with cache disabled (but in worktree, so it should symlink anyway because worktree forces cache)
	fake.X.PackageCacheEnabled = false

	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	// Verify destDir is a directory and has hash file
	fi, err := os.Lstat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		t.Fatalf("Expected directory, got %s at %s", fi.Mode(), destDir)
	}
	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	if _, err := os.Stat(hashFile); err != nil {
		t.Fatalf("Expected .jiri_cache_hash file to exist: %v", err)
	}

	// 2. Enable cache
	fake.X.PackageCacheEnabled = true
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	// Verify destDir is still a directory
	fi, err = os.Lstat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		t.Fatalf("Expected directory, got %s at %s", fi.Mode(), destDir)
	}
	if _, err := os.Stat(hashFile); err != nil {
		t.Fatalf("Expected .jiri_cache_hash file to exist: %v", err)
	}

	// 3. Disable cache again
	fake.X.PackageCacheEnabled = false
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	// Verify destDir is STILL a directory
	fi, err = os.Lstat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		t.Fatalf("Expected directory, got %s at %s after disabling cache in worktree", fi.Mode(), destDir)
	}
	if _, err := os.Stat(hashFile); err != nil {
		t.Fatalf("Expected .jiri_cache_hash file to exist: %v", err)
	}
}

func TestMigrationFromSymlinkToHardLink(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)

	pkg := project.Package{
		Name:    "gn/gn/${platform}",
		Path:    "prebuilt/third_party/gn",
		Version: "git_revision:bdb0fd02324b120cacde634a9235405061c8ea06",
	}
	if err := fake.AddPackage(pkg); err != nil {
		t.Fatal(err)
	}

	// 1. Enable cache and sync to create hard links
	fake.X.PackageCacheEnabled = true
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	resolvedPath := "prebuilt/third_party/gn"
	destDir := filepath.Join(fake.X.Root, resolvedPath)

	// Verify it is a directory and get the hash
	fi, err := os.Lstat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		t.Fatalf("Expected directory, got %s at %s", fi.Mode(), destDir)
	}
	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	hashBytes, err := os.ReadFile(hashFile)
	if err != nil {
		t.Fatal(err)
	}
	hash := strings.TrimSpace(string(hashBytes))

	// 2. Simulate old style worktree: delete destDir and replace it with a symlink to cache
	if err := os.RemoveAll(destDir); err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(fake.X.PackageCacheDir(), hash)
	if err := os.Symlink(cacheDir, destDir); err != nil {
		t.Fatal(err)
	}

	// Verify it is now a symlink
	fi, err = os.Lstat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("Expected symlink, got %s at %s", fi.Mode(), destDir)
	}

	// 3. Sync again using new Jiri: it should migrate symlink to hard links
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	// Verify it migrated back to a directory (hard links)
	fi, err = os.Lstat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		t.Fatalf("Expected directory after migration, got %s at %s", fi.Mode(), destDir)
	}
	if _, err := os.Stat(hashFile); err != nil {
		t.Fatalf("Expected .jiri_cache_hash file to exist after migration: %v", err)
	}
}
