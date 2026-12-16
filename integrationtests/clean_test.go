// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package integrationtests

import (
	"path/filepath"
	"testing"

	"go.fuchsia.dev/jiri/project"
)

func TestCleanMainTree(t *testing.T) {
	t.Parallel()

	remoteDir := t.TempDir()
	setupGitRepo(t, remoteDir, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest_dir",
					Remote: remoteDir,
				},
			},
		},
		"tracked_file": "initial",
		".gitignore":   "ignored_file\n",
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", remoteDir)
	jiri("update")

	projPath := filepath.Join(root, "manifest_dir")
	untrackedFile := filepath.Join(projPath, "untracked")
	writeFile(t, untrackedFile, "untracked")

	trackedFile := filepath.Join(projPath, "tracked_file")
	writeFile(t, trackedFile, "modified")

	ignoredFile := filepath.Join(projPath, "ignored_file")
	writeFile(t, ignoredFile, "ignored")

	if got := readFile(t, trackedFile); got != "modified" {
		t.Fatalf("Expected modified content, got %q", got)
	}

	jiri("clean")

	if fileExists(t, untrackedFile) {
		t.Errorf("Expected untracked file to be deleted")
	}

	if !fileExists(t, ignoredFile) {
		t.Errorf("Expected ignored file to be preserved")
	}

	if got := readFile(t, trackedFile); got != "initial" {
		t.Errorf("Expected tracked file to be reverted to 'initial', got %q", got)
	}
}

func TestCleanWorktree(t *testing.T) {
	t.Parallel()

	remoteDir := t.TempDir()
	setupGitRepo(t, remoteDir, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "path-0",
					Remote: remoteDir,
				},
			},
		},
		"tracked_file": "initial",
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", remoteDir)
	jiri("update")

	wtDir := filepath.Join(t.TempDir(), "wt")
	jiri("worktree", "add", wtDir)

	wtProjPath := filepath.Join(wtDir, "path-0")
	untrackedFile := filepath.Join(wtProjPath, "untracked")
	writeFile(t, untrackedFile, "untracked")

	wtTrackedFile := filepath.Join(wtProjPath, "tracked_file")
	writeFile(t, wtTrackedFile, "modified")

	if got := readFile(t, wtTrackedFile); got != "modified" {
		t.Fatalf("Expected modified content, got %q", got)
	}

	jiri("clean", wtDir)

	if fileExists(t, untrackedFile) {
		t.Errorf("Expected untracked file to be deleted")
	}

	if got := readFile(t, wtTrackedFile); got != "initial" {
		t.Errorf("Expected tracked file to be reverted to 'initial', got %q", got)
	}
}
