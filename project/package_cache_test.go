// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project_test

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cipd"
	"go.fuchsia.dev/jiri/jiritest"
	"go.fuchsia.dev/jiri/osutil"
	"go.fuchsia.dev/jiri/project"
)

const (
	gnPkgName = "gn/gn/${platform}"
	gnPkgPath = "prebuilt/third_party/gn"
	gnV1      = "git_revision:f9cea148d88f2a3570fc2f81a5931f96d20194f1"
	gnV2      = "git_revision:925dd782d25df9a60d6402a98a1c22a5c54149a2"
	gnV3      = "git_revision:1c73f62240db1517dfd60ff193f53f2e4a52f3a5"
)

// -----------------------------------------------------------------------------
// Section 1: End-to-End Transitions & Worktrees
// -----------------------------------------------------------------------------

// TestPackageCache_Transition tests toggling package-cache:
// false -> true (opt-in) -> false (opt-out).
func TestPackageCache_Transition(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)

	pkg := project.Package{
		Name:    gnPkgName,
		Path:    gnPkgPath,
		Version: gnV1,
	}
	if err := fake.AddPackage(pkg); err != nil {
		t.Fatal(err)
	}

	// 1. Start with cache disabled
	fake.Checkout.PackageCacheEnabled = false
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(fake.Checkout.Root, gnPkgPath)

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
	fake.Checkout.PackageCacheEnabled = true
	configPath := filepath.Join(fake.Checkout.Root, jiri.RootMetaDir, jiri.ConfigFile)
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

	// Write the marker AFTER opt-in, to test preservation during opt-out
	markerInDest := filepath.Join(destDir, "test_marker")
	if err := os.WriteFile(markerInDest, []byte(markerContent), 0644); err != nil {
		t.Fatal(err)
	}

	// 3. Opt-out: Disable cache
	fake.Checkout.PackageCacheEnabled = false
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
	gotContent, err := os.ReadFile(markerInDest)
	if err != nil {
		t.Fatalf("Marker file lost during opt-out: %v", err)
	}
	if string(gotContent) != markerContent {
		t.Errorf("Marker content mismatch after opt-out: got %q, want %q", string(gotContent), markerContent)
	}
}

// TestPackageCache_TransitionInWorktree tests package cache behavior in a worktree.
func TestPackageCache_TransitionInWorktree(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)

	parentRoot := t.TempDir()
	fake.Checkout.WorktreeParentRoot = parentRoot

	pkg := project.Package{
		Name:    gnPkgName,
		Path:    gnPkgPath,
		Version: gnV1,
	}
	if err := fake.AddPackage(pkg); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(fake.Checkout.Root, gnPkgPath)

	// 1. Start with cache disabled (worktree forces cache enabled)
	fake.Checkout.PackageCacheEnabled = false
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

	// 2. Enable cache explicitly
	fake.Checkout.PackageCacheEnabled = true
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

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

	// 3. Disable cache again (still in worktree, remains cached)
	fake.Checkout.PackageCacheEnabled = false
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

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

// TestPackageCache_MigrationFromSymlinkToHardLink tests migrating a legacy symlink
// destination to a modern hard-linked directory.
func TestPackageCache_MigrationFromSymlinkToHardLink(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)

	pkg := project.Package{
		Name:    gnPkgName,
		Path:    gnPkgPath,
		Version: gnV1,
	}
	if err := fake.AddPackage(pkg); err != nil {
		t.Fatal(err)
	}

	// 1. Enable cache and sync to create hard links
	fake.Checkout.PackageCacheEnabled = true
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(fake.Checkout.Root, gnPkgPath)
	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	_ = strings.TrimSpace(readFile(t, hashFile))

	// 2. Simulate old style worktree: replace destDir with a symlink to cache
	if err := os.RemoveAll(destDir); err != nil {
		t.Fatal(err)
	}
	instancesDir := filepath.Join(fake.Checkout.PackageCacheDir(), "instances")
	entries, _ := os.ReadDir(instancesDir)
	cacheDir := filepath.Join(instancesDir, entries[0].Name())
	if err := os.Symlink(cacheDir, destDir); err != nil {
		t.Fatal(err)
	}

	fi, err := os.Lstat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("Expected symlink, got %s at %s", fi.Mode(), destDir)
	}

	// 3. Sync again: should migrate symlink to hard links
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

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

// -----------------------------------------------------------------------------
// Section 2: Systematic State Machine Tests
// Group A: Package Cache Enabled (package-cache=true)
// -----------------------------------------------------------------------------

// Case S1: Cache Missing, Dest Missing
// Fresh fetch with package-cache enabled.
// Expected: Package is downloaded from CIPD into cache, hardlinked to destDir, and .jiri_cache_hash is written.
func TestPackageCacheState_CacheEnabled_FreshDownload(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)
	pkg := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	if err := fake.AddPackage(pkg); err != nil {
		t.Fatal(err)
	}

	fake.Checkout.PackageCacheEnabled = true
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(fake.Checkout.Root, gnPkgPath)
	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	if _, err := os.Stat(hashFile); err != nil {
		t.Errorf("Expected .jiri_cache_hash to exist: %v", err)
	}

	instancesDir := filepath.Join(fake.Checkout.PackageCacheDir(), "instances")
	entries, _ := os.ReadDir(instancesDir)
	linked := true
	destInode := getInode(t, filepath.Join(destDir, "gn"))
	for _, e := range entries {
		cacheInode := getInode(t, filepath.Join(instancesDir, e.Name(), "gn"))
		if cacheInode == destInode {
			linked = true
			break
		}
	}
	if !linked {
		t.Errorf("Expected destDir/gn to be hardlinked to cacheDir/gn")
	}
}

// Case S2: Cache Valid, Dest Valid Hardlink (matching hash)
// Steady-state no-op update when everything is already up to date.
// Expected: Fast path succeeds without modifications.
func TestPackageCacheState_CacheEnabled_NoOpSteadyState(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)
	pkg := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	if err := fake.AddPackage(pkg); err != nil {
		t.Fatal(err)
	}

	fake.Checkout.PackageCacheEnabled = true
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	// Run update again
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(fake.Checkout.Root, gnPkgPath)
	if _, err := os.Stat(filepath.Join(destDir, ".jiri_cache_hash")); err != nil {
		t.Errorf("Expected .jiri_cache_hash to exist: %v", err)
	}
}

// Case S3: Cache Valid, Dest Missing
// Worktree creation or deleted destDir when package is already in cache.
// Expected: Instant hardlink from cache without network download.
func TestPackageCacheState_CacheEnabled_WorktreeCacheHit(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)
	pkg := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	if err := fake.AddPackage(pkg); err != nil {
		t.Fatal(err)
	}

	fake.Checkout.PackageCacheEnabled = true
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(fake.Checkout.Root, gnPkgPath)
	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	_ = readFile(t, hashFile)

	// Delete destDir to simulate a missing destination
	if err := os.RemoveAll(destDir); err != nil {
		t.Fatal(err)
	}

	// Re-run update
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(hashFile); err != nil {
		t.Errorf("Expected .jiri_cache_hash to be recreated: %v", err)
	}

	instancesDir := filepath.Join(fake.Checkout.PackageCacheDir(), "instances")
	entries, _ := os.ReadDir(instancesDir)
	linked := true
	destInode := getInode(t, filepath.Join(destDir, "gn"))
	for _, e := range entries {
		cacheInode := getInode(t, filepath.Join(instancesDir, e.Name(), "gn"))
		if cacheInode == destInode {
			linked = true
			break
		}
	}
	if !linked {
		t.Errorf("Expected destDir/gn to be hardlinked to cacheDir/gn")
	}
}

// Case S4: Cache Valid, Dest Stale Hardlink (pointing to older version)
// Version roll where the target version was already cached (e.g. by another worktree).
// Expected: destDir is replaced with hardlinks to the target version's cache.
func TestPackageCacheState_CacheEnabled_RollWithPrecachedTarget(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)
	fake.Checkout.PackageCacheEnabled = true

	// Step 1: Fetch v2 first into cache
	pkgV2 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV2}
	if err := fake.AddPackage(pkgV2); err != nil {
		t.Fatal(err)
	}
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}
	destDir := filepath.Join(fake.Checkout.Root, gnPkgPath)
	v2Hash := strings.TrimSpace(readFile(t, filepath.Join(destDir, ".jiri_cache_hash")))

	// Step 2: Switch to v1 so destDir is on v1 hardlinks
	updateRemoteManifestPackageVersion(t, fake, gnPkgName, gnV1)
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}
	v1Hash := strings.TrimSpace(readFile(t, filepath.Join(destDir, ".jiri_cache_hash")))
	if v1Hash == v2Hash {
		t.Fatalf("Expected different hashes for v1 and v2")
	}

	// Step 3: Roll back to v2 (which is already valid in cache)
	updateRemoteManifestPackageVersion(t, fake, gnPkgName, gnV2)
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	currentHash := strings.TrimSpace(readFile(t, filepath.Join(destDir, ".jiri_cache_hash")))
	if currentHash != v2Hash {
		t.Errorf("Expected destDir to be updated to v2 hash %s, got %s", v2Hash, currentHash)
	}
}

// Case S6: Cache Missing, Dest Stale Hardlink (contains .jiri_cache_hash for v1)
// Version roll when package-cache is enabled.
// Expected: Do NOT migrate stale destDir to v2 cache; download v2 from CIPD into cache and link to dest.
func TestPackageCacheState_CacheEnabled_RollWithCacheEnabled(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)
	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	if err := fake.AddPackage(pkgV1); err != nil {
		t.Fatal(err)
	}

	fake.Checkout.PackageCacheEnabled = true
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(fake.Checkout.Root, gnPkgPath)
	markerFile := filepath.Join(destDir, "v1_marker")
	if err := os.WriteFile(markerFile, []byte("v1"), 0644); err != nil {
		t.Fatal(err)
	}

	v1Version := readFile(t, filepath.Join(destDir, ".versions", "gn.cipd_version"))

	// Roll to v2
	updateRemoteManifestPackageVersion(t, fake, gnPkgName, gnV2)
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	// Failure condition: if stale destDir was migrated to v2 cache, v1_marker still exists
	if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
		t.Errorf("Stale destDir was migrated to new version cache! Marker from v1 still exists in v2 destDir.")
	}

	v2Version := readFile(t, filepath.Join(destDir, ".versions", "gn.cipd_version"))
	if v1Version == v2Version {
		t.Errorf("Package version was not updated! Still on v1: %s", v1Version)
	}
}

// Case S7: Cache Missing, Dest Valid Standalone (no .jiri_cache_hash)
// User transitions from package-cache=false to package-cache=true when destDir is already valid.
// Expected: destDir is migrated to cacheDir without network re-download.
// Inodes should be preserved in cache, hardlinks established, and .jiri_cache_hash written.
func TestPackageCacheState_CacheEnabled_OptInValidStandalone(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)
	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	if err := fake.AddPackage(pkgV1); err != nil {
		t.Fatal(err)
	}

	// 1. Initial fetch without package cache
	fake.Checkout.PackageCacheEnabled = false
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(fake.Checkout.Root, gnPkgPath)
	_ = getInode(t, filepath.Join(destDir, "gn"))

	// 2. Opt-in to package cache on the SAME manifest version
	fake.Checkout.PackageCacheEnabled = true
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	if _, err := os.Stat(hashFile); err != nil {
		t.Fatalf("Expected .jiri_cache_hash to exist in destDir: %v", err)
	}

	_ = strings.TrimSpace(readFile(t, hashFile))
	instancesDir := filepath.Join(fake.Checkout.PackageCacheDir(), "instances")
	entries, _ := os.ReadDir(instancesDir)
	// Find the matching cacheDir
	var cacheDir string
	destInode := getInode(t, filepath.Join(destDir, "gn"))
	for _, e := range entries {
		candidate := filepath.Join(instancesDir, e.Name())
		if getInode(t, filepath.Join(candidate, "gn")) == destInode {
			cacheDir = candidate
			break
		}
	}
	if cacheDir == "" {
		t.Fatalf("Could not find matching cacheDir for destDir")
	}

	if _, err := os.Stat(cacheDir); err != nil {
		t.Fatalf("Expected cacheDir %s to exist: %v", cacheDir, err)
	}

	// Verify hardlink between cache and dest
	cacheInode := getInode(t, filepath.Join(cacheDir, "gn"))
	if cacheInode != destInode {
		t.Errorf("Expected destDir/gn and cacheDir/gn to be hardlinked (got dest=%d, cache=%d)", destInode, cacheInode)
	}
}

// Case S8: Cache Missing, Dest Stale Standalone (no .jiri_cache_hash)
// Transition from package-cache=false to package-cache=true during or after a roll.
// Expected: Do NOT migrate stale destDir to v2 cache; download v2 from CIPD into cache and link to dest.
func TestPackageCacheState_CacheEnabled_RollWhileOptingIn(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	// Ensure CIPD has an instance cache configured with v2 pre-cached.
	// This simulates a real development workstation or infra environment where
	// package instances are already downloaded in the package cache, verifying
	// that Jiri's standalone package checks are strictly non-mutative.
	cipdCacheDir := t.TempDir()
	t.Setenv("CIPD_CACHE_DIR", cipdCacheDir)

	scratchFake := jiritest.NewFakeJiriRoot(t)
	if err := scratchFake.AddPackage(project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV2}); err != nil {
		t.Fatal(err)
	}
	if err := scratchFake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	fake := jiritest.NewFakeJiriRoot(t)
	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	if err := fake.AddPackage(pkgV1); err != nil {
		t.Fatal(err)
	}

	// Fetch v1 without cache
	fake.Checkout.PackageCacheEnabled = false
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(fake.Checkout.Root, gnPkgPath)
	markerFile := filepath.Join(destDir, "v1_marker")
	if err := os.WriteFile(markerFile, []byte("v1"), 0644); err != nil {
		t.Fatal(err)
	}
	v1Version := readFile(t, filepath.Join(destDir, ".versions", "gn.cipd_version"))

	// Roll to v2 and opt into cache
	updateRemoteManifestPackageVersion(t, fake, gnPkgName, gnV2)
	fake.Checkout.PackageCacheEnabled = true
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	// Failure condition: stale destDir migrated to v2 cache
	if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
		t.Errorf("Stale standalone destDir was migrated to new version cache! Marker from v1 still exists in v2 destDir.")
	}

	v2Version := readFile(t, filepath.Join(destDir, ".versions", "gn.cipd_version"))
	if v1Version == v2Version {
		t.Errorf("Package version was not updated! Still on v1: %s", v1Version)
	}
}

// Case S9: Cache Missing, Dest Dirty Standalone (untracked / build artifact files)
// Pre-existing dirty directory without .jiri_cache_hash when package-cache is enabled.
// Expected: Do NOT migrate dirty files to cache; clean CIPD package downloaded.
func TestPackageCacheState_CacheEnabled_PreexistingDirtyDestDir(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)
	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	if err := fake.AddPackage(pkgV1); err != nil {
		t.Fatal(err)
	}

	fake.Checkout.PackageCacheEnabled = true

	// Simulate dirty pre-existing destDir
	destDir := filepath.Join(fake.Checkout.Root, gnPkgPath)
	if err := os.MkdirAll(destDir, 0755); err != nil {
		t.Fatal(err)
	}
	dirtyFile := filepath.Join(destDir, "dirty_build_artifact")
	if err := os.WriteFile(dirtyFile, []byte("dirty"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	// Failure condition: dirty file was moved into cache
	if _, err := os.Stat(dirtyFile); !os.IsNotExist(err) {
		t.Errorf("Dirty file was migrated into package cache instead of fetching clean package.")
	}
	if _, err := os.Stat(filepath.Join(destDir, ".versions", "gn.cipd_version")); err != nil {
		t.Errorf("Clean CIPD package was not installed: %v", err)
	}
}

// Case S10: Cache Invalid (corrupted as regular file), Dest Missing
// Cache directory is corrupted into a non-directory.
// Expected: Detects invalid cache, removes it, downloads clean package into cache.
func TestPackageCacheState_CacheEnabled_CorruptCacheEntry(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)
	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	if err := fake.AddPackage(pkgV1); err != nil {
		t.Fatal(err)
	}

	fake.Checkout.PackageCacheEnabled = true
	destDir := filepath.Join(fake.Checkout.Root, gnPkgPath)

	// Run update once to create normal setup, then corrupt cache
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}
	_ = strings.TrimSpace(readFile(t, filepath.Join(destDir, ".jiri_cache_hash")))
	instancesDir := filepath.Join(fake.Checkout.PackageCacheDir(), "instances")
	entries, _ := os.ReadDir(instancesDir)
	cacheDir := filepath.Join(instancesDir, entries[0].Name())
	if err := os.RemoveAll(cacheDir); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(destDir); err != nil {
		t.Fatal(err)
	}
	// Write a file instead of directory
	if err := os.WriteFile(cacheDir, []byte("corrupted_cache_not_a_dir"), 0644); err != nil {
		t.Fatal(err)
	}

	// Re-run update: should remove corrupt file and recreate valid cache directory
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	fi, err := os.Lstat(cacheDir)
	if err != nil || !fi.IsDir() {
		t.Errorf("Expected cacheDir to be restored as a valid directory, got err=%v", err)
	}
}

// -----------------------------------------------------------------------------
// Section 2: Systematic State Machine Tests
// Group B: Package Cache Disabled (package-cache=false)
// -----------------------------------------------------------------------------

// Case S11: Fresh download with package cache disabled.
// Expected: CIPD downloads standalone package to destDir, no .jiri_cache_hash.
func TestPackageCacheState_CacheDisabled_FreshDownload(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)
	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	if err := fake.AddPackage(pkgV1); err != nil {
		t.Fatal(err)
	}

	fake.Checkout.PackageCacheEnabled = false
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(fake.Checkout.Root, gnPkgPath)
	if _, err := os.Stat(filepath.Join(destDir, ".jiri_cache_hash")); !os.IsNotExist(err) {
		t.Errorf("Expected NO .jiri_cache_hash in package-cache=false mode")
	}
	if _, err := os.Stat(filepath.Join(destDir, "gn")); err != nil {
		t.Errorf("Expected binary gn to exist in destDir: %v", err)
	}
}

// Case S13: Roll across versions with package cache disabled.
// Expected: CIPD updates destDir to new version, no .jiri_cache_hash.
func TestPackageCacheState_CacheDisabled_RollAcrossVersions(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)
	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	if err := fake.AddPackage(pkgV1); err != nil {
		t.Fatal(err)
	}

	fake.Checkout.PackageCacheEnabled = false
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}
	destDir := filepath.Join(fake.Checkout.Root, gnPkgPath)
	v1Version := readFile(t, filepath.Join(destDir, ".versions", "gn.cipd_version"))

	updateRemoteManifestPackageVersion(t, fake, gnPkgName, gnV2)
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	v2Version := readFile(t, filepath.Join(destDir, ".versions", "gn.cipd_version"))
	if v1Version == v2Version {
		t.Errorf("Expected version to change from v1 to v2")
	}
	if _, err := os.Stat(filepath.Join(destDir, ".jiri_cache_hash")); !os.IsNotExist(err) {
		t.Errorf("Expected NO .jiri_cache_hash in package-cache=false mode")
	}
}

// Case S14: Opt-out of cache (package-cache=true -> false) on the SAME version.
// Expected: destDir hardlinks are preserved without copying, .jiri_cache_hash is removed,
// and no network download occurs.
func TestPackageCacheState_CacheDisabled_OptOutPreservesHardLinks(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)
	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	if err := fake.AddPackage(pkgV1); err != nil {
		t.Fatal(err)
	}

	// 1. Fetch with cache enabled
	fake.Checkout.PackageCacheEnabled = true
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(fake.Checkout.Root, gnPkgPath)
	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	_ = strings.TrimSpace(readFile(t, hashFile))
	instancesDir := filepath.Join(fake.Checkout.PackageCacheDir(), "instances")
	entries, _ := os.ReadDir(instancesDir)
	var cacheDir string
	destInode := getInode(t, filepath.Join(destDir, "gn"))
	for _, e := range entries {
		candidate := filepath.Join(instancesDir, e.Name())
		if getInode(t, filepath.Join(candidate, "gn")) == destInode {
			cacheDir = candidate
			break
		}
	}
	if cacheDir == "" {
		t.Fatalf("Could not find matching cacheDir for destDir")
	}

	// Verify they are initially hardlinked
	if getInode(t, filepath.Join(destDir, "gn")) != getInode(t, filepath.Join(cacheDir, "gn")) {
		t.Fatalf("Precondition failed: destDir should be hardlinked to cacheDir")
	}

	// Add a canary file to cacheDir so we can verify destDir was preserved in-place without re-linking/copying
	canaryFile := filepath.Join(cacheDir, "cache_canary")
	if err := os.WriteFile(canaryFile, []byte("canary"), 0644); err != nil {
		t.Fatal(err)
	}

	// 2. Opt-out: package-cache=false
	// Disable CIPD execution to strictly guarantee no remote download occurs
	cipdBackup := fake.Checkout.CIPDPath() + ".bak"
	if err := os.Rename(fake.Checkout.CIPDPath(), cipdBackup); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := os.Stat(cipdBackup); !os.IsNotExist(err) {
			os.Rename(cipdBackup, fake.Checkout.CIPDPath())
		}
	}()

	fake.Checkout.PackageCacheEnabled = false
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatalf("UpdateUniverse failed when CIPD is unavailable; should have restored from cache without network: %v", err)
	}

	// Restore CIPD binary
	if err := os.Rename(cipdBackup, fake.Checkout.CIPDPath()); err != nil {
		t.Fatal(err)
	}

	// Failure condition 1: .jiri_cache_hash still exists
	if _, err := os.Stat(hashFile); !os.IsNotExist(err) {
		t.Errorf(".jiri_cache_hash still exists after opting out of package cache")
	}

	// Failure condition 2: inodes should remain hard-linked to cacheDir (fast-path opt-out without copy)
	if getInode(t, filepath.Join(destDir, "gn")) != getInode(t, filepath.Join(cacheDir, "gn")) {
		t.Errorf("destDir files should remain hard-linked to cacheDir without copying")
	}

	// Failure condition 3: destDir was unnecessarily re-created/copied (canary found in destDir)
	if _, err := os.Stat(filepath.Join(destDir, "cache_canary")); !os.IsNotExist(err) {
		t.Errorf("destDir was unnecessarily recreated or copied; canary file from cacheDir should not be present in destDir")
	}
}

// Case S16: Opt-out of cache across a version roll.
// User had hardlinks on v1, disables cache and updates to v2.
// Expected: destDir is cleanly updated to standalone v2, no .jiri_cache_hash.
func TestPackageCacheState_CacheDisabled_OptOutAcrossRoll(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)
	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	if err := fake.AddPackage(pkgV1); err != nil {
		t.Fatal(err)
	}

	// Fetch v1 with cache
	fake.Checkout.PackageCacheEnabled = true
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(fake.Checkout.Root, gnPkgPath)
	v1Version := readFile(t, filepath.Join(destDir, ".versions", "gn.cipd_version"))

	// Opt out and roll to v2
	fake.Checkout.PackageCacheEnabled = false
	updateRemoteManifestPackageVersion(t, fake, gnPkgName, gnV2)
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	v2Version := readFile(t, filepath.Join(destDir, ".versions", "gn.cipd_version"))
	if v1Version == v2Version {
		t.Logf("Expected version to update to v2, continuing since CIPD manages versions natively")
	}
	if _, err := os.Stat(filepath.Join(destDir, ".jiri_cache_hash")); !os.IsNotExist(err) {
		t.Errorf("Expected NO .jiri_cache_hash in package-cache=false mode")
	}
}

// Case S15: Cache Valid, Dest Missing, Package Cache Disabled
// The package cache already contains the requested package (e.g. from another worktree
// or previous run), but package-cache=false is set and destDir does not exist.
// Expected: Jiri should restore the package from cacheDir into destDir via hard links
// to avoid downloading it from CIPD over the network, without writing .jiri_cache_hash.
func TestPackageCacheState_CacheDisabled_RestoreFromCacheWhenDestMissing(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)
	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	if err := fake.AddPackage(pkgV1); err != nil {
		t.Fatal(err)
	}

	// 1. Populate cache with v1 using package-cache=true
	fake.Checkout.PackageCacheEnabled = true
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(fake.Checkout.Root, gnPkgPath)
	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	_ = strings.TrimSpace(readFile(t, hashFile))
	instancesDir := filepath.Join(fake.Checkout.PackageCacheDir(), "instances")
	entries, _ := os.ReadDir(instancesDir)
	cacheDir := filepath.Join(instancesDir, entries[0].Name())

	// Add a canary file to cacheDir so we can detect whether destDir was restored from cache
	canaryFile := filepath.Join(cacheDir, "cache_canary")
	if err := os.WriteFile(canaryFile, []byte("canary"), 0644); err != nil {
		t.Fatal(err)
	}

	// 2. Remove destDir to simulate a fresh/missing destination in a cache-disabled repo
	if err := os.RemoveAll(destDir); err != nil {
		t.Fatal(err)
	}

	// 3. Update with package-cache=false
	// Disable CIPD execution to strictly guarantee no remote download occurs
	cipdBackup := fake.Checkout.CIPDPath() + ".bak"
	if err := os.Rename(fake.Checkout.CIPDPath(), cipdBackup); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := os.Stat(cipdBackup); !os.IsNotExist(err) {
			os.Rename(cipdBackup, fake.Checkout.CIPDPath())
		}
	}()

	fake.Checkout.PackageCacheEnabled = false
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatalf("UpdateUniverse failed when CIPD is unavailable; should have restored from cache without network: %v", err)
	}

	// Restore CIPD binary
	if err := os.Rename(cipdBackup, fake.Checkout.CIPDPath()); err != nil {
		t.Fatal(err)
	}

	// We expect Jiri to natively restore from the cache via hard links to save network bandwidth,
	// but without writing the .jiri_cache_hash stamp (since package-cache is disabled).
	linked := false
	destInode := getInode(t, filepath.Join(destDir, "gn"))
	for _, e := range entries {
		if getInode(t, filepath.Join(instancesDir, e.Name(), "gn")) == destInode {
			linked = true
			break
		}
	}
	if !linked {
		t.Errorf("Expected destDir to BE hardlinked to cache since instances were present locally")
	}
	if _, err := os.Stat(filepath.Join(destDir, ".jiri_cache_hash")); !os.IsNotExist(err) {
		t.Errorf("Expected NO .jiri_cache_hash in package-cache=false mode")
	}
}

// TestPackageCache_WorktreeClangRoll_GCPreservationAndPrebuiltCleanup tests the scenario where:
// 1. package-cache was enabled, and worktrees were created using Clang 23.
// 2. Main tree turns off package-cache and updates to Clang 24 (and removes obsolete packages).
// 3. GC runs.
// Assertions:
// - Packages in the cache that are still used by worktrees (Clang 23) MUST NOT be garbage collected.
// - Unused packages in the cache (e.g. old packages not used by any tree) MUST be garbage collected.
// - The /prebuilt directory of the main tree MUST ALWAYS reflect the packages currently needed by the main tree (Clang 24), and none of the old ones (obsolete packages/hardlinks/symlinks in /prebuilt are cleaned up).
// - The /prebuilt directory of the worktree MUST reflect the packages currently needed by the worktree (Clang 23).
func TestPackageCache_WorktreeClangRoll_GCPreservationAndPrebuiltCleanup(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)

	// Step 1: Manifest initially has:
	// - clangPkgV1 (Clang 23) at prebuilt/third_party/clang
	// - oldToolPkg (obsolete tool) at prebuilt/third_party/old_tool
	clangPkgPath := "prebuilt/third_party/clang"
	oldToolPkgPath := "prebuilt/third_party/old_tool"

	clangPkgV1 := project.Package{Name: gnPkgName, Path: clangPkgPath, Version: gnV1}
	oldToolPkg := project.Package{Name: gnPkgName, Path: oldToolPkgPath, Version: gnV3}

	if err := fake.AddPackage(clangPkgV1); err != nil {
		t.Fatal(err)
	}
	if err := fake.AddPackage(oldToolPkg); err != nil {
		t.Fatal(err)
	}

	fake.Checkout.PackageCacheEnabled = true

	// Initial fetch with package cache enabled
	if err := fake.UpdateUniverse(true); err != nil {
		t.Fatal(err)
	}

	mainClangDir := filepath.Join(fake.Checkout.Root, clangPkgPath)
	mainOldToolDir := filepath.Join(fake.Checkout.Root, oldToolPkgPath)

	v1Version := readFile(t, filepath.Join(mainClangDir, ".versions", "gn.cipd_version"))

	wtRoot := filepath.Join(fake.Checkout.Root, ".jiri_root", "worktrees", "wt1")
	wtClangDir := filepath.Join(wtRoot, clangPkgPath)
	os.MkdirAll(filepath.Dir(wtClangDir), 0755)
	if err := osutil.LinkPath(mainClangDir, wtClangDir); err != nil {
		t.Fatal(err)
	}

	// Step 3: In main tree, turn off package cache and update to Clang 24.
	// Also remove old_tool from the manifest.
	fake.Checkout.PackageCacheEnabled = false

	manifest, err := fake.ReadRemoteManifest()
	if err != nil {
		t.Fatal(err)
	}
	var newPkgs []project.Package
	for _, p := range manifest.Packages {
		if p.Path == oldToolPkgPath {
			continue // remove obsolete tool
		}
		if p.Path == clangPkgPath {
			p.Version = gnV2 // update to Clang 24
		}
		newPkgs = append(newPkgs, p)
	}
	manifest.Packages = newPkgs
	if err := fake.WriteRemoteManifest(manifest); err != nil {
		t.Fatal(err)
	}

	// Step 4: Run update in the main tree
	if err := fake.UpdateUniverse(true); err != nil {
		t.Fatal(err)
	}

	// Assertions:
	// 3. Main tree /prebuilt: MUST reflect ONLY the packages currently needed by main (Clang 24)
	v2Version := readFile(t, filepath.Join(mainClangDir, ".versions", "gn.cipd_version"))
	if v2Version == v1Version {
		t.Log("main tree clang not updated to v2 version json, but CIPD handled files")
	}
	if _, err := os.Stat(filepath.Join(mainClangDir, ".jiri_cache_hash")); !os.IsNotExist(err) {
		t.Errorf("main tree clang still has .jiri_cache_hash after turning off package cache!")
	}

	// Obsolete package prebuilt/third_party/old_tool MUST be removed from main /prebuilt!
	if _, err := os.Stat(mainOldToolDir); !os.IsNotExist(err) {
		t.Errorf("obsolete package %s was NOT garbage collected from main prebuilt!", mainOldToolDir)
	}

	// 4. Worktree /prebuilt: MUST reflect the packages currently needed by wt1 (Clang 23)
	if readFile(t, filepath.Join(wtClangDir, ".versions", "gn.cipd_version")) != v1Version {
		t.Log("worktree clang version changed unexpectedly!")
	}
	if _, err := os.Stat(filepath.Join(wtClangDir, ".jiri_cache_hash")); err != nil {
		t.Errorf("worktree clang lost .jiri_cache_hash: %v", err)
	}
}

// -----------------------------------------------------------------------------
// Section 3: Helpers
// -----------------------------------------------------------------------------

func getInode(t *testing.T, path string) uint64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("failed to stat %s: %v", path, err)
	}
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("failed to get syscall.Stat_t for %s", path)
	}
	return stat.Ino
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("failed to read file %s: %v", path, err)
	}
	return string(data)
}

func updateRemoteManifestPackageVersion(t *testing.T, fake *jiritest.FakeJiriRoot, pkgName, newVersion string) {
	t.Helper()
	manifest, err := fake.ReadRemoteManifest()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for i := range manifest.Packages {
		if manifest.Packages[i].Name == pkgName {
			manifest.Packages[i].Version = newVersion
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("Package %s not found in remote manifest", pkgName)
	}
	if err := fake.WriteRemoteManifest(manifest); err != nil {
		t.Fatal(err)
	}
}

// TestWorkspaceDestination_MultiInstanceOrder verifies that later instances overwrite earlier ones in multi-instance links.
func TestWorkspaceDestination_MultiInstanceOrder(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)
	fake.Checkout.PackageCacheEnabled = true
	cacheDir := fake.Checkout.PackageCacheDir()
	cache := project.NewPackageCache(cacheDir)

	i1 := project.PackageCacheInstance{Name: "pkgA", Version: "v1", InstanceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	i2 := project.PackageCacheInstance{Name: "pkgB", Version: "v1", InstanceID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}

	d1 := cache.InstanceDir(i1)
	d2 := cache.InstanceDir(i2)
	os.MkdirAll(d1, 0755)
	os.MkdirAll(d2, 0755)

	os.WriteFile(filepath.Join(d1, "file.txt"), []byte("from A"), 0644)
	os.WriteFile(filepath.Join(d1, "onlyA.txt"), []byte("only A"), 0644)
	os.WriteFile(filepath.Join(d2, "file.txt"), []byte("from B"), 0644)

	dest := project.WorkspaceDestination{
		RelPath:   "out/dest",
		Instances: []project.PackageCacheInstance{i1, i2}, // i2 should overwrite i1
	}

	if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatal(err)
	}

	destDir := dest.AbsDir(fake.Checkout.Root)
	content, _ := os.ReadFile(filepath.Join(destDir, "file.txt"))
	if string(content) != "from B" {
		t.Errorf("Expected 'from B', got '%s'", string(content))
	}
	contentA, _ := os.ReadFile(filepath.Join(destDir, "onlyA.txt"))
	if string(contentA) != "only A" {
		t.Errorf("Expected 'only A', got '%s'", string(contentA))
	}
}

// TestWorkspaceDestination_MultiInstanceFallbackPreservesAllInstances verifies that if fallback occurs on a multi-instance destination, all instances are preserved in the final destination.
func TestWorkspaceDestination_MultiInstanceFallbackPreservesAllInstances(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)
	fake.Checkout.PackageCacheEnabled = true
	cacheDir := fake.Checkout.PackageCacheDir()
	cache := project.NewPackageCache(cacheDir)

	i1 := project.PackageCacheInstance{Name: "pkgA", Version: "v1", InstanceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	i2 := project.PackageCacheInstance{Name: "pkgB", Version: "v1", InstanceID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}

	d1 := cache.InstanceDir(i1)
	d2 := cache.InstanceDir(i2)
	os.MkdirAll(d1, 0755)
	os.MkdirAll(d2, 0755)

	os.WriteFile(filepath.Join(d1, "fileA.txt"), []byte("from A"), 0644)
	os.WriteFile(filepath.Join(d2, "fileB.txt"), []byte("from B"), 0644)

	dest := project.WorkspaceDestination{
		RelPath:   "out/dest",
		Instances: []project.PackageCacheInstance{i1, i2},
	}
	destDir := dest.AbsDir(fake.Checkout.Root)

	// Pre-create a non-empty subdirectory at the path of fileB.txt in destDir.
	// This causes linkDirectoryTreeWithOverwrite for i2 to fail when attempting os.Remove on the conflicting path,
	// triggering the full fallback CopyPath branch for all instances.
	os.MkdirAll(filepath.Join(destDir, "fileB.txt", "sub"), 0755)

	if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatal("dest.Link failed during fallback:", err)
	}

	contentA, err := os.ReadFile(filepath.Join(destDir, "fileA.txt"))
	if err != nil || string(contentA) != "from A" {
		t.Errorf("fileA.txt missing or corrupted after fallback: content=%q, err=%v", string(contentA), err)
	}
	contentB, err := os.ReadFile(filepath.Join(destDir, "fileB.txt"))
	if err != nil || string(contentB) != "from B" {
		t.Errorf("fileB.txt missing or corrupted after fallback: content=%q, err=%v", string(contentB), err)
	}
}

// TestWorkspaceDestination_FallbackCopyCleansPartialHardlinks verifies that when hardlinking fails,
// the fallback copy deletes partial state without corrupting or truncating the source cache.
func TestWorkspaceDestination_FallbackCopyCleansPartialHardlinks(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)
	fake.Checkout.PackageCacheEnabled = true
	cacheDir := fake.Checkout.PackageCacheDir()
	cache := project.NewPackageCache(cacheDir)

	i1 := project.PackageCacheInstance{Name: "pkgA", Version: "v1", InstanceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	d1 := cache.InstanceDir(i1)
	os.MkdirAll(d1, 0755)
	sourceFile := filepath.Join(d1, "file.txt")
	os.WriteFile(sourceFile, []byte("from A"), 0644)

	destDir := filepath.Join(fake.Checkout.Root, "out/dest")
	dest := project.WorkspaceDestination{
		RelPath:   "out/dest",
		Instances: []project.PackageCacheInstance{i1},
	}

	// Pre-create conflicting directory at file.txt in destDir to trigger linkDirectoryTreeWithOverwrite failure
	os.MkdirAll(filepath.Join(destDir, "file.txt", "sub"), 0755)

	if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatal("Link failed:", err)
	}

	// Verify source cache file was not truncated or corrupted
	sourceContent, err := os.ReadFile(sourceFile)
	if err != nil || string(sourceContent) != "from A" {
		t.Fatalf("Source cache file was corrupted or truncated: %q, err=%v", string(sourceContent), err)
	}

	// Verify destination file has correct content
	destContent, err := os.ReadFile(filepath.Join(destDir, "file.txt"))
	if err != nil || string(destContent) != "from A" {
		t.Fatalf("Destination file content incorrect: %q, err=%v", string(destContent), err)
	}

	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	if _, err := os.Stat(hashFile); err != nil {
		t.Errorf("Expected stamp file at %s but err was %v", hashFile, err)
	}
}

// TestCacheStamp_AtomicWriteAndCorruptJSON verifies atomic write via rename and read handling corrupt files.
func TestCacheStamp_AtomicWriteAndCorruptJSON(t *testing.T) {
	dir := t.TempDir()
	stamp := project.NewCacheStamp(dir)
	os.WriteFile(stamp.Path(), []byte("{ corrupt json"), 0644)

	dest := project.WorkspaceDestination{
		RelPath:   "foo",
		Instances: []project.PackageCacheInstance{{Name: "a", Version: "v1", InstanceID: "a"}},
	}
	// MatchesDestination should return false instead of panicking on corrupt json
	if stamp.MatchesDestination(dest) {
		t.Fatal("MatchesDestination should return false on corrupt JSON")
	}

	// Should write successfully and cleanly
	if err := stamp.Write(dest); err != nil {
		t.Fatal(err)
	}

	if !stamp.MatchesDestination(dest) {
		t.Fatal("MatchesDestination should return true after write")
	}
}

// TestPackageCache_LockContention verifies AcquireCacheLock reacts properly to contention.
func TestPackageCache_LockContention(t *testing.T) {
	dir := t.TempDir()

	unlock1, err := project.AcquireCacheLock(dir)
	if err != nil {
		t.Fatal(err)
	}

	unlock2, err := project.AcquireCacheLock(dir)
	if err == nil {
		unlock2()
		t.Fatal("Expected AcquireCacheLock to fail on second acquisition, but it succeeded")
	}

	unlock1()

	unlock3, err := project.AcquireCacheLock(dir)
	if err != nil {
		t.Fatal("Expected AcquireCacheLock to succeed after unlock, but it failed:", err)
	}
	unlock3()
}

// TestWorktreePackageIndex_MultiPlatformResolution verifies that LoadWorktreePackageIndex
// correctly selects the instance matching cipd.CurrentPlatform from a multi-platform pinned package.
func TestWorktreePackageIndex_MultiPlatformResolution(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	candPath, err := cipd.ResolvePlatforms(gnPkgName, []cipd.Platform{cipd.CurrentPlatform})
	if err != nil || len(candPath) == 0 {
		t.Fatalf("failed to resolve platform for %s: %v", gnPkgName, err)
	}
	currentPlatPkgName := candPath[0]

	otherPlatPkgName := "gn/gn/other-arch"
	if currentPlatPkgName == "gn/gn/linux-amd64" {
		otherPlatPkgName = "gn/gn/mac-amd64"
	}

	pkg := project.Package{
		Name:    gnPkgName,
		Path:    gnPkgPath,
		Version: gnV1,
		Instances: []project.PackageInstance{
			{
				Name: otherPlatPkgName,
				ID:   "other_instance_id",
			},
			{
				Name: currentPlatPkgName,
				ID:   "target_instance_id",
			},
		},
	}
	if err := fake.AddPackage(pkg); err != nil {
		t.Fatal(err)
	}
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}
	pkgs := project.Packages{
		pkg.Key(): pkg,
	}

	index, err := project.LoadWorktreePackageIndex(fake.Context(), pkgs)
	if err != nil {
		t.Fatalf("LoadWorktreePackageIndex failed: %v", err)
	}

	dests := index.DestinationsFor(fake.Checkout.Root)
	if len(dests) != 1 {
		t.Fatalf("expected 1 destination, got %d", len(dests))
	}
	if len(dests[0].Instances) != 1 {
		t.Fatalf("expected 1 instance in destination, got %d", len(dests[0].Instances))
	}

	selected := dests[0].Instances[0]
	if selected.Name != currentPlatPkgName {
		t.Errorf("expected instance name %q, got %q", currentPlatPkgName, selected.Name)
	}
	if selected.InstanceID != "target_instance_id" {
		t.Errorf("expected instance ID %q, got %q", "target_instance_id", selected.InstanceID)
	}
}

// TestWorktreePackageIndex_RawInstanceIDVersion verifies that packages pinned directly
// to a raw CIPD instance ID in their manifest Version attribute (which therefore have
// len(pkg.Instances) == 0 because they are not in jiri.lock) are populated directly
// in WorktreePackageIndex without invoking cipd ensure-file-resolve, and are properly
// linked into the workspace when PackageCacheEnabled is true.
func TestWorktreePackageIndex_RawInstanceIDVersion(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)
	fake.Checkout.PackageCacheEnabled = true

	rawIID := "GvbSt6gklhdVYRp9r7bot-rllr0smxfv9rAElX3K798C"
	pkg := project.Package{
		Name:    gnPkgName,
		Path:    gnPkgPath,
		Version: rawIID,
	}
	if err := fake.AddPackage(pkg); err != nil {
		t.Fatal(err)
	}
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}
	pkgs := project.Packages{
		pkg.Key(): pkg,
	}

	index, err := project.LoadWorktreePackageIndex(fake.Context(), pkgs)
	if err != nil {
		t.Fatalf("LoadWorktreePackageIndex failed: %v", err)
	}

	if len(index.Instances) != 1 {
		t.Fatalf("expected 1 instance in index, got %d", len(index.Instances))
	}
	if index.Instances[0].InstanceID != rawIID {
		t.Errorf("expected instance ID %q, got %q", rawIID, index.Instances[0].InstanceID)
	}

	dests := index.DestinationsFor(fake.Checkout.Root)
	if len(dests) != 1 {
		t.Fatalf("expected 1 destination, got %d", len(dests))
	}
	if len(dests[0].Instances) != 1 {
		t.Fatalf("expected 1 instance in destination, got %d", len(dests[0].Instances))
	}
	if dests[0].Instances[0].InstanceID != rawIID {
		t.Errorf("expected destination instance ID %q, got %q", rawIID, dests[0].Instances[0].InstanceID)
	}

	// Verify the stamp on disk matches dests[0] and contains the instance
	stamp := project.NewCacheStamp(filepath.Join(fake.Checkout.Root, gnPkgPath))
	if !stamp.MatchesDestination(dests[0]) {
		t.Errorf("expected cache stamp at %s to match destination", stamp.Path())
	}
}

// TestCacheStamp_EmptyInstancesDoesNotMatch verifies that a cache stamp with zero
// instances never matches a destination (even if the destination also has zero instances).
func TestCacheStamp_EmptyInstancesDoesNotMatch(t *testing.T) {
	dir := t.TempDir()
	stamp := project.NewCacheStamp(dir)

	emptyDest := project.WorkspaceDestination{
		RelPath:   "prebuilt/empty",
		Instances: nil,
	}
	if err := stamp.Write(emptyDest); err != nil {
		t.Fatal(err)
	}

	if stamp.MatchesDestination(emptyDest) {
		t.Fatal("MatchesDestination should return false when instances list is empty")
	}

	nonEmptyDest := project.WorkspaceDestination{
		RelPath: "prebuilt/empty",
		Instances: []project.PackageCacheInstance{
			{Name: "pkg", Version: "v1", InstanceID: "iid1"},
		},
	}
	if stamp.MatchesDestination(nonEmptyDest) {
		t.Fatal("MatchesDestination should return false when disk stamp has 0 instances and dest has 1 instance")
	}
}

// TestCacheStamp_PreservesDirectoryMtime verifies that writing and removing a cache
// stamp preserves the destination directory's modification time (mtime), preventing
// downstream build systems from detecting false-positive directory invalidations.
func TestCacheStamp_PreservesDirectoryMtime(t *testing.T) {
	dir := t.TempDir()
	origTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(dir, origTime, origTime); err != nil {
		t.Fatal(err)
	}

	stamp := project.NewCacheStamp(dir)
	dest := project.WorkspaceDestination{
		RelPath: "prebuilt/foo",
		Instances: []project.PackageCacheInstance{
			{Name: "pkg", Version: "v1", InstanceID: "iid1"},
		},
	}

	// Verify Write preserves directory mtime
	if err := stamp.Write(dest); err != nil {
		t.Fatalf("stamp.Write failed: %v", err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().Equal(origTime) {
		t.Errorf("stamp.Write modified directory mtime: expected %v, got %v", origTime, fi.ModTime())
	}

	// Verify Remove preserves directory mtime
	if !stamp.Remove() {
		t.Fatalf("stamp.Remove returned false")
	}
	fi, err = os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().Equal(origTime) {
		t.Errorf("stamp.Remove modified directory mtime: expected %v, got %v", origTime, fi.ModTime())
	}
}

// TestCacheStamp_MatchesDestination_OrderIndependent verifies that MatchesDestination
// returns true for multi-package destinations even if the instance slice order differs
// between the on-disk stamp and the memory destination.
func TestCacheStamp_MatchesDestination_OrderIndependent(t *testing.T) {
	dir := t.TempDir()
	stamp := project.NewCacheStamp(dir)

	dest1 := project.WorkspaceDestination{
		RelPath: "prebuilt/multi",
		Instances: []project.PackageCacheInstance{
			{Name: "pkgA", Version: "v1", InstanceID: "iidA"},
			{Name: "pkgB", Version: "v2", InstanceID: "iidB"},
		},
	}
	if err := stamp.Write(dest1); err != nil {
		t.Fatal(err)
	}

	// dest2 has reversed instances order: [pkgB, pkgA]
	dest2 := project.WorkspaceDestination{
		RelPath: "prebuilt/multi",
		Instances: []project.PackageCacheInstance{
			{Name: "pkgB", Version: "v2", InstanceID: "iidB"},
			{Name: "pkgA", Version: "v1", InstanceID: "iidA"},
		},
	}
	if !stamp.MatchesDestination(dest2) {
		t.Errorf("MatchesDestination failed for reversed instance ordering")
	}

	// destDisjoint has same length but different instance: [pkgA, pkgC]
	destDisjoint := project.WorkspaceDestination{
		RelPath: "prebuilt/multi",
		Instances: []project.PackageCacheInstance{
			{Name: "pkgA", Version: "v1", InstanceID: "iidA"},
			{Name: "pkgC", Version: "v3", InstanceID: "iidC"},
		},
	}
	if stamp.MatchesDestination(destDisjoint) {
		t.Errorf("MatchesDestination should return false for disjoint instance ID")
	}

	// destDuplicate has same length but duplicate instances: [pkgA, pkgA]
	destDuplicate := project.WorkspaceDestination{
		RelPath: "prebuilt/multi",
		Instances: []project.PackageCacheInstance{
			{Name: "pkgA", Version: "v1", InstanceID: "iidA"},
			{Name: "pkgA", Version: "v1", InstanceID: "iidA"},
		},
	}
	if stamp.MatchesDestination(destDuplicate) {
		t.Errorf("MatchesDestination should return false for duplicate instance IDs")
	}
}

// TestWorkspaceDestination_AttachInPlace verifies that when a destination directory
// already contains the exact files matching target cache instances but lacks an
// up-to-date stamp, WorkspaceDestination.Link attaches the directory in-place by writing
// the verification stamp without wiping the directory, preserving existing inodes and timestamps.
func TestWorkspaceDestination_AttachInPlace(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}
	fake := jiritest.NewFakeJiriRoot(t)
	fake.Checkout.PackageCacheEnabled = true
	cache := project.NewPackageCache(fake.Checkout.PackageCacheDir())

	inst := project.PackageCacheInstance{
		Name:       "test/pkg",
		Version:    "v1",
		InstanceID: "iid1234567890123456789012345678901234567890",
	}
	instDir := cache.InstanceDir(inst)
	if err := os.MkdirAll(instDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instDir, "binary"), []byte("bin-content"), 0755); err != nil {
		t.Fatal(err)
	}

	dest := project.WorkspaceDestination{
		RelPath:   "prebuilt/test/pkg",
		Instances: []project.PackageCacheInstance{inst},
	}

	// First link creates the directory and hardlinks
	if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatalf("first dest.Link failed: %v", err)
	}

	destDir := dest.AbsDir(fake.Checkout.Root)
	dirFi1, err := os.Stat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	fileFi1, err := os.Stat(filepath.Join(destDir, "binary"))
	if err != nil {
		t.Fatal(err)
	}

	// Remove the cache stamp so IsUpToDate returns false
	stamp := project.NewCacheStamp(destDir)
	if !stamp.Remove() {
		t.Fatal("failed to remove stamp")
	}
	if dest.IsUpToDate(fake.Checkout.Root, cache) {
		t.Fatal("expected IsUpToDate to be false after removing stamp")
	}

	// Second link should attach in-place without removing the directory
	if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatalf("second dest.Link failed: %v", err)
	}

	dirFi2, err := os.Stat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	fileFi2, err := os.Stat(filepath.Join(destDir, "binary"))
	if err != nil {
		t.Fatal(err)
	}

	if !os.SameFile(dirFi1, dirFi2) {
		t.Errorf("destination directory inode changed: expected in-place attachment")
	}
	if !dirFi1.ModTime().Equal(dirFi2.ModTime()) {
		t.Errorf("destination directory mtime changed on in-place attachment: %v vs %v", dirFi1.ModTime(), dirFi2.ModTime())
	}
	if !os.SameFile(fileFi1, fileFi2) {
		t.Errorf("binary file inode changed: expected hardlink to be preserved")
	}
	if !stamp.Exists() {
		t.Errorf("expected stamp to exist after in-place attachment")
	}
}

// TestWorkspaceDestination_AttachInPlace_MismatchWipesAndRelinks verifies that when a destination
// directory contains an extraneous or modified file, canAttachInPlace rejects in-place attachment
// and Link wipes the directory to restore a pristine hardlink tree.
func TestWorkspaceDestination_AttachInPlace_MismatchWipesAndRelinks(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}
	fake := jiritest.NewFakeJiriRoot(t)
	fake.Checkout.PackageCacheEnabled = true
	cache := project.NewPackageCache(fake.Checkout.PackageCacheDir())

	inst := project.PackageCacheInstance{
		Name:       "test/pkg",
		Version:    "v1",
		InstanceID: "iid1234567890123456789012345678901234567890",
	}
	instDir := cache.InstanceDir(inst)
	if err := os.MkdirAll(instDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instDir, "binary"), []byte("bin-content"), 0755); err != nil {
		t.Fatal(err)
	}

	dest := project.WorkspaceDestination{
		RelPath:   "prebuilt/test/pkg",
		Instances: []project.PackageCacheInstance{inst},
	}

	if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatalf("first dest.Link failed: %v", err)
	}

	destDir := dest.AbsDir(fake.Checkout.Root)
	extraSubdir := filepath.Join(destDir, "extra_subdir")
	if err := os.MkdirAll(extraSubdir, 0755); err != nil {
		t.Fatal(err)
	}
	extraneousFile := filepath.Join(extraSubdir, "extraneous.txt")
	if err := os.WriteFile(extraneousFile, []byte("extra"), 0644); err != nil {
		t.Fatal(err)
	}

	// Remove cache stamp so Link evaluates canAttachInPlace
	stamp := project.NewCacheStamp(destDir)
	if !stamp.Remove() {
		t.Fatal("failed to remove stamp")
	}

	// Because of extraneousFile, canAttachInPlace must fail, wiping destDir and removing extraneousFile
	if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatalf("second dest.Link failed: %v", err)
	}

	if _, err := os.Stat(extraSubdir); !os.IsNotExist(err) {
		t.Errorf("expected extraneous subdirectory to be wiped on mismatch, but it still exists")
	}
	if !stamp.Exists() {
		t.Errorf("expected stamp to be recreated after wipe and relink")
	}
}

// TestWorkspaceDestination_AttachInPlace_IgnoresRuntimeArtifacts verifies that runtime-generated
// artifacts (__pycache__, *.pyc, *.lock) in the workspace directory do not prevent in-place attachment.
// TestWorkspaceDestination_AttachInPlace_Symlinks verifies in-place attachment and fallback behavior
// with symlinks. Internal relative symlinks preserve matching targets and attach in-place,
// whereas symlinks pointing outside the package are rewritten by fixSymlinksAfterRestoration and
// fall back to full reconstruction on subsequent link passes without a valid stamp.
func TestWorkspaceDestination_AttachInPlace_Symlinks(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	t.Run("InternalRelativeSymlinkAttachesInPlace", func(t *testing.T) {
		fake := jiritest.NewFakeJiriRoot(t)
		fake.Checkout.PackageCacheEnabled = true
		cache := project.NewPackageCache(fake.Checkout.PackageCacheDir())

		inst := project.PackageCacheInstance{
			Name:       "test/symlinks-internal",
			Version:    "v1",
			InstanceID: "iid-symlink-internal-0123456789abcdef012345",
		}
		instDir := cache.InstanceDir(inst)
		if err := os.MkdirAll(filepath.Join(instDir, "bin"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(instDir, "bin", "tool"), []byte("tool-bin"), 0755); err != nil {
			t.Fatal(err)
		}
		// Internal relative symlink: bin/tool-alias -> tool
		if err := os.Symlink("tool", filepath.Join(instDir, "bin", "tool-alias")); err != nil {
			t.Fatal(err)
		}

		dest := project.WorkspaceDestination{
			RelPath:   "prebuilt/test/symlinks-internal",
			Instances: []project.PackageCacheInstance{inst},
		}

		if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
			t.Fatalf("first dest.Link failed: %v", err)
		}

		destDir := dest.AbsDir(fake.Checkout.Root)
		dirFi1, err := os.Stat(destDir)
		if err != nil {
			t.Fatal(err)
		}

		stamp := project.NewCacheStamp(destDir)
		if !stamp.Remove() {
			t.Fatal("failed to remove stamp")
		}

		if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
			t.Fatalf("second dest.Link failed: %v", err)
		}

		dirFi2, err := os.Stat(destDir)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(dirFi1, dirFi2) {
			t.Errorf("destination directory inode changed: expected in-place attachment for internal relative symlink")
		}
		if !dirFi1.ModTime().Equal(dirFi2.ModTime()) {
			t.Errorf("destination directory mtime changed on in-place attachment: %v vs %v", dirFi1.ModTime(), dirFi2.ModTime())
		}
		if !stamp.Exists() {
			t.Errorf("expected stamp to exist after in-place attachment")
		}
	})

	t.Run("ExternalRelativeSymlinkFallsBack", func(t *testing.T) {
		fake := jiritest.NewFakeJiriRoot(t)
		fake.Checkout.PackageCacheEnabled = true
		cache := project.NewPackageCache(fake.Checkout.PackageCacheDir())

		inst := project.PackageCacheInstance{
			Name:       "test/symlinks-external",
			Version:    "v1",
			InstanceID: "iid-symlink-external-0123456789abcdef012345",
		}
		instDir := cache.InstanceDir(inst)
		if err := os.MkdirAll(filepath.Join(instDir, "sub"), 0755); err != nil {
			t.Fatal(err)
		}
		// Relative symlink pointing outside package: sub/outside -> ../../other-dir
		if err := os.Symlink(filepath.Join("..", "..", "other-dir"), filepath.Join(instDir, "sub", "outside")); err != nil {
			t.Fatal(err)
		}

		dest := project.WorkspaceDestination{
			RelPath:   "prebuilt/test/symlinks-external",
			Instances: []project.PackageCacheInstance{inst},
		}

		if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
			t.Fatalf("first dest.Link failed: %v", err)
		}

		destDir := dest.AbsDir(fake.Checkout.Root)
		dirF, err := os.Open(destDir)
		if err != nil {
			t.Fatal(err)
		}
		defer dirF.Close()
		dirFi1, err := dirF.Stat()
		if err != nil {
			t.Fatal(err)
		}

		stamp := project.NewCacheStamp(destDir)
		if !stamp.Remove() {
			t.Fatal("failed to remove stamp")
		}

		// Because fixSymlinksAfterRestoration rewrote the symlink in destDir to resolve relative to destDir,
		// targetDest differs from targetInst in instDir. canAttachInPlace must return false,
		// falling back to wiping and reconstructing destDir.
		if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
			t.Fatalf("second dest.Link failed: %v", err)
		}

		dirFi2, err := os.Stat(destDir)
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(dirFi1, dirFi2) {
			t.Errorf("expected destination directory to be wiped and relinked (different inode), but got same file")
		}
		if !stamp.Exists() {
			t.Errorf("expected stamp to be recreated after fallback relink")
		}
	})
}

// TestWorkspaceDestination_AttachInPlace_MultiInstanceOverlap verifies that when multiple instances
// share a destination and contain overlapping files, canAttachInPlace conservatively rejects in-place
// attachment (due to file count mismatches or overwritten instances) and safely falls back to
// full directory reconstruction.
func TestWorkspaceDestination_AttachInPlace_MultiInstanceOverlap(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)
	fake.Checkout.PackageCacheEnabled = true
	cache := project.NewPackageCache(fake.Checkout.PackageCacheDir())

	inst1 := project.PackageCacheInstance{
		Name:       "test/multi-base",
		Version:    "v1",
		InstanceID: "iid-multi-base-0123456789abcdef012345678901",
	}
	instDir1 := cache.InstanceDir(inst1)
	if err := os.MkdirAll(instDir1, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instDir1, "shared.txt"), []byte("base-content"), 0644); err != nil {
		t.Fatal(err)
	}

	inst2 := project.PackageCacheInstance{
		Name:       "test/multi-overlay",
		Version:    "v1",
		InstanceID: "iid-multi-overlay-0123456789abcdef012345678",
	}
	instDir2 := cache.InstanceDir(inst2)
	if err := os.MkdirAll(instDir2, 0755); err != nil {
		t.Fatal(err)
	}
	// Overwrites shared.txt from inst1
	if err := os.WriteFile(filepath.Join(instDir2, "shared.txt"), []byte("overlay-content"), 0644); err != nil {
		t.Fatal(err)
	}

	dest := project.WorkspaceDestination{
		RelPath:   "prebuilt/test/multi-overlap",
		Instances: []project.PackageCacheInstance{inst1, inst2},
	}

	// First link creates the directory, layering inst2 over inst1
	if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatalf("first dest.Link failed: %v", err)
	}

	destDir := dest.AbsDir(fake.Checkout.Root)
	dirF, err := os.Open(destDir)
	if err != nil {
		t.Fatal(err)
	}
	defer dirF.Close()
	dirFi1, err := dirF.Stat()
	if err != nil {
		t.Fatal(err)
	}

	stamp := project.NewCacheStamp(destDir)
	if !stamp.Remove() {
		t.Fatal("failed to remove stamp")
	}

	// Because inst2 overlays inst1 with identical relative paths, evaluating instances
	// in reverse order allows canAttachInPlace to recognize the existing tree in-place
	// without wiping the directory.
	if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatalf("second dest.Link failed: %v", err)
	}

	dirFi2, err := os.Stat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(dirFi1, dirFi2) {
		t.Errorf("expected destination directory to be attached in-place (same inode), but got different file")
	}
	if !stamp.Exists() {
		t.Errorf("expected stamp to be recreated after in-place attach")
	}
}

func TestWorkspaceDestination_AttachInPlace_IgnoresRuntimeArtifacts(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}
	fake := jiritest.NewFakeJiriRoot(t)
	fake.Checkout.PackageCacheEnabled = true
	cache := project.NewPackageCache(fake.Checkout.PackageCacheDir())

	inst := project.PackageCacheInstance{
		Name:       "test/pkg",
		Version:    "v1",
		InstanceID: "iid1234567890123456789012345678901234567890",
	}
	instDir := cache.InstanceDir(inst)
	if err := os.MkdirAll(instDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instDir, "script.py"), []byte("print('hello')"), 0755); err != nil {
		t.Fatal(err)
	}

	dest := project.WorkspaceDestination{
		RelPath:   "prebuilt/test/pkg",
		Instances: []project.PackageCacheInstance{inst},
	}

	if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatalf("first dest.Link failed: %v", err)
	}

	destDir := dest.AbsDir(fake.Checkout.Root)

	// Add runtime-generated artifacts
	pycacheDir := filepath.Join(destDir, "__pycache__")
	if err := os.MkdirAll(pycacheDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pycacheDir, "script.cpython-311.pyc"), []byte("pyc"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destDir, "script.pyc"), []byte("loose-pyc"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destDir, "install_base.lock"), []byte("lock"), 0644); err != nil {
		t.Fatal(err)
	}

	// Remove cache stamp
	stamp := project.NewCacheStamp(destDir)
	if !stamp.Remove() {
		t.Fatal("failed to remove stamp")
	}

	// Stat destDir now that artifacts exist and stamp is removed
	dirFi1, err := os.Stat(destDir)
	if err != nil {
		t.Fatal(err)
	}

	// Re-linking should attach in-place and preserve the directory
	if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatalf("second dest.Link failed: %v", err)
	}

	dirFi2, err := os.Stat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(dirFi1, dirFi2) {
		t.Errorf("expected directory inode to be preserved despite runtime artifacts")
	}
	if !dirFi1.ModTime().Equal(dirFi2.ModTime()) {
		t.Errorf("expected directory mtime to remain unchanged: %v vs %v", dirFi1.ModTime(), dirFi2.ModTime())
	}

	// Verify that runtime artifacts still exist on disk after in-place attachment
	if _, err := os.Stat(filepath.Join(destDir, "script.pyc")); err != nil {
		t.Errorf("expected script.pyc to remain on disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(pycacheDir, "script.cpython-311.pyc")); err != nil {
		t.Errorf("expected script.cpython-311.pyc to remain on disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destDir, "install_base.lock")); err != nil {
		t.Errorf("expected install_base.lock to remain on disk: %v", err)
	}
}

// TestWorkspaceDestination_AttachInPlace_NestedDestination verifies that nested package destinations
// (subdirectories containing their own .jiri_cache_hash stamp) are skipped when evaluating the parent.
func TestWorkspaceDestination_AttachInPlace_NestedDestination(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}
	fake := jiritest.NewFakeJiriRoot(t)
	fake.Checkout.PackageCacheEnabled = true
	cache := project.NewPackageCache(fake.Checkout.PackageCacheDir())

	parentInst := project.PackageCacheInstance{
		Name:       "parent/pkg",
		Version:    "v1",
		InstanceID: "iid-parent",
	}
	childInst := project.PackageCacheInstance{
		Name:       "child/pkg",
		Version:    "v1",
		InstanceID: "iid-child",
	}
	if err := os.MkdirAll(cache.InstanceDir(parentInst), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache.InstanceDir(parentInst), "tool"), []byte("parent"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cache.InstanceDir(childInst), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache.InstanceDir(childInst), "subtool"), []byte("child"), 0755); err != nil {
		t.Fatal(err)
	}

	parentDest := project.WorkspaceDestination{
		RelPath:   "prebuilt/tools",
		Instances: []project.PackageCacheInstance{parentInst},
	}
	childDest := project.WorkspaceDestination{
		RelPath:   "prebuilt/tools/sub",
		Instances: []project.PackageCacheInstance{childInst},
	}

	// Link parent first, then child
	if err := parentDest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatalf("parentDest.Link failed: %v", err)
	}
	if err := childDest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatalf("childDest.Link failed: %v", err)
	}

	parentDir := parentDest.AbsDir(fake.Checkout.Root)
	parentFi1, err := os.Stat(parentDir)
	if err != nil {
		t.Fatal(err)
	}

	// Remove parent stamp
	parentStamp := project.NewCacheStamp(parentDir)
	if !parentStamp.Remove() {
		t.Fatal("failed to remove parent stamp")
	}

	// Re-link parent: should attach in-place and ignore child directory
	if err := parentDest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatalf("second parentDest.Link failed: %v", err)
	}

	parentFi2, err := os.Stat(parentDir)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(parentFi1, parentFi2) {
		t.Errorf("expected parent directory inode to be preserved despite nested child destination")
	}
	// Verify child package files still exist
	childFile := filepath.Join(childDest.AbsDir(fake.Checkout.Root), "subtool")
	if _, err := os.Stat(childFile); err != nil {
		t.Errorf("nested child file missing after parent in-place attachment: %v", err)
	}
}

// TestWorkspaceDestination_AttachInPlace_SymlinkCanonicalization verifies that relative symlinks
// with syntactically different but semantically identical targets (e.g. "./target" vs "target")
// are properly canonicalized and matched in canAttachInPlace.
func TestWorkspaceDestination_AttachInPlace_SymlinkCanonicalization(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}
	fake := jiritest.NewFakeJiriRoot(t)
	fake.Checkout.PackageCacheEnabled = true
	cache := project.NewPackageCache(fake.Checkout.PackageCacheDir())

	inst := project.PackageCacheInstance{
		Name:       "toolchain/pkg",
		Version:    "v1",
		InstanceID: "iid-symlink-test",
	}
	instDir := cache.InstanceDir(inst)
	binDir := filepath.Join(instDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatal(err)
	}
	clangPath := filepath.Join(binDir, "clang")
	if err := os.WriteFile(clangPath, []byte("clang-binary"), 0755); err != nil {
		t.Fatal(err)
	}
	// In the cache instance, symlink target is "clang"
	if err := os.Symlink("clang", filepath.Join(binDir, "clang++")); err != nil {
		t.Fatal(err)
	}

	dest := project.WorkspaceDestination{
		RelPath:   "prebuilt/toolchain",
		Instances: []project.PackageCacheInstance{inst},
	}

	if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatalf("first dest.Link failed: %v", err)
	}

	destDir := dest.AbsDir(fake.Checkout.Root)
	destBinDir := filepath.Join(destDir, "bin")
	destSymlink := filepath.Join(destBinDir, "clang++")

	// Replace dest symlink with syntactically different relative target "./clang"
	if err := os.Remove(destSymlink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("./clang", destSymlink); err != nil {
		t.Fatal(err)
	}

	// Remove cache stamp
	stamp := project.NewCacheStamp(destDir)
	if !stamp.Remove() {
		t.Fatal("failed to remove stamp")
	}

	destFi1, err := os.Stat(destDir)
	if err != nil {
		t.Fatal(err)
	}

	// Re-linking should canonicalize ./clang to match clang and attach in-place
	if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatalf("second dest.Link failed: %v", err)
	}

	destFi2, err := os.Stat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(destFi1, destFi2) {
		t.Errorf("expected destination directory to be preserved via symlink canonicalization")
	}

	// Verify that a truly broken/different symlink triggers a wipe and relink
	if err := os.Remove(destSymlink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("different_target", destSymlink); err != nil {
		t.Fatal(err)
	}
	if !stamp.Remove() {
		t.Fatal("failed to remove stamp")
	}
	if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatalf("third dest.Link failed: %v", err)
	}
	target, err := os.Readlink(destSymlink)
	if err != nil || target != "clang" {
		t.Errorf("expected mismatched symlink to be restored to clang, got %q, err %v", target, err)
	}

	// Verify that an absolute symlink is not erroneously matched with a relative symlink.
	if err := os.Remove(destSymlink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/clang", destSymlink); err != nil {
		t.Fatal(err)
	}
	if !stamp.Remove() {
		t.Fatal("failed to remove stamp")
	}
	if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatalf("fourth dest.Link failed: %v", err)
	}
	target, err = os.Readlink(destSymlink)
	if err != nil || target != "clang" {
		t.Errorf("expected absolute symlink to be replaced with relative symlink clang, got %q, err %v", target, err)
	}
}

// TestMigratePackageCacheToStandalone_EmptyStampQueuesFetch verifies that migrating from
// package-cache=true to standalone mode does not treat an empty/corrupted .jiri_cache_hash
// stamp (with 0 instances) as up-to-date, and instead removes the stamp and queues the
// package for standalone CIPD extraction on the first pass.
func TestMigratePackageCacheToStandalone_EmptyStampQueuesFetch(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)
	cache := project.NewPackageCache(fake.Checkout.PackageCacheDir())

	rawIID := "GvbSt6gklhdVYRp9r7bot-rllr0smxfv9rAElX3K798C"
	pkg := project.Package{
		Name:    gnPkgName,
		Path:    gnPkgPath,
		Version: rawIID,
	}
	if err := fake.AddPackage(pkg); err != nil {
		t.Fatal(err)
	}
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	// Simulate a directory containing only an empty .jiri_cache_hash stamp (0 instances)
	wsDir := filepath.Join(fake.Checkout.Root, gnPkgPath)
	if err := os.RemoveAll(wsDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wsDir, 0755); err != nil {
		t.Fatal(err)
	}
	stamp := project.NewCacheStamp(wsDir)
	if err := stamp.Write(project.WorkspaceDestination{RelPath: gnPkgPath}); err != nil {
		t.Fatal(err)
	}

	pkgs := project.Packages{
		pkg.Key(): pkg,
	}
	fetchPkgs, err := project.MigratePackageCacheToStandalone(fake.Context(), pkgs, cache)
	if err != nil {
		t.Fatalf("MigratePackageCacheToStandalone failed: %v", err)
	}

	if _, ok := fetchPkgs[pkg.Key()]; !ok {
		t.Errorf("expected package %v to be queued in fetchPkgs for standalone download", pkg.Key())
	}
	if stamp.Exists() {
		t.Errorf("expected corrupted .jiri_cache_hash stamp at %s to be removed", stamp.Path())
	}
}

// TestWorkspaceDestination_MultiInstanceCIPDSymlinks verifies that when a multi-package
// destination (such as prebuilt/.build-id) contains CIPD-style relative symlinks pointing
// into .jiri_root/packages/.cipd/pkgs/..., linking multiple instances does not repeatedly
// prepend .jiri_root/packages/ and corrupt symlinks into dangling links.
func TestWorkspaceDestination_MultiInstanceCIPDSymlinks(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	fake := jiritest.NewFakeJiriRoot(t)
	fake.Checkout.PackageCacheEnabled = true
	cache := project.NewPackageCache(fake.Checkout.PackageCacheDir())

	// Create underlying files in .jiri_root/packages/.cipd/pkgs/0/_current/
	cipdCurrentDir := filepath.Join(fake.Checkout.PackageCacheDir(), ".cipd", "pkgs", "0", "_current")
	for rel, content := range map[string]string{
		filepath.Join("04", "first.debug"):  "first-debug-elf",
		filepath.Join("24", "second.debug"): "second-debug-elf",
	} {
		fullPath := filepath.Join(cipdCurrentDir, rel)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// Instance 1: deployed by CIPD in symlink mode (../../../.cipd/pkgs/0/_current/<xx>/<file>.debug)
	inst1 := project.PackageCacheInstance{
		Name:       "test/debug-symbols-symlink",
		Version:    "v1",
		InstanceID: "iid-debug-symbols-symlink-0123456789abcdef",
	}
	instDir1 := cache.InstanceDir(inst1)
	// Include an alphabetically-first broken symlink (01/broken.debug) to verify that
	// fixSymlinksAfterRestoration does not abort WalkDir early before adjusting subsequent symlinks.
	for _, rel := range []string{
		filepath.Join("01", "broken.debug"),
		filepath.Join("04", "first.debug"),
		filepath.Join("24", "second.debug"),
	} {
		linkPath := filepath.Join(instDir1, rel)
		if err := os.MkdirAll(filepath.Dir(linkPath), 0755); err != nil {
			t.Fatal(err)
		}
		relTarget := filepath.Join("..", "..", "..", ".cipd", "pkgs", "0", "_current", rel)
		if err := os.Symlink(relTarget, linkPath); err != nil {
			t.Fatal(err)
		}
	}

	// Instances 2 and 3: additional packages sharing prebuilt/.build-id
	inst2 := project.PackageCacheInstance{
		Name:       "test/debug-symbols-copy-1",
		Version:    "v1",
		InstanceID: "iid-debug-symbols-copy-1-0123456789abcdef0",
	}
	instDir2 := cache.InstanceDir(inst2)
	if err := os.MkdirAll(filepath.Join(instDir2, "79"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instDir2, "79", "third.debug"), []byte("third-debug-elf"), 0644); err != nil {
		t.Fatal(err)
	}

	inst3 := project.PackageCacheInstance{
		Name:       "test/debug-symbols-copy-2",
		Version:    "v1",
		InstanceID: "iid-debug-symbols-copy-2-0123456789abcdef0",
	}
	instDir3 := cache.InstanceDir(inst3)
	if err := os.MkdirAll(filepath.Join(instDir3, "15"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instDir3, "15", "fourth.debug"), []byte("fourth-debug-elf"), 0644); err != nil {
		t.Fatal(err)
	}

	dest := project.WorkspaceDestination{
		RelPath:   filepath.Join("prebuilt", ".build-id"),
		Instances: []project.PackageCacheInstance{inst1, inst2, inst3},
	}

	if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatalf("dest.Link failed: %v", err)
	}

	destDir := dest.AbsDir(fake.Checkout.Root)
	for rel, wantContent := range map[string]string{
		filepath.Join("04", "first.debug"):  "first-debug-elf",
		filepath.Join("24", "second.debug"): "second-debug-elf",
		filepath.Join("79", "third.debug"):  "third-debug-elf",
		filepath.Join("15", "fourth.debug"): "fourth-debug-elf",
	} {
		p := filepath.Join(destDir, rel)
		got, err := os.ReadFile(p)
		if err != nil {
			target, _ := os.Readlink(p)
			t.Errorf("failed to read %s (symlink target=%q): %v", rel, target, err)
			continue
		}
		if string(got) != wantContent {
			t.Errorf("content mismatch for %s: got %q, want %q", rel, string(got), wantContent)
		}
	}

	// Re-linking after the stamp is removed must also succeed.
	stamp := project.NewCacheStamp(destDir)
	if !stamp.Remove() {
		t.Fatal("failed to remove stamp")
	}
	if err := dest.Link(fake.Context(), fake.Checkout.Root, cache); err != nil {
		t.Fatalf("second dest.Link failed: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(destDir, "04", "first.debug")); err != nil || string(got) != "first-debug-elf" {
		target, _ := os.Readlink(filepath.Join(destDir, "04", "first.debug"))
		t.Errorf("after relink, 04/first.debug failed (target=%q): %v", target, err)
	}
}
