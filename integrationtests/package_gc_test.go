// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package integrationtests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/project"
)

func TestPackageGC(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	// Setup remote repo with a package
	pkg := project.Package{
		Name:    "gn/gn/${platform}",
		Path:    "prebuilt/third_party/gn",
		Version: "git_revision:bdb0fd02324b120cacde634a9235405061c8ea06",
	}

	subprojRemoteDir := t.TempDir()
	setupGitRepo(t, subprojRemoteDir, map[string]any{
		"foo.txt": "subproj content",
	})

	remoteDir := t.TempDir()
	setupGitRepo(t, remoteDir, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest_dir",
					Remote: remoteDir,
				},
				{
					Name:   "subproj",
					Path:   "subproj_dir",
					Remote: subprojRemoteDir,
				},
			},
			Packages: []project.Package{pkg},
		},
	})

	// Initialize parent Jiri root and enable package cache
	root := t.TempDir()
	jiriRun := jiriInit(t, root)

	jiriRun("init", "-package-cache=true", "-enable-lockfile=false")

	jiriRun("import", "manifest", remoteDir)
	jiriRun("update")

	// Verify package was downloaded and hard-linked
	destDir := filepath.Join(root, "prebuilt/third_party/gn")
	fi, err := os.Lstat(destDir)
	if err != nil {
		t.Fatalf("Failed to stat prebuilt dest dir: %v", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		t.Fatalf("Expected directory at %s", destDir)
	}

	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	hashBytes, err := os.ReadFile(hashFile)
	if err != nil {
		t.Fatalf("Failed to read .jiri_cache_hash: %v", err)
	}
	hash := strings.TrimSpace(string(hashBytes))

	cacheDir := filepath.Join(root, jiri.RootMetaDir, "packages")
	activePkgCacheDir := filepath.Join(cacheDir, hash)
	if _, err := os.Stat(activePkgCacheDir); os.IsNotExist(err) {
		t.Fatalf("Active package cache dir %s does not exist", activePkgCacheDir)
	}

	// Create fake old and new unused packages in cache
	oldUnusedDir := filepath.Join(cacheDir, "oldhash")
	newUnusedDir := filepath.Join(cacheDir, "newhash")

	if err := os.MkdirAll(oldUnusedDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(newUnusedDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Set mtimes
	now := time.Now()
	oldTime := now.Add(-8 * 24 * time.Hour) // 8 days ago (>7 days)
	newTime := now.Add(-10 * time.Minute)   // 10 minutes ago (<7 days)

	if err := os.Chtimes(oldUnusedDir, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newUnusedDir, newTime, newTime); err != nil {
		t.Fatal(err)
	}

	// Run Jiri update with -gc
	jiriRun("update", "-gc")

	// Verify:
	// - oldUnusedDir should be deleted (since 8 days > 7 days threshold)
	if _, err := os.Stat(oldUnusedDir); !os.IsNotExist(err) {
		t.Errorf("Expected old unused cache dir to be deleted, but it still exists")
	}

	// - newUnusedDir should be kept (since 10 minutes < 7 days threshold)
	if _, err := os.Stat(newUnusedDir); os.IsNotExist(err) {
		t.Errorf("Expected new unused cache dir to be kept, but it was deleted")
	}

	// - activePkgCacheDir should be kept (since it is used)
	if _, err := os.Stat(activePkgCacheDir); os.IsNotExist(err) {
		t.Errorf("Expected active package cache dir to be kept, but it was deleted")
	}
}
