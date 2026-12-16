// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gitutil_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/color"
	"go.fuchsia.dev/jiri/gitutil"
	"go.fuchsia.dev/jiri/jiritest"
	"go.fuchsia.dev/jiri/log"
)

func TestMain(m *testing.M) {
	jiritest.IsolateGitEnv()
	os.Exit(m.Run())
}

func TestWorktree(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Create a temporary directory for the main repository.
	repoDir := t.TempDir()

	gMain := gitutil.New(gitutil.RootDirOpt(repoDir))
	if err := gMain.Init(ctx, repoDir); err != nil {
		t.Fatalf("Init failed: %v", err)
	}

	// Configure user for commits.
	if err := gMain.Config(ctx, "user.email", "test@example.com"); err != nil {
		t.Fatalf("Config user.email failed: %v", err)
	}
	if err := gMain.Config(ctx, "user.name", "Test User"); err != nil {
		t.Fatalf("Config user.name failed: %v", err)
	}

	// Create an initial commit.
	testFile := filepath.Join(repoDir, "commit_file")
	if err := os.WriteFile(testFile, []byte("initial"), 0644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if err := gMain.Add(ctx, testFile); err != nil {
		t.Fatalf("Add failed: %v", err)
	}
	if err := gMain.CommitWithMessage(ctx, "initial commit"); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	// Create a branch to use for worktree.
	if err := gMain.CreateBranch(ctx, "feature"); err != nil {
		t.Fatalf("CreateBranch failed: %v", err)
	}

	// Create a temporary directory for the worktree.
	wtDir := filepath.Join(t.TempDir(), "wt")

	// Add worktree.
	if err := gMain.WorktreeAdd(ctx, wtDir, "feature"); err != nil {
		t.Fatalf("WorktreeAdd failed: %v", err)
	}

	// Verify worktree exists.
	if _, err := os.Stat(wtDir); os.IsNotExist(err) {
		t.Fatalf("Worktree directory %s does not exist", wtDir)
	}
	if _, err := os.Stat(filepath.Join(wtDir, ".git")); os.IsNotExist(err) {
		t.Fatalf("Worktree .git file does not exist")
	}

	// Verify we can run git commands in worktree.
	gWt := gitutil.New(gitutil.RootDirOpt(wtDir))
	branch, err := gWt.CurrentBranchName(ctx)
	if err != nil {
		t.Fatalf("CurrentBranchName failed: %v", err)
	}
	if branch != "feature" {
		t.Errorf("Expected branch 'feature', got %q", branch)
	}

	// Remove worktree.
	if err := gMain.WorktreeRemove(ctx, wtDir); err != nil {
		t.Fatalf("WorktreeRemove failed: %v", err)
	}

	// Verify worktree directory is gone (or at least git doesn't track it).
	if _, err := os.Stat(wtDir); !os.IsNotExist(err) {
		t.Errorf("Worktree directory %s still exists after removal", wtDir)
	}
}

func TestClean(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := t.TempDir()

	g := gitutil.New(gitutil.RootDirOpt(repoDir))
	if err := g.Init(ctx, repoDir); err != nil {
		t.Fatal(err)
	}

	// Create a file and commit it.
	file1 := filepath.Join(repoDir, "file1")
	if err := os.WriteFile(file1, []byte("content1"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := g.Add(ctx, file1); err != nil {
		t.Fatal(err)
	}

	// Untracked file.
	file2 := filepath.Join(repoDir, "file2")
	if err := os.WriteFile(file2, []byte("content2"), 0644); err != nil {
		t.Fatal(err)
	}

	// Ignored file.
	file3 := filepath.Join(repoDir, "file3")
	if err := os.WriteFile(file3, []byte("content3"), 0644); err != nil {
		t.Fatal(err)
	}
	gitignore := filepath.Join(repoDir, ".gitignore")
	if err := os.WriteFile(gitignore, []byte("file3\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := g.Add(ctx, gitignore); err != nil {
		t.Fatal(err)
	}
	if err := g.Config(ctx, "user.email", "test@test.com"); err != nil {
		t.Fatal(err)
	}
	if err := g.Config(ctx, "user.name", "test"); err != nil {
		t.Fatal(err)
	}
	if err := g.CommitWithMessage(ctx, "add gitignore"); err != nil {
		t.Fatal(err)
	}

	// Now Clean without ignored=true. file2 (untracked) should be deleted, file3 (ignored) should remain.
	if err := g.Clean(ctx, nil, gitutil.ForceOpt(true), gitutil.DirsOpt(true)); err != nil {
		t.Fatalf("Clean failed: %v", err)
	}

	if _, err := os.Stat(file2); !os.IsNotExist(err) {
		t.Errorf("Expected file2 to be deleted")
	}
	if _, err := os.Stat(file3); os.IsNotExist(err) {
		t.Errorf("Expected file3 to remain (ignored)")
	}

	// Recreate file2.
	if err := os.WriteFile(file2, []byte("content2"), 0644); err != nil {
		t.Fatal(err)
	}

	// Clean with ignored=true. Both file2 and file3 should be deleted.
	if err := g.Clean(ctx, nil, gitutil.ForceOpt(true), gitutil.DirsOpt(true), gitutil.IgnoredOpt(true)); err != nil {
		t.Fatalf("Clean failed: %v", err)
	}
	if _, err := os.Stat(file2); !os.IsNotExist(err) {
		t.Errorf("Expected file2 to be deleted")
	}
	if _, err := os.Stat(file3); !os.IsNotExist(err) {
		t.Errorf("Expected file3 to be deleted (ignored)")
	}

	// Recreate file2 and file3.
	if err := os.WriteFile(file2, []byte("content2"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file3, []byte("content3"), 0644); err != nil {
		t.Fatal(err)
	}

	// Clean with excludes. Exclude file2.
	if err := g.Clean(ctx, []string{"file2"}, gitutil.ForceOpt(true), gitutil.DirsOpt(true), gitutil.IgnoredOpt(true)); err != nil {
		t.Fatalf("Clean failed: %v", err)
	}
	if _, err := os.Stat(file2); os.IsNotExist(err) {
		t.Errorf("Expected file2 to remain (excluded)")
	}
	if _, err := os.Stat(file3); !os.IsNotExist(err) {
		t.Errorf("Expected file3 to be deleted")
	}
}

func TestRefreshIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := t.TempDir()

	g := gitutil.New(gitutil.RootDirOpt(repoDir))
	if err := g.Init(ctx, repoDir); err != nil {
		t.Fatal(err)
	}

	// Configure user for commits.
	if err := g.Config(ctx, "user.email", "test@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := g.Config(ctx, "user.name", "Test User"); err != nil {
		t.Fatal(err)
	}

	// Create a file and commit it.
	file1 := filepath.Join(repoDir, "file1")
	if err := os.WriteFile(file1, []byte("content1"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := g.Add(ctx, file1); err != nil {
		t.Fatal(err)
	}
	if err := g.CommitWithMessage(ctx, "initial commit"); err != nil {
		t.Fatal(err)
	}

	// Case 1: No changes. RefreshIndex should succeed.
	if err := g.RefreshIndex(ctx); err != nil {
		t.Errorf("RefreshIndex failed when no changes: %v", err)
	}

	// Case 2: Modify file (dirty). RefreshIndex should still succeed (ignore exit status 1).
	if err := os.WriteFile(file1, []byte("content1_modified"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := g.RefreshIndex(ctx); err != nil {
		t.Errorf("RefreshIndex failed when file is dirty: %v", err)
	}

	// Case 3: Run in non-git directory (should fail).
	nonGitDir := t.TempDir()
	gNonGit := gitutil.New(gitutil.RootDirOpt(nonGitDir))
	if err := gNonGit.RefreshIndex(ctx); err == nil {
		t.Errorf("RefreshIndex expected to fail in non-git directory")
	}
}

func TestCommonGitDir(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := t.TempDir()
	gMain := gitutil.New(gitutil.RootDirOpt(repoDir))
	if err := gMain.Init(ctx, repoDir); err != nil {
		t.Fatalf("Init failed: %v", err)
	}

	// Configure user for commits.
	if err := gMain.Config(ctx, "user.email", "test@example.com"); err != nil {
		t.Fatalf("Config user.email failed: %v", err)
	}
	if err := gMain.Config(ctx, "user.name", "Test User"); err != nil {
		t.Fatalf("Config user.name failed: %v", err)
	}

	// Create an initial commit.
	testFile := filepath.Join(repoDir, "commit_file")
	if err := os.WriteFile(testFile, []byte("initial"), 0644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if err := gMain.Add(ctx, testFile); err != nil {
		t.Fatalf("Add failed: %v", err)
	}
	if err := gMain.CommitWithMessage(ctx, "initial commit"); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	// Create a branch.
	if err := gMain.CreateBranch(ctx, "feature"); err != nil {
		t.Fatalf("CreateBranch failed: %v", err)
	}

	// Create a worktree.
	wtDir := filepath.Join(t.TempDir(), "wt")
	if err := gMain.WorktreeAdd(ctx, wtDir, "feature"); err != nil {
		t.Fatalf("WorktreeAdd failed: %v", err)
	}
	defer func() {
		_ = gMain.WorktreeRemove(ctx, wtDir, gitutil.ForceOpt(true))
	}()

	// Verify CommonGitDir.
	expectedCommonDir, err := filepath.EvalSymlinks(filepath.Join(repoDir, ".git"))
	if err != nil {
		t.Fatalf("Failed to resolve main .git path: %v", err)
	}

	// Main repo common dir
	mainCommonDir, err := gMain.CommonGitDir(ctx)
	if err != nil {
		t.Fatalf("Main repo CommonGitDir failed: %v", err)
	}
	mainCommonDirResolved, err := filepath.EvalSymlinks(mainCommonDir)
	if err != nil {
		t.Fatalf("Failed to resolve mainCommonDir: %v", err)
	}
	if mainCommonDirResolved != expectedCommonDir {
		t.Errorf("Expected main repo common dir %q, got %q", expectedCommonDir, mainCommonDirResolved)
	}

	// Worktree common dir
	gWt := gitutil.New(gitutil.RootDirOpt(wtDir))
	wtCommonDir, err := gWt.CommonGitDir(ctx)
	if err != nil {
		t.Fatalf("Worktree CommonGitDir failed: %v", err)
	}
	wtCommonDirResolved, err := filepath.EvalSymlinks(wtCommonDir)
	if err != nil {
		t.Fatalf("Failed to resolve wtCommonDir: %v", err)
	}
	if wtCommonDirResolved != expectedCommonDir {
		t.Errorf("Expected worktree common dir %q, got %q", expectedCommonDir, wtCommonDirResolved)
	}

	// Worktree absolute git dir (should be different from common dir)
	wtGitDir, err := gWt.AbsoluteGitDir(ctx)
	if err != nil {
		t.Fatalf("Worktree AbsoluteGitDir failed: %v", err)
	}
	wtGitDirResolved, err := filepath.EvalSymlinks(wtGitDir)
	if err != nil {
		t.Fatalf("Failed to resolve wtGitDir: %v", err)
	}
	if wtGitDirResolved == expectedCommonDir {
		t.Errorf("Expected worktree git dir to be different from common dir, but both are %q", expectedCommonDir)
	}

	// Expect wtGitDir to be under main repo's .git/worktrees
	expectedWtGitDirPrefix := filepath.Join(expectedCommonDir, "worktrees")
	if !strings.HasPrefix(wtGitDirResolved, expectedWtGitDirPrefix) {
		t.Errorf("Expected worktree git dir %q to be under %q", wtGitDirResolved, expectedWtGitDirPrefix)
	}
}

func TestStatus(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := t.TempDir()
	g := gitutil.New(gitutil.RootDirOpt(repoDir))
	if err := g.Init(ctx, repoDir); err != nil {
		t.Fatalf("Init failed: %v", err)
	}

	writeFile := func(name, content string) {
		path := filepath.Join(repoDir, name)
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}
	}

	// 1. Empty status
	items, err := g.Status(ctx)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if len(items) != 0 {
		t.Errorf("Expected empty status, got %v", items)
	}

	// 2. Untracked file
	writeFile("file1.txt", "content1")
	items, err = g.Status(ctx)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	want := []gitutil.StatusItem{
		{X: '?', Y: '?', Path: "file1.txt"},
	}
	if diff := cmp.Diff(want, items); diff != "" {
		t.Errorf("Status mismatch (-want +got):\n%s", diff)
	}

	// 3. Stage file
	if err := g.Add(ctx, "file1.txt"); err != nil {
		t.Fatalf("Add failed: %v", err)
	}
	items, err = g.Status(ctx)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	want = []gitutil.StatusItem{
		{X: 'A', Y: ' ', Path: "file1.txt"},
	}
	if diff := cmp.Diff(want, items); diff != "" {
		t.Errorf("Status mismatch (-want +got):\n%s", diff)
	}

	// 4. Commit file
	if err := g.CommitWithMessage(ctx, "initial commit"); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}
	items, err = g.Status(ctx)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if len(items) != 0 {
		t.Errorf("Expected empty status after commit, got %v", items)
	}

	// 5. Modify file (unstaged)
	writeFile("file1.txt", "modified content")
	items, err = g.Status(ctx)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	want = []gitutil.StatusItem{
		{X: ' ', Y: 'M', Path: "file1.txt"},
	}
	if diff := cmp.Diff(want, items); diff != "" {
		t.Errorf("Status mismatch (-want +got):\n%s", diff)
	}

	// 6. Stage modification
	if err := g.Add(ctx, "file1.txt"); err != nil {
		t.Fatalf("Add failed: %v", err)
	}
	items, err = g.Status(ctx)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	want = []gitutil.StatusItem{
		{X: 'M', Y: ' ', Path: "file1.txt"},
	}
	if diff := cmp.Diff(want, items); diff != "" {
		t.Errorf("Status mismatch (-want +got):\n%s", diff)
	}

	if err := g.CommitWithMessage(ctx, "commit modification"); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	// 7. Rename file (staged)
	if err := os.Rename(filepath.Join(repoDir, "file1.txt"), filepath.Join(repoDir, "file2.txt")); err != nil {
		t.Fatalf("Rename failed: %v", err)
	}
	if err := g.Remove(ctx, "file1.txt"); err != nil {
		t.Fatalf("Remove failed: %v", err)
	}
	if err := g.Add(ctx, "file2.txt"); err != nil {
		t.Fatalf("Add failed: %v", err)
	}
	items, err = g.Status(ctx)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	want = []gitutil.StatusItem{
		{X: 'R', Y: ' ', Path: "file2.txt", OldPath: "file1.txt"},
	}
	if diff := cmp.Diff(want, items); diff != "" {
		t.Errorf("Status mismatch (-want +got):\n%s", diff)
	}
}

func TestConfig(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := t.TempDir()

	g := gitutil.New(gitutil.RootDirOpt(repoDir))
	if err := g.Init(ctx, repoDir); err != nil {
		t.Fatalf("Init failed: %v", err)
	}

	key := "test.key"
	val1 := "value1"
	val2 := "value2"

	// Key should not be set initially
	if _, err := g.ConfigGetKey(ctx, key); err == nil {
		t.Fatalf("expected error for non-existent key")
	}

	// Set key
	if err := g.ConfigSetIfNeeded(ctx, key, val1); err != nil {
		t.Fatalf("ConfigSetIfNeeded failed: %v", err)
	}
	if got, err := g.ConfigGetKey(ctx, key); err != nil {
		t.Fatalf("ConfigGetKey failed: %v", err)
	} else if got != val1 {
		t.Errorf("expected %q, got %q", val1, got)
	}

	// Set key to same value
	if err := g.ConfigSetIfNeeded(ctx, key, val1); err != nil {
		t.Fatalf("ConfigSetIfNeeded failed: %v", err)
	}
	if got, err := g.ConfigGetKey(ctx, key); err != nil {
		t.Fatalf("ConfigGetKey failed: %v", err)
	} else if got != val1 {
		t.Errorf("expected %q, got %q", val1, got)
	}

	// Set key to different value
	if err := g.ConfigSetIfNeeded(ctx, key, val2); err != nil {
		t.Fatalf("ConfigSetIfNeeded failed: %v", err)
	}
	if got, err := g.ConfigGetKey(ctx, key); err != nil {
		t.Fatalf("ConfigGetKey failed: %v", err)
	} else if got != val2 {
		t.Errorf("expected %q, got %q", val2, got)
	}
}

func TestAddOrReplacePartialRemote(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := t.TempDir()

	g := gitutil.New(gitutil.RootDirOpt(repoDir))
	if err := g.Init(ctx, repoDir); err != nil {
		t.Fatalf("Init failed: %v", err)
	}

	// Test partial remote with explicit filter ("blob:none")
	if err := g.AddOrReplacePartialRemote(ctx, "origin", "https://example.com/repo.git", "blob:none"); err != nil {
		t.Fatalf("AddOrReplacePartialRemote failed: %v", err)
	}
	if filter, err := g.ConfigGetKey(ctx, "remote.origin.partialCloneFilter"); err != nil {
		t.Fatalf("failed to get partialCloneFilter: %v", err)
	} else if filter != "blob:none" {
		t.Errorf("expected 'blob:none', got %q", filter)
	}
	if promisor, err := g.ConfigGetKey(ctx, "remote.origin.promisor"); err != nil {
		t.Fatalf("failed to get promisor: %v", err)
	} else if promisor != "true" {
		t.Errorf("expected 'true', got %q", promisor)
	}

	// Test custom filter ("tree:0" for treeless clone)
	if err := g.AddOrReplacePartialRemote(ctx, "origin", "https://example.com/repo.git", "tree:0"); err != nil {
		t.Fatalf("AddOrReplacePartialRemote with tree:0 failed: %v", err)
	}
	if filter, err := g.ConfigGetKey(ctx, "remote.origin.partialCloneFilter"); err != nil {
		t.Fatalf("failed to get partialCloneFilter: %v", err)
	} else if filter != "tree:0" {
		t.Errorf("expected 'tree:0', got %q", filter)
	}

	// Test empty filter unsets partialCloneFilter while retaining promisor
	if err := g.AddOrReplacePartialRemote(ctx, "origin", "https://example.com/repo.git", ""); err != nil {
		t.Fatalf("AddOrReplacePartialRemote with empty filter failed: %v", err)
	}
	if filter, err := g.ConfigGetKey(ctx, "remote.origin.partialCloneFilter"); err == nil {
		t.Errorf("expected error getting unset partialCloneFilter, got %q", filter)
	}
	if promisor, err := g.ConfigGetKey(ctx, "remote.origin.promisor"); err != nil {
		t.Fatalf("failed to get promisor: %v", err)
	} else if promisor != "true" {
		t.Errorf("expected 'true', got %q", promisor)
	}
}

func TestIsRevAvailableDoesNotLazyFetch(t *testing.T) {
	t.Parallel()
	var logOutput bytes.Buffer
	logger := log.NewLogger(log.InfoLevel, color.NewColor(color.ColorNever), false, 0, time.Minute, &logOutput, &logOutput)
	ctx := log.WithLogger(t.Context(), logger)
	ctx = jiri.WithCheckout(ctx, &jiri.Checkout{PartialFilter: "blob:none"})

	serverDir := t.TempDir()
	server := gitutil.New(gitutil.RootDirOpt(serverDir))
	// GIT_NO_LAZY_FETCH was added in git 2.44. Older versions ignore it, so
	// they can neither avoid the lazy fetch nor detect it.
	if major, minor, err := server.Version(ctx); err != nil {
		t.Fatalf("Version failed: %s", err)
	} else if major < 2 || (major == 2 && minor < 44) {
		t.Skipf("git %d.%d doesn't support GIT_NO_LAZY_FETCH", major, minor)
	}
	if err := server.Init(ctx, serverDir); err != nil {
		t.Fatalf("Init failed: %s", err)
	}
	// Lazy fetches request single objects by hash, which the server only
	// serves if these are set.
	for key, value := range map[string]string{
		"uploadpack.allowFilter":        "true",
		"uploadpack.allowAnySHA1InWant": "true",
	} {
		if err := server.Config(ctx, key, value); err != nil {
			t.Fatalf("Config %s failed: %s", key, err)
		}
	}
	commit := func(name string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(serverDir, name), []byte(name), 0o644); err != nil {
			t.Fatalf("WriteFile failed: %s", err)
		}
		if err := server.Add(ctx, name); err != nil {
			t.Fatalf("Add failed: %s", err)
		}
		if err := server.CommitWithMessage(ctx, name); err != nil {
			t.Fatalf("CommitWithMessage failed: %s", err)
		}
		rev, err := server.CurrentRevision(ctx)
		if err != nil {
			t.Fatalf("CurrentRevision failed: %s", err)
		}
		return rev
	}
	clonedRev := commit("first")

	remote := "file://" + serverDir
	parentDir := t.TempDir()
	cloneDir := filepath.Join(parentDir, "clone")
	if err := gitutil.New(gitutil.RootDirOpt(parentDir)).Clone(ctx, remote, cloneDir, gitutil.PartialFilterOpt("blob:none")); err != nil {
		t.Fatalf("Clone failed: %s", err)
	}
	clone := gitutil.New(gitutil.RootDirOpt(cloneDir))
	newRev := commit("second")

	if !clone.IsRevAvailable(ctx, remote, clonedRev) {
		t.Errorf("IsRevAvailable(%s) = false for the checked-out revision, want true", clonedRev)
	}
	if clone.IsRevAvailable(ctx, remote, newRev) {
		t.Errorf("IsRevAvailable(%s) = true for a revision that was never fetched, want false", newRev)
	}

	// IsRevAvailable must not have fetched the missing commit from the
	// promisor remote while checking for it.
	cmd := exec.CommandContext(ctx, "git", "cat-file", "-e", newRev)
	cmd.Dir = cloneDir
	cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
	if err := cmd.Run(); err == nil {
		t.Errorf("commit %s was lazily fetched into the partial clone", newRev)
	}

	// A missing revision is expected, so it shouldn't produce errors.
	if out := logOutput.String(); strings.Contains(out, "ERROR") {
		t.Errorf("IsRevAvailable logged an error:\n%s", out)
	}
}
