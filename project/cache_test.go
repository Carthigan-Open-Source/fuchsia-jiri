// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project_test

import (
	"os"
	"path/filepath"
	"testing"

	"go.fuchsia.dev/jiri/jiritest"
	"go.fuchsia.dev/jiri/project"
)

func TestRestorePackageFromCache(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	pkg := project.Package{
		Name:    "test/pkg",
		Path:    "prebuilt/test",
		Version: "v1",
	}

	destRelPath, err := pkg.ResolvePath()
	if err != nil {
		t.Fatal(err)
	}
	destDir := filepath.Join(fake.X.Root, destRelPath)

	groups := map[string][]project.Package{
		destRelPath: {pkg},
	}
	hash := project.InternalComputeGroupHash(groups[destRelPath])
	cacheDir := filepath.Join(fake.X.PackageCacheDir(), hash)

	// Case: Destination is not a symlink.
	t.Run("NotASymlink", func(t *testing.T) {
		if err := os.MkdirAll(destDir, 0755); err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(destDir)

		testFile := filepath.Join(destDir, "file")
		if err := os.WriteFile(testFile, []byte("content"), 0644); err != nil {
			t.Fatal(err)
		}

		if err := project.InternalRestorePackageFromCache(fake.X, pkg, groups); err != nil {
			t.Errorf("expected no error, got %v", err)
		}

		// Verify destDir is still a directory and file exists.
		fi, err := os.Lstat(destDir)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			t.Error("expected directory, got symlink")
		}
		if _, err := os.Stat(testFile); err != nil {
			t.Errorf("expected file to exist, got %v", err)
		}
	})

	// Case: Destination is a symlink, cache exists, restore successful.
	t.Run("SymlinkAndCacheExists", func(t *testing.T) {
		if err := os.MkdirAll(cacheDir, 0755); err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(cacheDir)

		cachedFile := filepath.Join(cacheDir, "cached_file")
		if err := os.WriteFile(cachedFile, []byte("cached_content"), 0644); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink(cacheDir, destDir); err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(destDir)

		if err := project.InternalRestorePackageFromCache(fake.X, pkg, groups); err != nil {
			t.Errorf("expected no error, got %v", err)
		}

		// Verify destDir is now a real directory (not a symlink) and has the cached file.
		fi, err := os.Lstat(destDir)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			t.Error("expected directory after restore, got symlink")
		}
		gotContent, err := os.ReadFile(filepath.Join(destDir, "cached_file"))
		if err != nil {
			t.Fatal(err)
		}
		if string(gotContent) != "cached_content" {
			t.Errorf("expected cached_content, got %q", string(gotContent))
		}
	})

	// Case: Destination is a symlink, but cache does not exist.
	t.Run("SymlinkAndNoCache", func(t *testing.T) {
		// Ensure cache dir does not exist
		if err := os.RemoveAll(cacheDir); err != nil {
			t.Fatal(err)
		}

		// Create destDir as a symlink to a non-existent cacheDir
		if err := os.Symlink(cacheDir, destDir); err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(destDir)

		if err := project.InternalRestorePackageFromCache(fake.X, pkg, groups); err != nil {
			t.Errorf("expected no error, got %v", err)
		}

		// Verify destDir (the symlink) is removed so that CIPD can download it.
		_, err := os.Lstat(destDir)
		if !os.IsNotExist(err) {
			t.Errorf("expected destDir to be removed, got err: %v", err)
		}
	})
}
