// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/gitutil"
	"go.fuchsia.dev/jiri/jiritest"
	"go.fuchsia.dev/jiri/tool"
)

func TestWorktreeAdd(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	// Add a project.
	numProjects := 1
	localProjects := createProjects(t, fake, numProjects)
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	for _, lp := range localProjects {
		setDummyUser(t, fake.X, lp.Path)
	}

	// Target worktree path.
	wtDir := filepath.Join(t.TempDir(), "wt")

	cmd := &worktreeAddCmd{}

	if err := cmd.run(fake.X, []string{wtDir}); err != nil {
		t.Fatalf("worktree add failed: %v", err)
	}

	// Verify worktree Jiri root.
	wtJiriRoot := filepath.Join(wtDir, ".jiri_root")
	if _, err := os.Stat(wtJiriRoot); os.IsNotExist(err) {
		t.Fatalf("Worktree Jiri root %s does not exist", wtJiriRoot)
	}

	// Verify bin symlink.
	wtBinDir := filepath.Join(wtJiriRoot, "bin")
	fi, err := os.Lstat(wtBinDir)
	if err != nil {
		t.Fatalf("Lstat failed for %s: %v", wtBinDir, err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("Expected %s to be a symlink", wtBinDir)
	}

	// Verify config file.
	wtConfigFile := filepath.Join(wtJiriRoot, "config")
	if _, err := os.Stat(wtConfigFile); os.IsNotExist(err) {
		t.Errorf("Config file %s does not exist", wtConfigFile)
	}
	cfg, err := jiri.ConfigFromFile(wtConfigFile)
	if err != nil {
		t.Fatalf("ConfigFromFile failed: %v", err)
	}
	if cfg.WorktreeParentRoot != fake.X.Root {
		t.Errorf("Expected WorktreeParentRoot %q, got %q", fake.X.Root, cfg.WorktreeParentRoot)
	}

	// Verify project worktree was created.
	wtProjPath := filepath.Join(wtDir, "path-0")
	if _, err := os.Stat(wtProjPath); os.IsNotExist(err) {
		t.Fatalf("Worktree project path %s does not exist", wtProjPath)
	}

	// Verify .git is a regular file.
	wtProjGit := filepath.Join(wtProjPath, ".git")
	fi, err = os.Lstat(wtProjGit)
	if err != nil {
		t.Fatalf("Lstat failed for %s: %v", wtProjGit, err)
	}
	if fi.Mode().IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		t.Errorf("Expected %s to be a regular file, got mode %v", wtProjGit, fi.Mode())
	}

	// Verify we can run git commands in worktree project.
	gWt := gitutil.New(fake.X, gitutil.RootDirOpt(wtProjPath))
	if _, err := gWt.CurrentRevision(); err != nil {
		t.Errorf("Failed to run git command in worktree: %v", err)
	}
}

func TestWorktreeSync(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	numProjects := 1
	localProjects := createProjects(t, fake, numProjects)
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	for _, lp := range localProjects {
		setDummyUser(t, fake.X, lp.Path)
	}

	wtDir := filepath.Join(t.TempDir(), "wt")

	addCmd := &worktreeAddCmd{}
	if err := addCmd.run(fake.X, []string{wtDir}); err != nil {
		t.Fatalf("worktree add failed: %v", err)
	}

	// Now modify the project in the parent.
	writeFile(t, fake.X, fake.Projects[localProjects[0].Name], "file_new", "new content")

	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	gMain := gitutil.New(fake.X, gitutil.RootDirOpt(localProjects[0].Path))
	parentRev, err := gMain.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}

	wtProjPath := filepath.Join(wtDir, "path-0")
	gWt := gitutil.New(fake.X, gitutil.RootDirOpt(wtProjPath))
	wtRevBefore, err := gWt.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}
	if wtRevBefore == parentRev {
		t.Fatalf("Worktree should not be synced yet")
	}

	syncCmd := &worktreeSyncCmd{}
	if err := syncCmd.run(fake.X, []string{wtDir}); err != nil {
		t.Fatalf("worktree sync failed: %v", err)
	}

	wtRevAfter, err := gWt.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}
	if wtRevAfter != parentRev {
		t.Errorf("Expected worktree rev %q, got %q", parentRev, wtRevAfter)
	}
}

func TestWorktreeRemove(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	numProjects := 1
	localProjects := createProjects(t, fake, numProjects)
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	for _, lp := range localProjects {
		setDummyUser(t, fake.X, lp.Path)
	}

	wtDir := filepath.Join(t.TempDir(), "wt")

	addCmd := &worktreeAddCmd{}
	if err := addCmd.run(fake.X, []string{wtDir}); err != nil {
		t.Fatalf("worktree add failed: %v", err)
	}

	if _, err := os.Stat(wtDir); os.IsNotExist(err) {
		t.Fatalf("Worktree directory %s does not exist", wtDir)
	}

	removeCmd := &worktreeRemoveCmd{}
	if err := removeCmd.run(fake.X, []string{wtDir}); err != nil {
		t.Fatalf("worktree remove failed: %v", err)
	}

	if _, err := os.Stat(wtDir); !os.IsNotExist(err) {
		t.Errorf("Worktree directory %s still exists after removal", wtDir)
	}

	cmd := exec.Command("git", "worktree", "list")
	cmd.Dir = localProjects[0].Path
	outBytes, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	out := strings.Split(string(outBytes), "\n")
	for _, line := range out {
		if strings.HasPrefix(line, wtDir) {
			t.Errorf("Worktree %s still listed in parent git worktree list: %s", wtDir, line)
		}
	}
}

func TestWorktreeList(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	numProjects := 1
	localProjects := createProjects(t, fake, numProjects)
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	for _, lp := range localProjects {
		setDummyUser(t, fake.X, lp.Path)
	}

	addCmd := &worktreeAddCmd{}

	tempDir := t.TempDir()
	wtDir1 := filepath.Join(tempDir, "wt1")
	wtDir2 := filepath.Join(tempDir, "wt2")

	// Add first worktree
	if err := addCmd.run(fake.X, []string{wtDir1}); err != nil {
		t.Fatalf("worktree add failed: %v", err)
	}

	// Add second worktree
	if err := addCmd.run(fake.X, []string{wtDir2}); err != nil {
		t.Fatalf("worktree add failed: %v", err)
	}

	expectedPaths := []string{wtDir1, wtDir2}

	var stdout bytes.Buffer
	jirix := fake.X.Clone(tool.ContextOpts{Stdout: &stdout})

	listCmd := &worktreeListCmd{}
	if err := listCmd.run(jirix, []string{}); err != nil {
		t.Fatalf("worktree list failed: %v", err)
	}

	output := strings.TrimSpace(stdout.String())
	lines := strings.Split(output, "\n")

	if len(lines) != 2 {
		t.Fatalf("Expected 2 lines of output, got %d:\n%s", len(lines), output)
	}

	for i, path := range expectedPaths {
		if lines[i] != path {
			t.Errorf("Expected line %d to be %q, got %q", i, path, lines[i])
		}
	}
}

func TestWorktreeRemoveGC(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	numProjects := 1
	localProjects := createProjects(t, fake, numProjects)
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	for _, lp := range localProjects {
		setDummyUser(t, fake.X, lp.Path)
	}

	wtDir := filepath.Join(t.TempDir(), "wt")

	addCmd := &worktreeAddCmd{}
	if err := addCmd.run(fake.X, []string{wtDir}); err != nil {
		t.Fatalf("worktree add failed: %v", err)
	}

	// Enable cache
	fake.X.PackageCacheEnabled = true
	cacheDir := fake.X.PackageCacheDir()

	// Create a fake package in cache
	pkgDir := filepath.Join(cacheDir, "hashbar")
	if err := os.MkdirAll(pkgDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Set its mtime to 8 days ago (more than 7 days default threshold)
	oldTime := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(pkgDir, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// Verify it exists before remove
	if _, err := os.Stat(pkgDir); os.IsNotExist(err) {
		t.Fatalf("Fake package dir does not exist before remove")
	}

	removeCmd := &worktreeRemoveCmd{}
	if err := removeCmd.run(fake.X, []string{wtDir}); err != nil {
		t.Fatalf("worktree remove failed: %v", err)
	}

	// Verify the package is deleted (because GC was triggered)
	if _, err := os.Stat(pkgDir); !os.IsNotExist(err) {
		t.Errorf("Expected fake package dir to be deleted, but it still exists")
	}
}

func TestWorktreeListStatus(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	numProjects := 1
	localProjects := createProjects(t, fake, numProjects)
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	for _, lp := range localProjects {
		setDummyUser(t, fake.X, lp.Path)
	}

	var stdout bytes.Buffer
	jirix := fake.X.Clone(tool.ContextOpts{Stdout: &stdout})

	wtDir := filepath.Join(t.TempDir(), "wt")

	addCmd := &worktreeAddCmd{}
	if err := addCmd.run(jirix, []string{wtDir}); err != nil {
		t.Fatalf("worktree add failed: %v", err)
	}

	stdout.Reset()

	listCmd := &worktreeListCmd{status: true}

	// 1. Initially it should be Synced.
	if err := listCmd.run(jirix, []string{}); err != nil {
		t.Fatalf("worktree list failed: %v", err)
	}
	output := strings.TrimSpace(stdout.String())
	expected := wtDir + "\t[Synced]"
	if output != expected {
		t.Errorf("Expected output %q, got %q", expected, output)
	}

	// 2. Modify parent to make it out-of-sync.
	writeFile(t, fake.X, fake.Projects[localProjects[0].Name], "file_new", "new content")
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	stdout.Reset()
	if err := listCmd.run(jirix, []string{}); err != nil {
		t.Fatalf("worktree list failed: %v", err)
	}
	output = strings.TrimSpace(stdout.String())
	expected = wtDir + "\t[Needs Sync]"
	if output != expected {
		t.Errorf("Expected output %q, got %q", expected, output)
	}

	// 3. Sync the worktree.
	syncCmd := &worktreeSyncCmd{}
	if err := syncCmd.run(fake.X, []string{wtDir}); err != nil {
		t.Fatalf("worktree sync failed: %v", err)
	}

	stdout.Reset()
	if err := listCmd.run(jirix, []string{}); err != nil {
		t.Fatalf("worktree list failed: %v", err)
	}
	output = strings.TrimSpace(stdout.String())
	expected = wtDir + "\t[Synced]"
	if output != expected {
		t.Errorf("Expected output %q, got %q", expected, output)
	}
}

func TestWorktreeAddWarning(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	numProjects := 1
	localProjects := createProjects(t, fake, numProjects)
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	for _, lp := range localProjects {
		setDummyUser(t, fake.X, lp.Path)
	}

	// 1. Package cache is disabled by default, check if warning is printed.
	wtDir1 := filepath.Join(t.TempDir(), "wt1")
	cmd := &worktreeAddCmd{}
	if err := cmd.run(fake.X, []string{wtDir1}); err != nil {
		t.Fatalf("worktree add failed: %v", err)
	}

	logOutput := fake.X.Logger.GetLogBuffer().String()
	expectedWarning := "package-cache is not enabled. Enabling it makes 'jiri worktree add' faster"
	if !strings.Contains(logOutput, expectedWarning) {
		t.Errorf("Expected log to contain warning %q, but it didn't. Log: %q", expectedWarning, logOutput)
	}

	// 2. Enable package cache, check if warning is NOT printed.
	fake2 := jiritest.NewFakeJiriRoot(t)
	fake2.X.PackageCacheEnabled = true

	localProjects2 := createProjects(t, fake2, numProjects)
	if err := fake2.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}
	for _, lp := range localProjects2 {
		setDummyUser(t, fake2.X, lp.Path)
	}

	wtDir2 := filepath.Join(t.TempDir(), "wt2")
	if err := cmd.run(fake2.X, []string{wtDir2}); err != nil {
		t.Fatalf("worktree add failed: %v", err)
	}

	logOutput2 := fake2.X.Logger.GetLogBuffer().String()
	if strings.Contains(logOutput2, expectedWarning) {
		t.Errorf("Expected log NOT to contain warning %q, but it did. Log: %q", expectedWarning, logOutput2)
	}
}
