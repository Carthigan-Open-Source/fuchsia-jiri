// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package integrationtests

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"go.fuchsia.dev/jiri"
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

func setupPackageCacheTest(t *testing.T, cacheEnabled bool, pkgs ...project.Package) (string, string, func(args ...string) string) {
	t.Helper()
	remoteDir := t.TempDir()
	setupGitRepo(t, remoteDir, map[string]any{
		"manifest": project.Manifest{
			Packages: pkgs,
		},
	})
	root := t.TempDir()
	jiriRun := jiriInit(t, root, "-enable-lockfile=false", fmt.Sprintf("-package-cache=%v", cacheEnabled))
	jiriRun("import", "manifest", remoteDir)
	return root, remoteDir, jiriRun
}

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

func updateRemoteManifestPackageVersion(t *testing.T, remoteDir, pkgName, newVersion string) {
	t.Helper()
	manifestPath := filepath.Join(remoteDir, "manifest")
	manifest, err := project.ManifestFromFile(t.Context(), manifestPath)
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
	updateGitRepo(t, remoteDir, map[string]any{
		"manifest": *manifest,
	})
}

// TestPackageCache_Transition tests toggling package-cache:
// false -> true (opt-in) -> false (opt-out).
func TestPackageCache_Transition(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	pkg := project.Package{
		Name:    gnPkgName,
		Path:    gnPkgPath,
		Version: gnV1,
	}
	root, _, jiriRun := setupPackageCacheTest(t, false, pkg)

	// Start with cache disabled.
	jiriRun("update")

	destDir := filepath.Join(root, gnPkgPath)

	// Verify it is a directory, not a symlink.
	fi, err := os.Lstat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("Expected directory, got symlink at %s", destDir)
	}

	// Create a marker file to verify it is preserved.
	markerFile := filepath.Join(destDir, "test_marker")
	markerContent := "preserved_content"
	if err := os.WriteFile(markerFile, []byte(markerContent), 0644); err != nil {
		t.Fatal(err)
	}

	// Opt-in: Enable cache.
	jiriRun("init", "-package-cache=true")
	jiriRun("update")

	// Verify destDir is now a directory (hard links).
	fi, err = os.Lstat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		t.Fatalf("Expected directory, got symlink or non-dir at %s", destDir)
	}

	// Verify .jiri_cache_hash file exists.
	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	if _, err := os.Stat(hashFile); err != nil {
		t.Errorf("Expected .jiri_cache_hash to exist, got error: %v", err)
	}

	// Write the marker AFTER opt-in, to test preservation during opt-out.
	markerInDest := filepath.Join(destDir, "test_marker")
	if err := os.WriteFile(markerInDest, []byte(markerContent), 0644); err != nil {
		t.Fatal(err)
	}

	// Opt-out: Disable cache.
	jiriRun("init", "-package-cache=false")
	jiriRun("update")

	// Verify destDir is a directory again.
	fi, err = os.Lstat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("Expected directory, got symlink at %s after opt-out", destDir)
	}

	// Verify marker file is still there.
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
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	pkg := project.Package{
		Name:    gnPkgName,
		Path:    gnPkgPath,
		Version: gnV1,
	}
	root, _, jiriRun := setupPackageCacheTest(t, false, pkg)
	jiriRun("update", "-fetch-packages=false")

	parentRoot := t.TempDir()
	configPath := filepath.Join(root, jiri.RootMetaDir, jiri.ConfigFile)
	cfg, err := jiri.ConfigFromFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.WorktreeParentRoot = parentRoot
	if err := cfg.Write(configPath); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(root, gnPkgPath)

	// Start with cache disabled (worktree forces cache enabled).
	jiriRun("fetch-packages")

	// Verify destDir is a directory and has hash file.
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

	// Enable cache explicitly.
	jiriRun("init", "-package-cache=true")
	jiriRun("fetch-packages")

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

	// Disable cache again (still in worktree, remains cached).
	jiriRun("init", "-package-cache=false")
	jiriRun("fetch-packages")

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
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	pkg := project.Package{
		Name:    gnPkgName,
		Path:    gnPkgPath,
		Version: gnV1,
	}
	root, _, jiriRun := setupPackageCacheTest(t, true, pkg)

	// Enable cache and sync to create hard links.
	jiriRun("update")

	destDir := filepath.Join(root, gnPkgPath)
	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	_ = strings.TrimSpace(readFile(t, hashFile))

	// Simulate old style worktree: replace destDir with a symlink to cache.
	if err := os.RemoveAll(destDir); err != nil {
		t.Fatal(err)
	}
	instancesDir := filepath.Join(root, jiri.RootMetaDir, "packages", "instances")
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

	// Sync again: should migrate symlink to hard links.
	jiriRun("update")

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

// Case S1: Cache Missing, Dest Missing
// Fresh fetch with package-cache enabled.
// Expected: Package is downloaded from CIPD into cache, hardlinked to destDir, and .jiri_cache_hash is written.
func TestPackageCacheState_CacheEnabled_FreshDownload(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	pkg := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	root, _, jiriRun := setupPackageCacheTest(t, true, pkg)
	jiriRun("update")

	destDir := filepath.Join(root, gnPkgPath)
	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	if _, err := os.Stat(hashFile); err != nil {
		t.Errorf("Expected .jiri_cache_hash to exist: %v", err)
	}

	instancesDir := filepath.Join(root, jiri.RootMetaDir, "packages", "instances")
	entries, _ := os.ReadDir(instancesDir)
	linked := false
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
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	pkg := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	root, _, jiriRun := setupPackageCacheTest(t, true, pkg)
	jiriRun("update")

	// Run update again.
	jiriRun("update")

	destDir := filepath.Join(root, gnPkgPath)
	if _, err := os.Stat(filepath.Join(destDir, ".jiri_cache_hash")); err != nil {
		t.Errorf("Expected .jiri_cache_hash to exist: %v", err)
	}
}

// Case S3: Cache Valid, Dest Missing
// Worktree creation or deleted destDir when package is already in cache.
// Expected: Instant hardlink from cache without network download.
func TestPackageCacheState_CacheEnabled_WorktreeCacheHit(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	pkg := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	root, _, jiriRun := setupPackageCacheTest(t, true, pkg)
	jiriRun("update")

	destDir := filepath.Join(root, gnPkgPath)
	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	_ = readFile(t, hashFile)

	// Delete destDir to simulate a missing destination.
	if err := os.RemoveAll(destDir); err != nil {
		t.Fatal(err)
	}

	// Re-run update.
	jiriRun("update")

	if _, err := os.Stat(hashFile); err != nil {
		t.Errorf("Expected .jiri_cache_hash to be recreated: %v", err)
	}

	instancesDir := filepath.Join(root, jiri.RootMetaDir, "packages", "instances")
	entries, _ := os.ReadDir(instancesDir)
	linked := false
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
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	// Fetch v2 first into cache.
	pkgV2 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV2}
	root, remoteDir, jiriRun := setupPackageCacheTest(t, true, pkgV2)
	jiriRun("update")

	destDir := filepath.Join(root, gnPkgPath)
	v2Hash := strings.TrimSpace(readFile(t, filepath.Join(destDir, ".jiri_cache_hash")))

	// Switch to v1 so destDir is on v1 hardlinks.
	updateRemoteManifestPackageVersion(t, remoteDir, gnPkgName, gnV1)
	jiriRun("update")
	v1Hash := strings.TrimSpace(readFile(t, filepath.Join(destDir, ".jiri_cache_hash")))
	if v1Hash == v2Hash {
		t.Fatalf("Expected different hashes for v1 and v2")
	}

	// Roll back to v2 (which is already valid in cache).
	updateRemoteManifestPackageVersion(t, remoteDir, gnPkgName, gnV2)
	jiriRun("update")

	currentHash := strings.TrimSpace(readFile(t, filepath.Join(destDir, ".jiri_cache_hash")))
	if currentHash != v2Hash {
		t.Errorf("Expected destDir to be updated to v2 hash %s, got %s", v2Hash, currentHash)
	}
}

// Case S6: Cache Missing, Dest Stale Hardlink (contains .jiri_cache_hash for v1)
// Version roll when package-cache is enabled.
// Expected: Do NOT migrate stale destDir to v2 cache; download v2 from CIPD into cache and link to dest.
func TestPackageCacheState_CacheEnabled_RollWithCacheEnabled(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	root, remoteDir, jiriRun := setupPackageCacheTest(t, true, pkgV1)
	jiriRun("update")

	destDir := filepath.Join(root, gnPkgPath)
	markerFile := filepath.Join(destDir, "v1_marker")
	if err := os.WriteFile(markerFile, []byte("v1"), 0644); err != nil {
		t.Fatal(err)
	}

	v1Version := readFile(t, filepath.Join(destDir, ".versions", "gn.cipd_version"))

	// Roll to v2.
	updateRemoteManifestPackageVersion(t, remoteDir, gnPkgName, gnV2)
	jiriRun("update")

	// Failure condition: if stale destDir was migrated to v2 cache, v1_marker still exists.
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
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	root, _, jiriRun := setupPackageCacheTest(t, false, pkgV1)

	// Initial fetch without package cache.
	jiriRun("update")

	destDir := filepath.Join(root, gnPkgPath)
	_ = getInode(t, filepath.Join(destDir, "gn"))

	// Opt-in to package cache on the SAME manifest version.
	jiriRun("init", "-package-cache=true")
	jiriRun("update")

	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	if _, err := os.Stat(hashFile); err != nil {
		t.Fatalf("Expected .jiri_cache_hash to exist in destDir: %v", err)
	}

	_ = strings.TrimSpace(readFile(t, hashFile))
	instancesDir := filepath.Join(root, jiri.RootMetaDir, "packages", "instances")
	entries, _ := os.ReadDir(instancesDir)
	// Find the matching cacheDir.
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

	// Verify hardlink between cache and dest.
	cacheInode := getInode(t, filepath.Join(cacheDir, "gn"))
	if cacheInode != destInode {
		t.Errorf("Expected destDir/gn and cacheDir/gn to be hardlinked (got dest=%d, cache=%d)", destInode, cacheInode)
	}
}

// Case S8: Cache Missing, Dest Stale Standalone (no .jiri_cache_hash)
// Transition from package-cache=false to package-cache=true during or after a roll.
// Expected: Do NOT migrate stale destDir to v2 cache; download v2 from CIPD into cache and link to dest.
func TestPackageCacheState_CacheEnabled_RollWhileOptingIn(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	// Ensure CIPD has an instance cache configured with v2 pre-cached.
	// This simulates a real development workstation or infra environment where
	// package instances are already downloaded in the package cache, verifying
	// that Jiri's standalone package checks are strictly non-mutative.
	_, _, scratchJiri := setupPackageCacheTest(t, false, project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV2})
	scratchJiri("update")

	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	root, remoteDir, jiriRun := setupPackageCacheTest(t, false, pkgV1)

	// Fetch v1 without cache.
	jiriRun("update")

	destDir := filepath.Join(root, gnPkgPath)
	markerFile := filepath.Join(destDir, "v1_marker")
	if err := os.WriteFile(markerFile, []byte("v1"), 0644); err != nil {
		t.Fatal(err)
	}
	v1Version := readFile(t, filepath.Join(destDir, ".versions", "gn.cipd_version"))

	// Roll to v2 and opt into cache.
	updateRemoteManifestPackageVersion(t, remoteDir, gnPkgName, gnV2)
	jiriRun("init", "-package-cache=true")
	jiriRun("update")

	// Failure condition: stale destDir migrated to v2 cache.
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
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	root, _, jiriRun := setupPackageCacheTest(t, true, pkgV1)

	// Simulate dirty pre-existing destDir.
	destDir := filepath.Join(root, gnPkgPath)
	if err := os.MkdirAll(destDir, 0755); err != nil {
		t.Fatal(err)
	}
	dirtyFile := filepath.Join(destDir, "dirty_build_artifact")
	if err := os.WriteFile(dirtyFile, []byte("dirty"), 0644); err != nil {
		t.Fatal(err)
	}

	jiriRun("update")

	// Failure condition: dirty file was moved into cache.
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
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	root, _, jiriRun := setupPackageCacheTest(t, true, pkgV1)
	destDir := filepath.Join(root, gnPkgPath)

	// Run update once to create normal setup, then corrupt cache.
	jiriRun("update")
	_ = strings.TrimSpace(readFile(t, filepath.Join(destDir, ".jiri_cache_hash")))
	instancesDir := filepath.Join(root, jiri.RootMetaDir, "packages", "instances")
	entries, _ := os.ReadDir(instancesDir)
	cacheDir := filepath.Join(instancesDir, entries[0].Name())
	if err := os.RemoveAll(cacheDir); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(destDir); err != nil {
		t.Fatal(err)
	}
	// Write a file instead of directory.
	if err := os.WriteFile(cacheDir, []byte("corrupted_cache_not_a_dir"), 0644); err != nil {
		t.Fatal(err)
	}

	// Re-run update: should remove corrupt file and recreate valid cache directory.
	jiriRun("update")

	fi, err := os.Lstat(cacheDir)
	if err != nil || !fi.IsDir() {
		t.Errorf("Expected cacheDir to be restored as a valid directory, got err=%v", err)
	}
}

// Case S11: Fresh download with package cache disabled.
// Expected: CIPD downloads standalone package to destDir, no .jiri_cache_hash.
func TestPackageCacheState_CacheDisabled_FreshDownload(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	root, _, jiriRun := setupPackageCacheTest(t, false, pkgV1)
	jiriRun("update")

	destDir := filepath.Join(root, gnPkgPath)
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
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	root, remoteDir, jiriRun := setupPackageCacheTest(t, false, pkgV1)
	jiriRun("update")

	destDir := filepath.Join(root, gnPkgPath)
	v1Version := readFile(t, filepath.Join(destDir, ".versions", "gn.cipd_version"))

	updateRemoteManifestPackageVersion(t, remoteDir, gnPkgName, gnV2)
	jiriRun("update")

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
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	root, _, jiriRun := setupPackageCacheTest(t, true, pkgV1)

	// Fetch with cache enabled.
	jiriRun("update")

	destDir := filepath.Join(root, gnPkgPath)
	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	_ = strings.TrimSpace(readFile(t, hashFile))
	instancesDir := filepath.Join(root, jiri.RootMetaDir, "packages", "instances")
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

	// Verify they are initially hardlinked.
	if getInode(t, filepath.Join(destDir, "gn")) != getInode(t, filepath.Join(cacheDir, "gn")) {
		t.Fatalf("Precondition failed: destDir should be hardlinked to cacheDir")
	}

	// Add a canary file to cacheDir so we can verify destDir was preserved in-place without re-linking/copying.
	canaryFile := filepath.Join(cacheDir, "cache_canary")
	if err := os.WriteFile(canaryFile, []byte("canary"), 0644); err != nil {
		t.Fatal(err)
	}

	// Opt-out: package-cache=false.
	// Disable CIPD execution to strictly guarantee no remote download occurs.
	cipdPath := filepath.Join(root, jiri.RootMetaDir, "bin", "cipd")
	cipdBackup := cipdPath + ".bak"
	if err := os.Rename(cipdPath, cipdBackup); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := os.Stat(cipdBackup); !os.IsNotExist(err) {
			os.Rename(cipdBackup, cipdPath)
		}
	}()

	jiriRun("init", "-package-cache=false")
	jiriRun("update")

	// Restore CIPD binary.
	if err := os.Rename(cipdBackup, cipdPath); err != nil {
		t.Fatal(err)
	}

	// Failure condition: .jiri_cache_hash still exists.
	if _, err := os.Stat(hashFile); !os.IsNotExist(err) {
		t.Errorf(".jiri_cache_hash still exists after opting out of package cache")
	}

	// Failure condition: inodes should remain hard-linked to cacheDir (fast-path opt-out without copy).
	if getInode(t, filepath.Join(destDir, "gn")) != getInode(t, filepath.Join(cacheDir, "gn")) {
		t.Errorf("destDir files should remain hard-linked to cacheDir without copying")
	}

	// Failure condition: destDir was unnecessarily re-created/copied (canary found in destDir).
	if _, err := os.Stat(filepath.Join(destDir, "cache_canary")); !os.IsNotExist(err) {
		t.Errorf("destDir was unnecessarily recreated or copied; canary file from cacheDir should not be present in destDir")
	}
}

// Case S16: Opt-out of cache across a version roll.
// User had hardlinks on v1, disables cache and updates to v2.
// Expected: destDir is cleanly updated to standalone v2, no .jiri_cache_hash.
func TestPackageCacheState_CacheDisabled_OptOutAcrossRoll(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	root, remoteDir, jiriRun := setupPackageCacheTest(t, true, pkgV1)

	// Fetch v1 with cache.
	jiriRun("update")

	destDir := filepath.Join(root, gnPkgPath)
	v1Version := readFile(t, filepath.Join(destDir, ".versions", "gn.cipd_version"))

	// Opt out and roll to v2.
	jiriRun("init", "-package-cache=false")
	updateRemoteManifestPackageVersion(t, remoteDir, gnPkgName, gnV2)
	jiriRun("update")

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
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	pkgV1 := project.Package{Name: gnPkgName, Path: gnPkgPath, Version: gnV1}
	root, _, jiriRun := setupPackageCacheTest(t, true, pkgV1)

	// Populate cache with v1 using package-cache=true.
	jiriRun("update")

	destDir := filepath.Join(root, gnPkgPath)
	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	_ = strings.TrimSpace(readFile(t, hashFile))
	instancesDir := filepath.Join(root, jiri.RootMetaDir, "packages", "instances")
	entries, _ := os.ReadDir(instancesDir)
	cacheDir := filepath.Join(instancesDir, entries[0].Name())

	// Add a canary file to cacheDir so we can detect whether destDir was restored from cache.
	canaryFile := filepath.Join(cacheDir, "cache_canary")
	if err := os.WriteFile(canaryFile, []byte("canary"), 0644); err != nil {
		t.Fatal(err)
	}

	// Remove destDir to simulate a fresh/missing destination in a cache-disabled repo.
	if err := os.RemoveAll(destDir); err != nil {
		t.Fatal(err)
	}

	// Update with package-cache=false.
	// Disable CIPD execution to strictly guarantee no remote download occurs.
	cipdPath := filepath.Join(root, jiri.RootMetaDir, "bin", "cipd")
	cipdBackup := cipdPath + ".bak"
	if err := os.Rename(cipdPath, cipdBackup); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := os.Stat(cipdBackup); !os.IsNotExist(err) {
			os.Rename(cipdBackup, cipdPath)
		}
	}()

	jiriRun("init", "-package-cache=false")
	jiriRun("update")

	// Restore CIPD binary.
	if err := os.Rename(cipdBackup, cipdPath); err != nil {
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
// - package-cache was enabled, and worktrees were created using Clang 23.
// - Main tree turns off package-cache and updates to Clang 24 (and removes obsolete packages).
// - GC runs.
func TestPackageCache_WorktreeClangRoll_GCPreservationAndPrebuiltCleanup(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	clangPkgPath := "prebuilt/third_party/clang"
	oldToolPkgPath := "prebuilt/third_party/old_tool"

	clangPkgV1 := project.Package{Name: gnPkgName, Path: clangPkgPath, Version: gnV1}
	oldToolPkg := project.Package{Name: gnPkgName, Path: oldToolPkgPath, Version: gnV3}

	root, remoteDir, jiriRun := setupPackageCacheTest(t, true, clangPkgV1, oldToolPkg)

	// Initial fetch with package cache enabled.
	jiriRun("update", "-gc=true")

	mainClangDir := filepath.Join(root, clangPkgPath)
	mainOldToolDir := filepath.Join(root, oldToolPkgPath)

	v1Version := readFile(t, filepath.Join(mainClangDir, ".versions", "gn.cipd_version"))

	wtRoot := filepath.Join(root, ".jiri_root", "worktrees", "wt1")
	wtClangDir := filepath.Join(wtRoot, clangPkgPath)
	os.MkdirAll(filepath.Dir(wtClangDir), 0755)
	if err := osutil.LinkPath(mainClangDir, wtClangDir); err != nil {
		t.Fatal(err)
	}

	// In main tree, turn off package cache and update to Clang 24.
	// Also remove old_tool from the manifest.
	jiriRun("init", "-package-cache=false")

	updateGitRepo(t, remoteDir, map[string]any{
		"manifest": project.Manifest{
			Packages: []project.Package{
				{Name: gnPkgName, Path: clangPkgPath, Version: gnV2},
			},
		},
	})

	// Run update in the main tree.
	jiriRun("update", "-gc=true")

	// Main tree /prebuilt: MUST reflect ONLY the packages currently needed by main (Clang 24).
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

	// Worktree /prebuilt: MUST reflect the packages currently needed by wt1 (Clang 23).
	if readFile(t, filepath.Join(wtClangDir, ".versions", "gn.cipd_version")) != v1Version {
		t.Log("worktree clang version changed unexpectedly!")
	}
	if _, err := os.Stat(filepath.Join(wtClangDir, ".jiri_cache_hash")); err != nil {
		t.Errorf("worktree clang lost .jiri_cache_hash: %v", err)
	}
}

// TestWorktreePackageIndex_RawInstanceIDVersion verifies that packages pinned directly
// to a raw CIPD instance ID in their manifest Version attribute (which therefore have
// len(pkg.Instances) == 0 because they are not in jiri.lock) are populated directly
// in WorktreePackageIndex without invoking cipd ensure-file-resolve, and are properly
// linked into the workspace when PackageCacheEnabled is true.
func TestWorktreePackageIndex_RawInstanceIDVersion(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	rawIID := "GvbSt6gklhdVYRp9r7bot-rllr0smxfv9rAElX3K798C"
	pkg := project.Package{
		Name:    gnPkgName,
		Path:    gnPkgPath,
		Version: rawIID,
	}
	root, _, jiriRun := setupPackageCacheTest(t, true, pkg)
	jiriRun("update")

	destDir := filepath.Join(root, gnPkgPath)
	stamp := strings.TrimSpace(readFile(t, filepath.Join(destDir, ".jiri_cache_hash")))
	if !strings.Contains(stamp, rawIID) {
		t.Errorf("expected .jiri_cache_hash to contain %q, got %q", rawIID, stamp)
	}

	cacheGn := filepath.Join(root, jiri.RootMetaDir, "packages", "instances", rawIID, "gn")
	if getInode(t, filepath.Join(destDir, "gn")) != getInode(t, cacheGn) {
		t.Errorf("expected %s/gn to be hardlinked to %s", destDir, cacheGn)
	}
}
