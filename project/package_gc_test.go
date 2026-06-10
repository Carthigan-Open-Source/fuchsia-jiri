// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.fuchsia.dev/jiri/jiritest"
	"go.fuchsia.dev/jiri/project"
)

func TestPackageGC(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	// Enable cache
	fake.X.PackageCacheEnabled = true
	cacheDir := fake.X.PackageCacheDir()

	// 1. Create cache packages
	// Structure: <cacheDir>/<hash>
	pkg1Old := filepath.Join(cacheDir, "hash1")  // Unused, old
	pkg2New := filepath.Join(cacheDir, "hash2")  // Unused, new
	pkg3Used := filepath.Join(cacheDir, "hash3") // Used, old
	pkg4Used := filepath.Join(cacheDir, "hash4") // Used, new

	for _, p := range []string{pkg1Old, pkg2New, pkg3Used, pkg4Used} {
		if err := os.MkdirAll(p, 0755); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Simulate worktrees
	// One active worktree "wt1"
	wtDir := filepath.Join(fake.X.Root, ".jiri_root", "worktrees", "wt1")
	if err := os.MkdirAll(wtDir, 0755); err != nil {
		t.Fatal(err)
	}

	// 3. Create active symlinks
	// In main tree (fake.X.Root), symlink to pkg3Used
	symlinkMain := filepath.Join(fake.X.Root, "prebuilt_main_link")
	if err := os.Symlink(pkg3Used, symlinkMain); err != nil {
		t.Fatal(err)
	}

	// In worktree (wtDir), symlink to pkg4Used
	symlinkWT := filepath.Join(wtDir, "prebuilt_wt_link")
	if err := os.Symlink(pkg4Used, symlinkWT); err != nil {
		t.Fatal(err)
	}

	// 4. Set mtimes
	now := time.Now()
	oldTime := now.Add(-2 * time.Hour)
	newTime := now

	if err := os.Chtimes(pkg1Old, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(pkg2New, newTime, newTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(pkg3Used, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(pkg4Used, newTime, newTime); err != nil {
		t.Fatal(err)
	}

	// 5. Run GC with threshold of 1 hour
	if err := project.PackageGC(fake.X, 1*time.Hour); err != nil {
		t.Fatalf("PackageGC failed: %v", err)
	}

	// 6. Verify existence
	checkExist := func(path string, shouldExist bool) {
		t.Helper()
		_, err := os.Stat(path)
		exists := !os.IsNotExist(err)
		if exists != shouldExist {
			t.Errorf("Path %s: exists=%t, want=%t", path, exists, shouldExist)
		}
	}

	// pkg1Old should be deleted
	checkExist(pkg1Old, false)

	// pkg2New should be preserved (since it's new)
	checkExist(pkg2New, true)

	// pkg3Used should be preserved (since it's used), even if old
	checkExist(pkg3Used, true)

	// pkg4Used should be preserved
	checkExist(pkg4Used, true)
}

func TestPackageGCExcludeDirs(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	// Enable cache
	fake.X.PackageCacheEnabled = true
	cacheDir := fake.X.PackageCacheDir()

	// Configure ExcludeDirs (including prebuilt which Jiri uses by default)
	fake.X.ExcludeDirs = []string{"out", "custom_build", "prebuilt"}

	// Create cache packages
	pkg1 := filepath.Join(cacheDir, "pkg1") // Referenced from excluded "out" -> should be deleted
	pkg2 := filepath.Join(cacheDir, "pkg2") // Referenced from excluded "custom_build" -> should be deleted
	pkg3 := filepath.Join(cacheDir, "pkg3") // Referenced from non-excluded "src" -> should be preserved
	pkg4 := filepath.Join(cacheDir, "pkg4") // Referenced from "prebuilt" -> should be preserved (prebuilt is filtered out from excludes)

	for _, p := range []string{pkg1, pkg2, pkg3, pkg4} {
		if err := os.MkdirAll(p, 0755); err != nil {
			t.Fatal(err)
		}
	}

	// Create project directories
	outDir := filepath.Join(fake.X.Root, "out")
	customBuildDir := filepath.Join(fake.X.Root, "custom_build")
	srcDir := filepath.Join(fake.X.Root, "src")
	prebuiltDir := filepath.Join(fake.X.Root, "prebuilt")

	for _, d := range []string{outDir, customBuildDir, srcDir, prebuiltDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}

	// Create symlinks
	if err := os.Symlink(pkg1, filepath.Join(outDir, "link1")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(pkg2, filepath.Join(customBuildDir, "link2")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(pkg3, filepath.Join(srcDir, "link3")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(pkg4, filepath.Join(prebuiltDir, "link4")); err != nil {
		t.Fatal(err)
	}

	// Set mtimes to be old (past the threshold)
	oldTime := time.Now().Add(-2 * time.Hour)
	for _, p := range []string{pkg1, pkg2, pkg3, pkg4} {
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	// Run GC with threshold of 1 hour
	if err := project.PackageGC(fake.X, 1*time.Hour); err != nil {
		t.Fatalf("PackageGC failed: %v", err)
	}

	// Verify existence
	checkExist := func(path string, shouldExist bool) {
		t.Helper()
		_, err := os.Stat(path)
		exists := !os.IsNotExist(err)
		if exists != shouldExist {
			t.Errorf("Path %s: exists=%t, want=%t", path, exists, shouldExist)
		}
	}

	checkExist(pkg1, false) // Excluded, so symlink not found, pkg deleted
	checkExist(pkg2, false) // Excluded, so symlink not found, pkg deleted
	checkExist(pkg3, true)  // Not excluded, symlink found, pkg preserved
	checkExist(pkg4, true)  // "prebuilt" is in ExcludeDirs but should be filtered out, so symlink found, pkg preserved
}
