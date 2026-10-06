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

func TestCleanMainTree(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	numProjects := 1
	localProjects := createProjects(t, fake, numProjects)
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	for _, lp := range localProjects {
		setDummyUser(t, jiri.WithX(t.Context(), fake.X), lp.Path)
	}

	// Create some untracked files and modifications in the main tree project.
	projPath := localProjects[0].Path
	untrackedFile := filepath.Join(projPath, "untracked")
	if err := os.WriteFile(untrackedFile, []byte("untracked"), 0644); err != nil {
		t.Fatal(err)
	}

	writeFile(t, jiri.WithX(t.Context(), fake.X), fake.Projects[localProjects[0].Name], "tracked_file", "initial")
	writeFile(t, jiri.WithX(t.Context(), fake.X), fake.Projects[localProjects[0].Name], ".gitignore", "ignored_file\n")
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	trackedFile := filepath.Join(projPath, "tracked_file")
	if err := os.WriteFile(trackedFile, []byte("modified"), 0644); err != nil {
		t.Fatal(err)
	}

	ignoredFile := filepath.Join(projPath, "ignored_file")
	if err := os.WriteFile(ignoredFile, []byte("ignored"), 0644); err != nil {
		t.Fatal(err)
	}

	content, _ := os.ReadFile(trackedFile)
	if string(content) != "modified" {
		t.Fatalf("Expected modified content")
	}

	cmd := &cleanCmd{}
	// Run clean on the main tree (passing empty args, which defaults to fake.X.Root)
	if err := cmd.run(jiri.WithX(t.Context(), fake.X), []string{}); err != nil {
		t.Fatalf("clean failed: %v", err)
	}

	if _, err := os.Stat(untrackedFile); !os.IsNotExist(err) {
		t.Errorf("Expected untracked file to be deleted")
	}

	if _, err := os.Stat(ignoredFile); os.IsNotExist(err) {
		t.Errorf("Expected ignored file to be preserved")
	}

	content, err := os.ReadFile(trackedFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "initial" {
		t.Errorf("Expected tracked file to be reverted to 'initial', got %q", string(content))
	}
}

func TestCleanWorktree(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	numProjects := 1
	localProjects := createProjects(t, fake, numProjects)
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	for _, lp := range localProjects {
		setDummyUser(t, jiri.WithX(t.Context(), fake.X), lp.Path)
	}

	wtDir := filepath.Join(t.TempDir(), "wt")

	addCmd := &worktreeAddCmd{}
	if err := addCmd.run(jiri.WithX(t.Context(), fake.X), []string{wtDir}); err != nil {
		t.Fatalf("worktree add failed: %v", err)
	}

	wtProjPath := filepath.Join(wtDir, "path-0")

	// Create some untracked files and modifications in the worktree.
	untrackedFile := filepath.Join(wtProjPath, "untracked")
	if err := os.WriteFile(untrackedFile, []byte("untracked"), 0644); err != nil {
		t.Fatal(err)
	}

	writeFile(t, jiri.WithX(t.Context(), fake.X), fake.Projects[localProjects[0].Name], "tracked_file", "initial")
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}
	syncCmd := &worktreeSyncCmd{}
	if err := syncCmd.run(jiri.WithX(t.Context(), fake.X), []string{wtDir}); err != nil {
		t.Fatal(err)
	}

	wtTrackedFile := filepath.Join(wtProjPath, "tracked_file")
	if err := os.WriteFile(wtTrackedFile, []byte("modified"), 0644); err != nil {
		t.Fatal(err)
	}

	content, _ := os.ReadFile(wtTrackedFile)
	if string(content) != "modified" {
		t.Fatalf("Expected modified content")
	}

	cmd := &cleanCmd{}
	// Run clean on the worktree
	if err := cmd.run(jiri.WithX(t.Context(), fake.X), []string{wtDir}); err != nil {
		t.Fatalf("clean failed: %v", err)
	}

	if _, err := os.Stat(untrackedFile); !os.IsNotExist(err) {
		t.Errorf("Expected untracked file to be deleted")
	}

	content, err := os.ReadFile(wtTrackedFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "initial" {
		t.Errorf("Expected tracked file to be reverted to 'initial', got %q", string(content))
	}
}
