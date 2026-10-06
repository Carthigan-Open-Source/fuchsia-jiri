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
	"go.fuchsia.dev/jiri/gitutil"
	"go.fuchsia.dev/jiri/jiritest"
	"go.fuchsia.dev/jiri/project"
)

func TestWorktreeAdd(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	if err := fake.CreateRemoteProject("project-0"); err != nil {
		t.Fatal(err)
	}
	p := project.Project{
		Name:   "project-0",
		Path:   filepath.Join(fake.X.Root, "path-0"),
		Remote: fake.Projects["project-0"],
	}
	if err := fake.AddProject(p); err != nil {
		t.Fatal(err)
	}
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	// 1. Verify empty path fails.
	if err := project.WorktreeAdd(jiri.WithX(t.Context(), fake.X), ""); err == nil {
		t.Errorf("Expected WorktreeAdd with empty path to fail, but it succeeded")
	}

	// 2. Verify valid path succeeds.
	wtRoot := filepath.Join(fake.X.Root, "wt-root")
	if err := project.WorktreeAdd(jiri.WithX(t.Context(), fake.X), wtRoot); err != nil {
		t.Fatalf("WorktreeAdd failed: %v", err)
	}

	wtJiriRoot := filepath.Join(wtRoot, ".jiri_root")
	if _, err := os.Stat(wtJiriRoot); os.IsNotExist(err) {
		t.Fatalf("Worktree Jiri root %s does not exist", wtJiriRoot)
	}

	// Verify registry.
	wts, err := project.WorktreeList(jiri.WithX(t.Context(), fake.X))
	if err != nil {
		t.Fatalf("WorktreeList failed: %v", err)
	}
	found := false
	for _, wt := range wts {
		if wt == wtRoot {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("Expected worktree %s to be registered in:\n%v", wtRoot, wts)
	}
}

func TestWorktreeSync(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	if err := fake.CreateRemoteProject("project-0"); err != nil {
		t.Fatal(err)
	}
	p := project.Project{
		Name:   "project-0",
		Path:   filepath.Join(fake.X.Root, "path-0"),
		Remote: fake.Projects["project-0"],
	}
	if err := fake.AddProject(p); err != nil {
		t.Fatal(err)
	}
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	wtRoot := t.TempDir()
	if err := project.WorktreeAdd(jiri.WithX(t.Context(), fake.X), wtRoot); err != nil {
		t.Fatalf("WorktreeAdd failed: %v", err)
	}

	// Verify initial sync state.
	if err := project.WorktreeSync(jiri.WithX(t.Context(), fake.X), wtRoot); err != nil {
		t.Fatalf("WorktreeSync failed: %v", err)
	}

	// Modify project-0 in parent workspace.
	parentProjPath := filepath.Join(fake.X.Root, "path-0")
	parentGit := gitutil.New(jiri.WithX(t.Context(), fake.X), gitutil.RootDirOpt(parentProjPath))

	baseRev, err := parentGit.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}

	tmpFile := filepath.Join(parentProjPath, "new_file")
	if err := os.WriteFile(tmpFile, []byte("parent change"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := parentGit.Add(tmpFile); err != nil {
		t.Fatal(err)
	}
	if err := parentGit.CommitWithMessage("parent commit"); err != nil {
		t.Fatal(err)
	}

	parentRev, err := parentGit.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}

	// Run WorktreeSync. It should align the worktree with parent's sync point (snapshot),
	// which is baseRev, not parentRev.
	if err := project.WorktreeSync(jiri.WithX(t.Context(), fake.X), wtRoot); err != nil {
		t.Fatalf("WorktreeSync failed: %v", err)
	}

	wtProjPath := filepath.Join(wtRoot, "path-0")
	wtGit := gitutil.New(jiri.WithX(t.Context(), fake.X), gitutil.RootDirOpt(wtProjPath))
	wtRev, err := wtGit.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}

	if wtRev != baseRev {
		t.Errorf("Expected worktree revision to remain at snapshot revision %s, got %s", baseRev, wtRev)
	}

	// Now delete the latest snapshot to force fallback to local revisions.
	parentLatestSnapshot := filepath.Join(fake.X.Root, ".jiri_root", "update_history", "latest")
	if err := os.Remove(parentLatestSnapshot); err != nil {
		t.Fatal(err)
	}

	// Run WorktreeSync. It should now fallback and align the worktree with parent's local revision.
	if err := project.WorktreeSync(jiri.WithX(t.Context(), fake.X), wtRoot); err != nil {
		t.Fatalf("WorktreeSync failed: %v", err)
	}

	wtRev, err = wtGit.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}

	if wtRev != parentRev {
		t.Errorf("Expected worktree revision %s, got %s", parentRev, wtRev)
	}

	// Run WorktreeSync again. It should be a no-op.
	if err := project.WorktreeSync(jiri.WithX(t.Context(), fake.X), wtRoot); err != nil {
		t.Fatalf("WorktreeSync failed: %v", err)
	}
}

func TestWorktreeRemove(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	if err := fake.CreateRemoteProject("project-0"); err != nil {
		t.Fatal(err)
	}
	p := project.Project{
		Name:   "project-0",
		Path:   filepath.Join(fake.X.Root, "path-0"),
		Remote: fake.Projects["project-0"],
	}
	if err := fake.AddProject(p); err != nil {
		t.Fatal(err)
	}
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	wtRoot := filepath.Join(fake.X.Root, "wt-root")
	if err := project.WorktreeAdd(jiri.WithX(t.Context(), fake.X), wtRoot); err != nil {
		t.Fatalf("WorktreeAdd failed: %v", err)
	}

	// Verify worktree directory exists.
	if _, err := os.Stat(wtRoot); os.IsNotExist(err) {
		t.Fatalf("Worktree directory %s does not exist", wtRoot)
	}

	// Remove worktree.
	if err := project.WorktreeRemove(jiri.WithX(t.Context(), fake.X), wtRoot, true); err != nil {
		t.Fatalf("WorktreeRemove failed: %v", err)
	}
}

func TestWorktreeRootProject(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	// Create root project.
	if err := fake.CreateRemoteProject("fuchsia"); err != nil {
		t.Fatal(err)
	}
	p := project.Project{
		Name:   "fuchsia",
		Path:   fake.X.Root,
		Remote: fake.Projects["fuchsia"],
	}
	if err := fake.AddProject(p); err != nil {
		t.Fatal(err)
	}
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	wtRoot := filepath.Join(fake.X.Root, "wt-root")
	if err := project.WorktreeAdd(jiri.WithX(t.Context(), fake.X), wtRoot); err != nil {
		t.Fatalf("WorktreeAdd failed: %v", err)
	}

	// Verify root project worktree exists.
	wtProjGit := filepath.Join(wtRoot, ".git")
	if _, err := os.Lstat(wtProjGit); os.IsNotExist(err) {
		t.Fatalf("Worktree root .git path %s does not exist", wtProjGit)
	}

	// Modify root project in parent repository.
	gitParent := gitutil.New(jiri.WithX(t.Context(), fake.X), gitutil.RootDirOpt(fake.X.Root))
	baseRev, err := gitParent.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}

	tmpFile := filepath.Join(fake.X.Root, "new_root_file")
	if err := os.WriteFile(tmpFile, []byte("root change"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := gitParent.Add(tmpFile); err != nil {
		t.Fatal(err)
	}
	if err := gitParent.CommitWithMessage("root commit"); err != nil {
		t.Fatal(err)
	}
	parentRev, err := gitParent.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}

	// Sync worktree. It should align with snapshot (baseRev).
	if err := project.WorktreeSync(jiri.WithX(t.Context(), fake.X), wtRoot); err != nil {
		t.Fatalf("WorktreeSync failed: %v", err)
	}

	gitWt := gitutil.New(jiri.WithX(t.Context(), fake.X), gitutil.RootDirOpt(wtRoot))
	wtRev, err := gitWt.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}
	if wtRev != baseRev {
		t.Errorf("Expected worktree root revision to remain at snapshot revision %s, got %s", baseRev, wtRev)
	}

	// Verify new_root_file does not exist in worktree yet.
	checkWtTmpFile := filepath.Join(wtRoot, "new_root_file")
	if _, err := os.Stat(checkWtTmpFile); !os.IsNotExist(err) {
		t.Errorf("Expected file %s to not exist in worktree yet", checkWtTmpFile)
	}

	// Delete the latest snapshot to force fallback to local revisions.
	parentLatestSnapshot := filepath.Join(fake.X.Root, ".jiri_root", "update_history", "latest")
	if err := os.Remove(parentLatestSnapshot); err != nil {
		t.Fatal(err)
	}

	// Sync worktree again. Now it should fallback and align with parentRev.
	if err := project.WorktreeSync(jiri.WithX(t.Context(), fake.X), wtRoot); err != nil {
		t.Fatalf("WorktreeSync failed: %v", err)
	}

	wtRev, err = gitWt.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}
	if wtRev != parentRev {
		t.Errorf("Expected worktree root revision %s, got %s", parentRev, wtRev)
	}

	// Modify a file in the worktree.
	wtTmpFile := filepath.Join(wtRoot, "new_root_file")
	if err := os.WriteFile(wtTmpFile, []byte("worktree change"), 0644); err != nil {
		t.Fatal(err)
	}

	// Clean worktree.
	if err := project.Clean(jiri.WithX(t.Context(), fake.X), wtRoot); err != nil {
		t.Fatalf("Clean failed: %v", err)
	}

	// Verify file is restored.
	content, err := os.ReadFile(wtTmpFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "root change" {
		t.Errorf("Expected cleaned content 'root change', got %q", string(content))
	}
	// Remove worktree.
	if err := project.WorktreeRemove(jiri.WithX(t.Context(), fake.X), wtRoot, true); err != nil {
		t.Fatalf("WorktreeRemove failed: %v", err)
	}

	// Verify worktree directory is deleted.
	if _, err := os.Stat(wtRoot); !os.IsNotExist(err) {
		t.Errorf("Expected worktree root directory to be deleted, but it still exists")
	}
}

func TestWorktreeProjectDeletion(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	// 1. Create two projects in the main tree
	if err := fake.CreateRemoteProject("project-0"); err != nil {
		t.Fatal(err)
	}
	if err := fake.CreateRemoteProject("project-1"); err != nil {
		t.Fatal(err)
	}
	p0 := project.Project{
		Name:   "project-0",
		Path:   filepath.Join(fake.X.Root, "path-0"),
		Remote: fake.Projects["project-0"],
	}
	p1 := project.Project{
		Name:   "project-1",
		Path:   filepath.Join(fake.X.Root, "path-1"),
		Remote: fake.Projects["project-1"],
	}
	if err := fake.AddProject(p0); err != nil {
		t.Fatal(err)
	}
	if err := fake.AddProject(p1); err != nil {
		t.Fatal(err)
	}
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	// 2. Create a worktree workspace
	wtRoot := filepath.Join(fake.X.Root, "wt-root")
	if err := project.WorktreeAdd(jiri.WithX(t.Context(), fake.X), wtRoot); err != nil {
		t.Fatalf("WorktreeAdd failed: %v", err)
	}

	// Verify both projects exist in the worktree
	wtP0Path := filepath.Join(wtRoot, "path-0")
	wtP1Path := filepath.Join(wtRoot, "path-1")
	if _, err := os.Stat(wtP0Path); os.IsNotExist(err) {
		t.Fatalf("Expected worktree project-0 at %s, but it does not exist", wtP0Path)
	}
	if _, err := os.Stat(wtP1Path); os.IsNotExist(err) {
		t.Fatalf("Expected worktree project-1 at %s, but it does not exist", wtP1Path)
	}

	// 3. Delete project-1 from the manifest in the main tree
	manifest, err := fake.ReadRemoteManifest()
	if err != nil {
		t.Fatal(err)
	}
	var newProjects []project.Project
	for _, proj := range manifest.Projects {
		if proj.Name != "project-1" {
			newProjects = append(newProjects, proj)
		}
	}
	manifest.Projects = newProjects
	if err := fake.WriteRemoteManifest(manifest); err != nil {
		t.Fatal(err)
	}

	// 4. Run UpdateUniverse with gc=true in the main tree
	if err := fake.UpdateUniverse(true); err != nil {
		t.Fatal(err)
	}

	// Assert: The main tree directory of project-1 should STILL exist
	// because it is used by a worktree!
	p1Path := filepath.Join(fake.X.Root, "path-1")
	if _, err := os.Stat(p1Path); os.IsNotExist(err) {
		t.Errorf("Expected project-1 directory %s to still exist in main tree (due to active worktree), but it was deleted", p1Path)
	}

	// 5. Run WorktreeSync in the worktree
	if err := project.WorktreeSync(jiri.WithX(t.Context(), fake.X), wtRoot); err != nil {
		t.Fatalf("WorktreeSync failed: %v", err)
	}

	// Assert: The worktree directory of project-1 should STILL exist
	if _, err := os.Stat(wtP1Path); os.IsNotExist(err) {
		t.Errorf("Expected project-1 directory %s to still exist in worktree, but it was deleted", wtP1Path)
	}
}

func TestWorktreeRemoveSafety(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	if err := fake.CreateRemoteProject("project-0"); err != nil {
		t.Fatal(err)
	}
	p := project.Project{
		Name:   "project-0",
		Path:   filepath.Join(fake.X.Root, "path-0"),
		Remote: fake.Projects["project-0"],
	}
	if err := fake.AddProject(p); err != nil {
		t.Fatal(err)
	}
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	wtRoot := filepath.Join(fake.X.Root, "wt-root")
	if err := project.WorktreeAdd(jiri.WithX(t.Context(), fake.X), wtRoot); err != nil {
		t.Fatalf("WorktreeAdd failed: %v", err)
	}

	// Modify a file in the worktree project.
	wtProjPath := filepath.Join(wtRoot, "path-0")
	tmpFile := filepath.Join(wtProjPath, "modified_file")
	if err := os.WriteFile(tmpFile, []byte("local changes"), 0644); err != nil {
		t.Fatal(err)
	}

	// Remove worktree without force. It should fail because of changes.
	if err := project.WorktreeRemove(jiri.WithX(t.Context(), fake.X), wtRoot, false); err == nil {
		t.Errorf("Expected WorktreeRemove without force to fail when changes exist, but it succeeded")
	}

	// Remove worktree with force. It should succeed.
	if err := project.WorktreeRemove(jiri.WithX(t.Context(), fake.X), wtRoot, true); err != nil {
		t.Fatalf("WorktreeRemove with force failed: %v", err)
	}
}

func TestWorktreeRemoveNonExistent(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	wtRoot := filepath.Join(fake.X.Root, "nonexistent-wt")
	err := project.WorktreeRemove(jiri.WithX(t.Context(), fake.X), wtRoot, false)
	if err == nil {
		t.Errorf("Expected WorktreeRemove to fail for non-existent worktree, but it succeeded")
	} else if !strings.Contains(err.Error(), "not found") {
		t.Errorf("Expected error to contain 'not found', got: %v", err)
	}
}

func TestWorktreeRemoveForceBroken(t *testing.T) {
	fake := jiritest.NewFakeJiriRoot(t)

	if err := fake.CreateRemoteProject("project-0"); err != nil {
		t.Fatal(err)
	}
	p := project.Project{
		Name:   "project-0",
		Path:   filepath.Join(fake.X.Root, "path-0"),
		Remote: fake.Projects["project-0"],
	}
	if err := fake.AddProject(p); err != nil {
		t.Fatal(err)
	}
	if err := fake.UpdateUniverse(false); err != nil {
		t.Fatal(err)
	}

	wtRoot := t.TempDir()
	if err := project.WorktreeAdd(jiri.WithX(t.Context(), fake.X), wtRoot); err != nil {
		t.Fatalf("WorktreeAdd failed: %v", err)
	}

	worktreeDir := filepath.Join(fake.X.Root, "path-0", ".git", "worktrees")
	entries, err := os.ReadDir(worktreeDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatalf("No worktrees found in %s", worktreeDir)
	}
	gitdirFile := filepath.Join(worktreeDir, entries[0].Name(), "gitdir")
	if err := os.Remove(gitdirFile); err != nil {
		t.Fatal(err)
	}

	if err := project.WorktreeRemove(jiri.WithX(t.Context(), fake.X), wtRoot, true); err != nil {
		t.Fatalf("Expected WorktreeRemove(force=true) to succeed on broken worktree, got: %v", err)
	}

	if _, err := os.Stat(wtRoot); !os.IsNotExist(err) {
		t.Errorf("Worktree directory %s still exists after force removal", wtRoot)
	}
}
