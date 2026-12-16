// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package integrationtests

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.fuchsia.dev/jiri/project"
)

// jjWorktreeTest is a checkout with a root project and a sub-project at
// vendor/google, either of which may be a colocated jj repo.
type jjWorktreeTest struct {
	root, subPath         string
	rootRemote, subRemote string
	manifest              project.Manifest
	jiri                  func(args ...string) string
}

// setupJJWorktreeTest creates the checkout and runs `jj git init --colocate`
// in the root and/or the sub-project.
//
// These tests don't run in parallel: they set JJ_USER and JJ_EMAIL so jj can
// create commits.
func setupJJWorktreeTest(t *testing.T, jjRoot, jjSub bool) *jjWorktreeTest {
	t.Helper()
	if _, err := exec.LookPath("jj"); err != nil {
		t.Skip("jj not found in PATH")
	}
	t.Setenv("JJ_USER", "Test")
	t.Setenv("JJ_EMAIL", "test@example.com")

	w := &jjWorktreeTest{subRemote: t.TempDir(), rootRemote: t.TempDir()}
	setupGitRepo(t, w.subRemote, map[string]any{"foo.txt": "sub content"})
	w.manifest = project.Manifest{
		Projects: []project.Project{
			{Name: "fuchsia", Path: ".", Remote: w.rootRemote},
			{Name: "vendor-google", Path: "vendor/google", Remote: w.subRemote},
		},
	}
	setupGitRepo(t, w.rootRemote, map[string]any{
		"manifest": w.manifest,
		// Like a real checkout, ignore jiri-managed paths in the root project
		// so they don't show up as untracked (to git or jj).
		".gitignore": "/.jiri_root/\n/.jiri_manifest\n/vendor/\n",
	})

	w.root = t.TempDir()
	w.jiri = jiriInit(t, w.root)
	w.jiri("import", "-name=fuchsia", "manifest", w.rootRemote)
	w.jiri("update")
	w.subPath = filepath.Join(w.root, "vendor", "google")
	if jjRoot {
		runSubprocess(t, w.root, "jj", "git", "init", "--colocate")
	}
	if jjSub {
		runSubprocess(t, w.subPath, "jj", "git", "init", "--colocate")
	}
	return w
}

func jjCurrentWorkspaceName(t *testing.T, ws string) string {
	t.Helper()
	return strings.TrimSpace(runSubprocess(t, ws, "jj", "--no-pager", "--ignore-working-copy", "workspace", "list", "-T", "if(target.current_working_copy(), name)"))
}

func jjWorkspaceList(t *testing.T, repo string) []string {
	t.Helper()
	return strings.Fields(runSubprocess(t, repo, "jj", "--no-pager", "--ignore-working-copy", "workspace", "list", "-T", `name ++ "\n"`))
}

func commitInRepo(t *testing.T, dir, file, content string) string {
	t.Helper()
	writeFile(t, filepath.Join(dir, file), content)
	runSubprocess(t, dir, "git", "add", file)
	runSubprocess(t, dir, "git", "commit", "-m", "update "+file)
	return currentRevision(t, dir)
}

// checkJJWorkspace checks that path is a git worktree and, if want is set, a
// colocated jj workspace too.
func checkJJWorkspace(t *testing.T, path string, want bool) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(path, ".git")); err != nil {
		t.Errorf("Expected %s to have a .git: %v", path, err)
	}
	fi, err := os.Stat(filepath.Join(path, ".jj", "repo"))
	if got := err == nil && !fi.IsDir(); got != want {
		t.Errorf("Expected %s to be a jj workspace: %v, got %v", path, want, got)
	}
}

// TestWorktreeJJLifecycle checks that a jj project gets a colocated jj
// workspace and a git project a git worktree, and that sync and remove handle
// both.
func TestWorktreeJJLifecycle(t *testing.T) {
	w := setupJJWorktreeTest(t, true /*jjRoot*/, false /*jjSub*/)
	parentHead := currentRevision(t, w.root)

	wtRoot := filepath.Join(t.TempDir(), "hazy-ridge")
	w.jiri("worktree", "add", wtRoot)
	wtSub := filepath.Join(wtRoot, "vendor", "google")
	checkJJWorkspace(t, wtRoot, true)
	checkJJWorkspace(t, wtSub, false)
	if got := jjCurrentWorkspaceName(t, wtRoot); got != "hazy-ridge" {
		t.Errorf("Expected jj workspace name hazy-ridge, got %q", got)
	}
	// Colocated: git works in the workspace, and its HEAD is the parent's.
	if got := currentRevision(t, wtRoot); got != parentHead {
		t.Errorf("Expected worktree HEAD %s, got %s", parentHead, got)
	}

	// Advance both projects in the parent and sync.
	newRootRev := commitInRepo(t, w.root, "root.txt", "v2")
	newSubRev := commitInRepo(t, w.subPath, "sub.txt", "v2")
	if err := os.Remove(filepath.Join(w.root, ".jiri_root", "update_history", "latest")); err != nil {
		t.Fatal(err)
	}
	// An uncommitted new file isn't lost: as with `jj new`, it stays in the
	// previous working-copy commit.
	writeFile(t, filepath.Join(wtRoot, "new.txt"), "keep me")
	oldWC := strings.TrimSpace(runSubprocess(t, wtRoot, "jj", "--no-pager", "log", "--no-graph", "-r", "@", "-T", "change_id"))
	w.jiri("worktree", "sync", wtRoot)
	if got := runSubprocess(t, wtRoot, "jj", "--no-pager", "--ignore-working-copy", "file", "show", "-r", oldWC, "new.txt"); got != "keep me" {
		t.Errorf("Expected new.txt in the previous working-copy commit, got %q", got)
	}
	if got := currentRevision(t, wtRoot); got != newRootRev {
		t.Errorf("Expected worktree root HEAD %s, got %s", newRootRev, got)
	}
	if got := currentRevision(t, wtSub); got != newSubRev {
		t.Errorf("Expected worktree sub-project HEAD %s, got %s", newSubRev, got)
	}
	// The worktree's commits must not move the parent's HEAD.
	if got := currentRevision(t, w.root); got != newRootRev {
		t.Errorf("Expected parent HEAD to stay at %s, got %s", newRootRev, got)
	}

	// Callers (e.g. fx worktree) may rename the workspace; remove must still
	// forget it.
	runSubprocess(t, wtRoot, "jj", "--no-pager", "workspace", "rename", "my-task")

	// Dirty files block a non-forced remove.
	dirty := filepath.Join(wtRoot, "dirty.txt")
	writeFile(t, dirty, "dirty")
	jiriMustFail(t, w.root, "worktree", "remove", wtRoot)
	if err := os.Remove(dirty); err != nil {
		t.Fatal(err)
	}
	w.jiri("worktree", "remove", wtRoot)
	if fileExists(t, wtRoot) {
		t.Errorf("Expected %s to be removed", wtRoot)
	}
	if names := jjWorkspaceList(t, w.root); slices.Contains(names, "my-task") || slices.Contains(names, "hazy-ridge") {
		t.Errorf("Expected jj workspace to be forgotten, got %v", names)
	}
	for _, repo := range []string{w.root, w.subPath} {
		if out := runSubprocess(t, repo, "git", "worktree", "list"); strings.Contains(out, wtRoot) {
			t.Errorf("Expected no git worktrees under %s in %s, got:\n%s", wtRoot, repo, out)
		}
	}
}

// TestWorktreeJJConversion checks that sync -force converts worktree projects
// between git worktrees and jj workspaces when the main checkout starts or
// stops using jj, keeping uncommitted changes.
func TestWorktreeJJConversion(t *testing.T) {
	w := setupJJWorktreeTest(t, false /*jjRoot*/, false /*jjSub*/)
	wtRoot := filepath.Join(t.TempDir(), "wt")
	w.jiri("worktree", "add", wtRoot)
	checkJJWorkspace(t, wtRoot, false)
	head := currentRevision(t, wtRoot)
	dirty := filepath.Join(wtRoot, "dirty.txt")
	writeFile(t, dirty, "dirty")

	// jj is set up in the main checkout after the worktree was created.
	runSubprocess(t, w.root, "jj", "git", "init", "--colocate")
	jiriMustFail(t, w.root, "worktree", "sync", wtRoot)
	w.jiri("worktree", "sync", "-force", wtRoot)
	checkJJWorkspace(t, wtRoot, true)
	if got := currentRevision(t, wtRoot); got != head {
		t.Errorf("Expected worktree HEAD to stay at %s, got %s", head, got)
	}
	if got := readFile(t, dirty); got != "dirty" {
		t.Errorf("Expected uncommitted file to be kept, got %q", got)
	}
	if out := runSubprocess(t, wtRoot, "jj", "--no-pager", "diff", "--name-only"); !strings.Contains(out, "dirty.txt") {
		t.Errorf("Expected jj to see the uncommitted file, got:\n%s", out)
	}
	if out := runSubprocess(t, w.root, "git", "worktree", "list"); strings.Count(out, wtRoot+" ") != 1 {
		t.Errorf("Expected exactly one git worktree at %s, got:\n%s", wtRoot, out)
	}

	// jj is removed from the main checkout again.
	if err := os.RemoveAll(filepath.Join(w.root, ".jj")); err != nil {
		t.Fatal(err)
	}
	w.jiri("worktree", "sync", "-force", wtRoot)
	checkJJWorkspace(t, wtRoot, false)
	if fileExists(t, filepath.Join(wtRoot, ".jj")) {
		t.Errorf("Expected .jj to be removed from %s", wtRoot)
	}
	if out := runSubprocess(t, wtRoot, "git", "status", "--porcelain"); !strings.Contains(out, "dirty.txt") {
		t.Errorf("Expected git to see the uncommitted file, got:\n%s", out)
	}
}

// TestWorktreeJJSubProjectOnly checks that only projects whose main-checkout
// repo uses jj get jj workspaces, here a jj sub-project under a git root.
func TestWorktreeJJSubProjectOnly(t *testing.T) {
	w := setupJJWorktreeTest(t, false /*jjRoot*/, true /*jjSub*/)
	wtRoot := filepath.Join(t.TempDir(), "wt")
	w.jiri("worktree", "add", wtRoot)
	wtSub := filepath.Join(wtRoot, "vendor", "google")
	checkJJWorkspace(t, wtRoot, false)
	checkJJWorkspace(t, wtSub, true)
	if got, want := currentRevision(t, wtSub), currentRevision(t, w.subPath); got != want {
		t.Errorf("Expected sub-project HEAD %s, got %s", want, got)
	}

	w.jiri("worktree", "remove", wtRoot)
	if names := jjWorkspaceList(t, w.subPath); slices.Contains(names, "wt") {
		t.Errorf("Expected jj workspace to be forgotten, got %v", names)
	}
}

// TestWorktreeJJMovedProject checks that sync relocates a jj workspace when
// the manifest moves its project, including into a subdirectory of its old
// path.
func TestWorktreeJJMovedProject(t *testing.T) {
	w := setupJJWorktreeTest(t, false /*jjRoot*/, true /*jjSub*/)
	wtRoot := filepath.Join(t.TempDir(), "wt")
	w.jiri("worktree", "add", wtRoot)

	newRel := filepath.Join("vendor", "google", "nested")
	w.manifest.Projects[1].Path = newRel
	updateGitRepo(t, w.rootRemote, map[string]any{"manifest": w.manifest})
	w.jiri("update")
	w.jiri("worktree", "sync", wtRoot)

	wtSub := filepath.Join(wtRoot, newRel)
	checkJJWorkspace(t, wtSub, true)
	if got, want := currentRevision(t, wtSub), currentRevision(t, filepath.Join(w.root, newRel)); got != want {
		t.Errorf("Expected moved sub-project HEAD %s, got %s", want, got)
	}
	// jj must still find its repo from the new location.
	runSubprocess(t, wtSub, "jj", "--no-pager", "status")
}
