// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package integrationtests

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/project"
)

func setupWorktreeTest(t *testing.T) (string, func(args ...string) string) {
	t.Helper()

	// Setup remote repos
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
		},
	})

	// Initialize parent Jiri root
	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", remoteDir)
	jiri("update")

	return root, jiri
}

func verifyWorktree(t *testing.T, root, wtDir string) {
	t.Helper()

	// - All sub-projects are created as worktrees.
	manifestWtPath := filepath.Join(wtDir, "manifest_dir")
	subprojWtPath := filepath.Join(wtDir, "subproj_dir")

	if !fileExists(t, manifestWtPath) {
		t.Errorf("Expected manifest worktree path %s to exist", manifestWtPath)
	}
	if !fileExists(t, subprojWtPath) {
		t.Errorf("Expected subproj worktree path %s to exist", subprojWtPath)
	}

	// - The .jiri_root/bin symlink in the new worktree is absolute and points to the fake Jiri root's bin.
	wtBinDir := filepath.Join(wtDir, ".jiri_root", "bin")
	fi, err := os.Lstat(wtBinDir)
	if err != nil {
		t.Fatalf("Lstat failed for %s: %v", wtBinDir, err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("Expected %s to be a symlink", wtBinDir)
	}
	linkTarget, err := os.Readlink(wtBinDir)
	if err != nil {
		t.Fatalf("Readlink failed for %s: %v", wtBinDir, err)
	}
	if !filepath.IsAbs(linkTarget) {
		t.Errorf("Expected symlink target %s to be absolute", linkTarget)
	}
	expectedBinDir := filepath.Join(root, ".jiri_root", "bin")
	if linkTarget != expectedBinDir {
		t.Errorf("Expected symlink to point to %s, got %s", expectedBinDir, linkTarget)
	}

	// - The .jiri_root/config records the parent checkout root.
	wtCfg, err := jiri.ConfigFromFile(filepath.Join(wtDir, ".jiri_root", "config"))
	if err != nil {
		t.Fatalf("ConfigFromFile failed for %s: %v", wtDir, err)
	}
	if wtCfg.WorktreeParentRoot != root {
		t.Errorf("Expected WorktreeParentRoot %s, got %s", root, wtCfg.WorktreeParentRoot)
	}

	// - The .git file exists and contains the gitdir pointer.
	subprojGitLink := filepath.Join(wtDir, "subproj_dir", ".git")
	fi, err = os.Lstat(subprojGitLink)
	if err != nil {
		t.Fatalf("Lstat failed for %s: %v", subprojGitLink, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Errorf("Expected %s to be a regular file, but it is a symlink", subprojGitLink)
	}

	contentBytes, err := os.ReadFile(subprojGitLink)
	if err != nil {
		t.Fatalf("Failed to read %s: %v", subprojGitLink, err)
	}
	content := string(contentBytes)
	if !strings.HasPrefix(content, "gitdir: ") {
		t.Errorf("Expected %s to start with 'gitdir: ', got %q", subprojGitLink, content)
	}
	wtGitDir := strings.TrimSpace(strings.TrimPrefix(content, "gitdir: "))
	if !filepath.IsAbs(wtGitDir) {
		wtGitDir = filepath.Clean(filepath.Join(filepath.Dir(subprojGitLink), wtGitDir))
	}

	// Verify the worktree git dir exists.
	if _, err := os.Stat(wtGitDir); os.IsNotExist(err) {
		t.Errorf("Worktree Git directory %s does not exist", wtGitDir)
	}

	// Verify commondir file exists in worktree git dir and points to parent .git.
	commonDirFile := filepath.Join(wtGitDir, "commondir")
	if _, err := os.Stat(commonDirFile); os.IsNotExist(err) {
		t.Errorf("commondir file %s does not exist", commonDirFile)
	}
	commonDirContentBytes, err := os.ReadFile(commonDirFile)
	if err != nil {
		t.Fatalf("Failed to read %s: %v", commonDirFile, err)
	}
	commonDirContent := strings.TrimSpace(string(commonDirContentBytes))
	resolvedCommonDir := filepath.Clean(filepath.Join(wtGitDir, commonDirContent))
	expectedCommonDir := filepath.Join(root, "subproj_dir", ".git")

	resolvedCommonDirReal, err := filepath.EvalSymlinks(resolvedCommonDir)
	if err != nil {
		t.Fatalf("Failed to resolve resolvedCommonDir: %v", err)
	}
	expectedCommonDirReal, err := filepath.EvalSymlinks(expectedCommonDir)
	if err != nil {
		t.Fatalf("Failed to resolve expectedCommonDir: %v", err)
	}
	if resolvedCommonDirReal != expectedCommonDirReal {
		t.Errorf("Expected common dir %q, got %q", expectedCommonDirReal, resolvedCommonDirReal)
	}

	// Verify there is NO Jiri metadata symlink in the worktree git dir.
	wtJiriMeta := filepath.Join(wtGitDir, "jiri")
	if _, err := os.Lstat(wtJiriMeta); !os.IsNotExist(err) {
		t.Errorf("Expected Jiri metadata %s to not exist in worktree git dir, but it does", wtJiriMeta)
	}
}

func TestWorktreeAddArbitraryPath(t *testing.T) {
	t.Parallel()
	root, jiri := setupWorktreeTest(t)

	jiriMustFail(t, root, "worktree", "add")
	jiriMustFail(t, root, "worktree", "add", "")

	wtDir := t.TempDir()
	jiri("worktree", "add", wtDir)

	verifyWorktree(t, root, wtDir)
}

func TestWorktreeAddRelativePath(t *testing.T) {
	t.Parallel()
	root, jiri := setupWorktreeTest(t)

	wtDir := "relative_wt_test_dir_add"
	jiri("worktree", "add", wtDir)

	absWtDir := filepath.Join(root, wtDir)
	verifyWorktree(t, root, absWtDir)
}

func TestWorktreeRemoveArbitraryPath(t *testing.T) {
	t.Parallel()
	root, jiri := setupWorktreeTest(t)

	wtDir := t.TempDir()
	jiri("worktree", "add", wtDir)

	// Delete worktree directory manually
	if err := os.RemoveAll(wtDir); err != nil {
		t.Fatal(err)
	}

	// Run jiri worktree remove
	jiri("worktree", "remove", wtDir)

	// Assert that Git worktree metadata in parent repositories is pruned
	for _, projDir := range []string{"manifest_dir", "subproj_dir"} {
		projPath := filepath.Join(root, projDir)
		stdout := runSubprocess(t, projPath, "git", "worktree", "list")
		for line := range strings.SplitSeq(stdout, "\n") {
			if strings.HasPrefix(line, wtDir) {
				t.Errorf("Worktree %s still listed in %s git worktree list: %s", wtDir, projDir, line)
			}
		}
	}
}

func TestWorktreeListAndRemove(t *testing.T) {
	t.Parallel()
	root, jiri := setupWorktreeTest(t)

	wtDir := filepath.Join(t.TempDir(), "my-custom-wt")
	jiri("worktree", "add", wtDir)

	verifyWorktree(t, root, wtDir)

	// Verify it is listed
	listStdout := jiri("worktree", "list")
	listLines := strings.Split(strings.TrimSpace(listStdout), "\n")
	found := slices.Contains(listLines, wtDir)
	if !found {
		t.Errorf("Expected worktree path %s to be listed in:\n%s", wtDir, listStdout)
	}

	// Remove it
	jiri("worktree", "remove", wtDir)

	// Verify it is not listed anymore
	listStdoutAfter := jiri("worktree", "list")
	if strings.Contains(listStdoutAfter, wtDir) {
		t.Errorf("Worktree path %s still listed after removal:\n%s", wtDir, listStdoutAfter)
	}
}

func TestWorktreeSyncMirrorsSyncPoint(t *testing.T) {
	t.Parallel()
	root, jiri := setupWorktreeTest(t)

	// Get the initial revision of subproj in the parent root (sync point)
	subprojParentDir := filepath.Join(root, "subproj_dir")
	rev1 := strings.TrimSpace(runSubprocess(t, subprojParentDir, "git", "rev-parse", "HEAD"))

	// Create an extra commit in the parent root's subproj
	writeFile(t, filepath.Join(subprojParentDir, "bar.txt"), "extra content")
	runSubprocess(t, subprojParentDir, "git", "add", "bar.txt")
	runSubprocess(t, subprojParentDir, "git", "commit", "-m", "Extra commit")

	rev2 := strings.TrimSpace(runSubprocess(t, subprojParentDir, "git", "rev-parse", "HEAD"))
	if rev1 == rev2 {
		t.Fatal("Failed to create a new commit, revisions are the same")
	}

	// Add a worktree. This will trigger WorktreeSync.
	wtDir := t.TempDir()
	jiri("worktree", "add", wtDir)

	// Verify worktree subproj revision.
	// It should mirror the sync point (rev1) instead of the parent's current state (rev2).
	subprojWtDir := filepath.Join(wtDir, "subproj_dir")
	wtRev := strings.TrimSpace(runSubprocess(t, subprojWtDir, "git", "rev-parse", "HEAD"))

	if wtRev == rev2 {
		t.Errorf("Worktree got the extra commit (rev2: %s). Expected it to mirror the sync point (rev1: %s)", rev2, rev1)
	} else if wtRev != rev1 {
		t.Errorf("Worktree revision is %s. Expected it to be the sync point (rev1: %s)", wtRev, rev1)
	}

	// Delete the latest snapshot to force fallback to local revisions.
	parentLatestSnapshot := filepath.Join(root, ".jiri_root", "update_history", "latest")
	if err := os.Remove(parentLatestSnapshot); err != nil {
		t.Fatal(err)
	}

	// Sync worktree again; it should now fallback to the parent's local revision.
	jiri("worktree", "sync", wtDir)
	wtRev = strings.TrimSpace(runSubprocess(t, subprojWtDir, "git", "rev-parse", "HEAD"))
	if wtRev != rev2 {
		t.Errorf("Expected worktree revision %s after snapshot fallback, got %s", rev2, wtRev)
	}

	// Running sync again when already at the target revision is a no-op.
	jiri("worktree", "sync", wtDir)
}

func TestWorktreeSyncPathChange(t *testing.T) {
	t.Parallel()

	// Setup remote repos
	subprojRemoteDir := t.TempDir()
	setupGitRepo(t, subprojRemoteDir, map[string]any{
		"foo.txt": "subproj content",
	})

	manifestRemoteDir := t.TempDir()
	manifest := project.Manifest{
		Projects: []project.Project{
			{
				Name:   "manifest",
				Path:   "manifest_dir",
				Remote: manifestRemoteDir,
			},
			{
				Name:   "subproj",
				Path:   "subproj_dir_old",
				Remote: subprojRemoteDir,
			},
		},
	}
	setupGitRepo(t, manifestRemoteDir, map[string]any{
		"manifest": manifest,
	})

	// Initialize parent Jiri root
	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemoteDir)
	jiri("update")

	// Add worktree
	wtDir := t.TempDir()
	jiri("worktree", "add", wtDir)

	// Verify initially it is at old path
	if !fileExists(t, filepath.Join(wtDir, "subproj_dir_old")) {
		t.Fatal("Expected subproj at old path in worktree")
	}

	// Update manifest to change path (using a nested subdirectory to test MkdirAll)
	manifest.Projects[1].Path = "nested/subproj_dir_new"
	updateGitRepo(t, manifestRemoteDir, map[string]any{
		"manifest": manifest,
	})

	// Update parent Jiri root (this moves it in parent)
	jiri("update")

	// Verify parent has it at new path
	if !fileExists(t, filepath.Join(root, "nested", "subproj_dir_new")) {
		t.Fatal("Expected subproj at new path in parent")
	}
	if fileExists(t, filepath.Join(root, "subproj_dir_old")) {
		t.Fatal("Expected subproj to be removed from old path in parent")
	}

	// Run jiri worktree sync. This should move it in the worktree.
	jiri("worktree", "sync", wtDir)

	// Verify worktree has it at new path
	if !fileExists(t, filepath.Join(wtDir, "nested", "subproj_dir_new")) {
		t.Error("Expected subproj at new path in worktree")
	}
	if fileExists(t, filepath.Join(wtDir, "subproj_dir_old")) {
		t.Error("Expected subproj to be removed from old path in worktree")
	}
}

func TestWorktreeSyncSubdirPathChange(t *testing.T) {
	t.Parallel()

	subprojRemoteDir := t.TempDir()
	setupGitRepo(t, subprojRemoteDir, map[string]any{
		"foo.txt": "subproj content",
	})

	manifestRemoteDir := t.TempDir()
	manifest := project.Manifest{
		Projects: []project.Project{
			{
				Name:   "manifest",
				Path:   "manifest_dir",
				Remote: manifestRemoteDir,
			},
			{
				Name:   "subproj",
				Path:   "third_party/markupsafe",
				Remote: subprojRemoteDir,
			},
		},
	}
	setupGitRepo(t, manifestRemoteDir, map[string]any{
		"manifest": manifest,
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemoteDir)
	jiri("update")

	wtDir := t.TempDir()
	jiri("worktree", "add", wtDir)

	if !fileExists(t, filepath.Join(wtDir, "third_party", "markupsafe", "foo.txt")) {
		t.Fatal("Expected subproj at initial path in worktree")
	}

	// Move project to a subdirectory of its previous path.
	manifest.Projects[1].Path = "third_party/markupsafe/markupsafe"
	updateGitRepo(t, manifestRemoteDir, map[string]any{
		"manifest": manifest,
	})

	jiri("update")
	if !fileExists(t, filepath.Join(root, "third_party", "markupsafe", "markupsafe", "foo.txt")) {
		t.Fatal("Expected subproj at subdirectory path in parent")
	}

	// A stray directory at the destination, inside the project, must not block
	// the move.
	if err := os.Mkdir(filepath.Join(wtDir, "third_party", "markupsafe", "markupsafe"), 0o755); err != nil {
		t.Fatal(err)
	}
	jiri("worktree", "sync", wtDir)
	if !fileExists(t, filepath.Join(wtDir, "third_party", "markupsafe", "markupsafe", "foo.txt")) {
		t.Fatal("Expected subproj at subdirectory path in worktree")
	}
	runSubprocess(t, filepath.Join(wtDir, "third_party", "markupsafe", "markupsafe"), "git", "rev-parse", "HEAD")
	// The gitlinks are repaired in both directions, so the parent lists the
	// worktree at its new path.
	newWtPath := filepath.Join(wtDir, "third_party", "markupsafe", "markupsafe")
	if out := runSubprocess(t, filepath.Join(root, "third_party", "markupsafe", "markupsafe"), "git", "worktree", "list", "--porcelain"); !strings.Contains(out, "worktree "+newWtPath+"\n") {
		t.Errorf("Expected parent to list worktree %s, got:\n%s", newWtPath, out)
	}
	// The stray directory moved along inside the project; remove it so the
	// move back up leaves nothing at the old subdirectory path.
	if err := os.Remove(filepath.Join(newWtPath, "markupsafe")); err != nil {
		t.Fatal(err)
	}

	// Move project back up to its parent directory.
	manifest.Projects[1].Path = "third_party/markupsafe"
	updateGitRepo(t, manifestRemoteDir, map[string]any{
		"manifest": manifest,
	})

	jiri("update")
	if !fileExists(t, filepath.Join(root, "third_party", "markupsafe", "foo.txt")) {
		t.Fatal("Expected subproj back at parent path in parent")
	}

	jiri("worktree", "sync", wtDir)
	if !fileExists(t, filepath.Join(wtDir, "third_party", "markupsafe", "foo.txt")) {
		t.Fatal("Expected subproj back at parent path in worktree")
	}
	if fileExists(t, filepath.Join(wtDir, "third_party", "markupsafe", "markupsafe")) {
		t.Error("Expected old subdirectory path to be removed in worktree")
	}
	runSubprocess(t, filepath.Join(wtDir, "third_party", "markupsafe"), "git", "rev-parse", "HEAD")
}

func TestWorktreeRemoveParentProjectNotFound(t *testing.T) {
	t.Parallel()

	// Setup remote repos
	parentRemoteDir := t.TempDir()
	setupGitRepo(t, parentRemoteDir, map[string]any{
		"parent.txt": "parent content",
	})

	childRemoteDir := t.TempDir()
	setupGitRepo(t, childRemoteDir, map[string]any{
		"child.txt": "child content",
	})

	manifestRemoteDir := t.TempDir()
	manifest := project.Manifest{
		Projects: []project.Project{
			{
				Name:   "manifest",
				Path:   "manifest_dir",
				Remote: manifestRemoteDir,
			},
			{
				Name:   "parent",
				Path:   "parent_dir",
				Remote: parentRemoteDir,
			},
			{
				Name:   "child",
				Path:   "parent_dir/child_dir",
				Remote: childRemoteDir,
			},
		},
	}
	setupGitRepo(t, manifestRemoteDir, map[string]any{
		"manifest": manifest,
	})

	// Initialize parent Jiri root
	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemoteDir)
	jiri("update")

	// Add worktree
	wtDir := t.TempDir()
	jiri("worktree", "add", wtDir)

	// Convert child to full clone in worktree to simulate a project that is
	// not using git worktree (e.g. due to previous sync failures/fallbacks).
	childWtDir := filepath.Join(wtDir, "parent_dir/child_dir")
	childParentGitDir := filepath.Join(root, "parent_dir/child_dir", ".git")
	childMetaSrc := filepath.Join(childParentGitDir, "jiri")

	tempMetaDir := t.TempDir()
	runSubprocess(t, root, "cp", "-r", childMetaSrc, tempMetaDir)

	if err := os.RemoveAll(childWtDir); err != nil {
		t.Fatal(err)
	}

	runSubprocess(t, wtDir, "git", "clone", childRemoteDir, childWtDir)

	childWtGitDir := filepath.Join(childWtDir, ".git")
	runSubprocess(t, root, "cp", "-r", filepath.Join(tempMetaDir, "jiri"), childWtGitDir)

	// Update manifest to remove "child" project
	manifest.Projects = []project.Project{
		manifest.Projects[0], // manifest
		manifest.Projects[1], // parent
	}
	updateGitRepo(t, manifestRemoteDir, map[string]any{
		"manifest": manifest,
	})

	// Update parent Jiri root (this deletes child from parent repo if we used -gc, but we do it manually to be sure)
	jiri("update")
	if err := os.RemoveAll(filepath.Join(root, "parent_dir/child_dir")); err != nil {
		t.Fatal(err)
	}

	// Run jiri worktree remove. This should succeed now (with a warning) even though
	// child is in worktree but not in parent.
	jiri("worktree", "remove", wtDir)

	// Verify worktree directory is gone
	if fileExists(t, wtDir) {
		t.Errorf("Expected worktree directory %s to be deleted", wtDir)
	}
}

func TestWorktreeFromInsideWorktree(t *testing.T) {
	t.Parallel()
	root, jiri := setupWorktreeTest(t)

	wtBaseDir := t.TempDir()
	wtADir := filepath.Join(wtBaseDir, "wt-a")
	wtBDir := filepath.Join(wtBaseDir, "wt-b")
	wtCDir := filepath.Join(wtBaseDir, "wt-c")

	jiri("worktree", "add", wtADir)
	verifyWorktree(t, root, wtADir)

	// Provision wt-b from inside wt-a without --root using a path relative to wt-a.
	relWtB, err := filepath.Rel(wtADir, wtBDir)
	if err != nil {
		t.Fatal(err)
	}
	jiriRunInDir(t, "", wtADir, "worktree", "add", relWtB)
	verifyWorktree(t, root, wtBDir)

	// Verify worktree list from inside wt-b lists both wt-a and wt-b.
	listOut := jiriRunInDir(t, "", wtBDir, "worktree", "list")
	listLines := strings.Split(strings.TrimSpace(listOut), "\n")
	if len(listLines) != 2 || listLines[0] != wtADir || listLines[1] != wtBDir {
		t.Errorf("Expected worktree list [%s, %s], got %v", wtADir, wtBDir, listLines)
	}

	// Provision wt-c from inside wt-b, delete it manually, and prune from inside wt-b.
	jiriRunInDir(t, "", wtBDir, "worktree", "add", wtCDir)
	if err := os.RemoveAll(wtCDir); err != nil {
		t.Fatal(err)
	}
	jiriRunInDir(t, "", wtBDir, "worktree", "prune")
	listOut = jiriRunInDir(t, "", wtBDir, "worktree", "list")
	listLines = strings.Split(strings.TrimSpace(listOut), "\n")
	if len(listLines) != 2 || listLines[0] != wtADir || listLines[1] != wtBDir {
		t.Errorf("Expected worktree list [%s, %s] after prune, got %v", wtADir, wtBDir, listLines)
	}

	// Remove wt-a from inside wt-b using a relative path.
	relWtA, err := filepath.Rel(wtBDir, wtADir)
	if err != nil {
		t.Fatal(err)
	}
	jiriRunInDir(t, "", wtBDir, "worktree", "remove", relWtA)
	if fileExists(t, wtADir) {
		t.Errorf("Expected worktree directory %s to be deleted", wtADir)
	}
	listOut = jiriRunInDir(t, "", wtBDir, "worktree", "list")
	listLines = strings.Split(strings.TrimSpace(listOut), "\n")
	if len(listLines) != 1 || listLines[0] != wtBDir {
		t.Errorf("Expected worktree list [%s] after removing wt-a, got %v", wtBDir, listLines)
	}
}

func TestWorktreeRootProject(t *testing.T) {
	t.Parallel()

	remoteDir := t.TempDir()
	setupGitRepo(t, remoteDir, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "fuchsia",
					Path:   ".",
					Remote: remoteDir,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "-name=fuchsia", "manifest", remoteDir)
	jiri("update")

	wtRoot := filepath.Join(t.TempDir(), "wt-root")
	jiri("worktree", "add", wtRoot)

	wtProjGit := filepath.Join(wtRoot, ".git")
	if _, err := os.Lstat(wtProjGit); os.IsNotExist(err) {
		t.Fatalf("Worktree root .git path %s does not exist", wtProjGit)
	}

	baseRev := currentRevision(t, root)

	tmpFile := filepath.Join(root, "new_root_file")
	writeFile(t, tmpFile, "root change")
	runSubprocess(t, root, "git", "add", tmpFile)
	runSubprocess(t, root, "git", "commit", "-m", "root commit")
	parentRev := currentRevision(t, root)

	jiri("worktree", "sync", wtRoot)
	if wtRev := currentRevision(t, wtRoot); wtRev != baseRev {
		t.Errorf("Expected worktree root revision to remain at snapshot revision %s, got %s", baseRev, wtRev)
	}

	checkWtTmpFile := filepath.Join(wtRoot, "new_root_file")
	if fileExists(t, checkWtTmpFile) {
		t.Errorf("Expected file %s to not exist in worktree yet", checkWtTmpFile)
	}

	parentLatestSnapshot := filepath.Join(root, ".jiri_root", "update_history", "latest")
	if err := os.Remove(parentLatestSnapshot); err != nil {
		t.Fatal(err)
	}

	jiri("worktree", "sync", wtRoot)
	if wtRev := currentRevision(t, wtRoot); wtRev != parentRev {
		t.Errorf("Expected worktree root revision %s, got %s", parentRev, wtRev)
	}

	wtTmpFile := filepath.Join(wtRoot, "new_root_file")
	writeFile(t, wtTmpFile, "worktree change")

	jiri("clean", wtRoot)
	if content := readFile(t, wtTmpFile); content != "root change" {
		t.Errorf("Expected cleaned content 'root change', got %q", content)
	}

	jiri("worktree", "remove", "-f", wtRoot)
	if fileExists(t, wtRoot) {
		t.Errorf("Expected worktree root directory to be deleted, but it still exists")
	}
}

func TestWorktreeProjectDeletion(t *testing.T) {
	t.Parallel()

	subprojRemoteDir := t.TempDir()
	setupGitRepo(t, subprojRemoteDir, map[string]any{
		"foo.txt": "subproj content",
	})

	manifestRemoteDir := t.TempDir()
	manifest := project.Manifest{
		Projects: []project.Project{
			{
				Name:   "manifest",
				Path:   "manifest_dir",
				Remote: manifestRemoteDir,
			},
			{
				Name:   "subproj",
				Path:   "subproj_dir",
				Remote: subprojRemoteDir,
			},
		},
	}
	setupGitRepo(t, manifestRemoteDir, map[string]any{
		"manifest": manifest,
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemoteDir)
	jiri("update")

	wtRoot := filepath.Join(t.TempDir(), "wt-root")
	jiri("worktree", "add", wtRoot)

	wtP0Path := filepath.Join(wtRoot, "manifest_dir")
	wtP1Path := filepath.Join(wtRoot, "subproj_dir")
	if !fileExists(t, wtP0Path) {
		t.Fatalf("Expected worktree manifest_dir at %s, but it does not exist", wtP0Path)
	}
	if !fileExists(t, wtP1Path) {
		t.Fatalf("Expected worktree subproj_dir at %s, but it does not exist", wtP1Path)
	}

	manifest.Projects = manifest.Projects[:1]
	updateGitRepo(t, manifestRemoteDir, map[string]any{
		"manifest": manifest,
	})

	jiri("update", "-gc")

	p1Path := filepath.Join(root, "subproj_dir")
	if !fileExists(t, p1Path) {
		t.Errorf("Expected subproj_dir directory %s to still exist in main tree (due to active worktree), but it was deleted", p1Path)
	}

	jiri("worktree", "sync", wtRoot)
	if !fileExists(t, wtP1Path) {
		t.Errorf("Expected subproj_dir directory %s to still exist in worktree, but it was deleted", wtP1Path)
	}
}

func TestWorktreeRemoveSafety(t *testing.T) {
	t.Parallel()
	root, jiri := setupWorktreeTest(t)

	wtRoot := filepath.Join(t.TempDir(), "wt-root")
	jiri("worktree", "add", wtRoot)

	wtProjPath := filepath.Join(wtRoot, "subproj_dir")
	writeFile(t, filepath.Join(wtProjPath, "modified_file"), "local changes")

	jiriMustFail(t, root, "worktree", "remove", wtRoot)

	jiri("worktree", "remove", "-f", wtRoot)
	if fileExists(t, wtRoot) {
		t.Errorf("Expected worktree directory %s to be deleted after force remove", wtRoot)
	}
}

func TestWorktreeRemoveNonExistent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	jiriInit(t, root)

	wtRoot := filepath.Join(root, "nonexistent-wt")
	errOut := jiriMustFail(t, root, "worktree", "remove", wtRoot)
	if !strings.Contains(errOut, "not found") {
		t.Errorf("Expected error to contain 'not found', got: %s", errOut)
	}
}

func TestWorktreeRemoveForceBroken(t *testing.T) {
	t.Parallel()
	root, jiri := setupWorktreeTest(t)

	wtRoot := t.TempDir()
	jiri("worktree", "add", wtRoot)

	worktreeDir := filepath.Join(root, "subproj_dir", ".git", "worktrees")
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

	jiri("worktree", "remove", "-f", wtRoot)

	if fileExists(t, wtRoot) {
		t.Errorf("Worktree directory %s still exists after force removal", wtRoot)
	}
}

func TestWorktreeListStatus(t *testing.T) {
	t.Parallel()

	subprojRemoteDir := t.TempDir()
	setupGitRepo(t, subprojRemoteDir, map[string]any{
		"foo.txt": "subproj content",
	})

	manifestRemoteDir := t.TempDir()
	setupGitRepo(t, manifestRemoteDir, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest_dir",
					Remote: manifestRemoteDir,
				},
				{
					Name:   "subproj",
					Path:   "subproj_dir",
					Remote: subprojRemoteDir,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemoteDir)
	jiri("update")

	wtDir := filepath.Join(t.TempDir(), "wt")
	jiri("worktree", "add", wtDir)

	output := strings.TrimSpace(jiri("worktree", "list", "-status"))
	expected := wtDir + "\t[Synced]"
	if output != expected {
		t.Errorf("Expected output %q, got %q", expected, output)
	}

	updateGitRepo(t, subprojRemoteDir, map[string]any{
		"foo.txt": "updated subproj content",
	})
	jiri("update")

	output = strings.TrimSpace(jiri("worktree", "list", "-status"))
	expected = wtDir + "\t[Needs Sync]"
	if output != expected {
		t.Errorf("Expected output %q, got %q", expected, output)
	}

	jiri("worktree", "sync", wtDir)

	output = strings.TrimSpace(jiri("worktree", "list", "-status"))
	expected = wtDir + "\t[Synced]"
	if output != expected {
		t.Errorf("Expected output %q, got %q", expected, output)
	}
}

// TestWorktreeListLegacyFallbackUsesWorktreesDir checks that, without a
// worktrees registry, `jiri worktree list` lists the directories in the
// configured worktrees directory.
func TestWorktreeListLegacyFallbackUsesWorktreesDir(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	root := filepath.Join(parent, "fuchsia")
	jiri := jiriInit(t, root, "-worktrees-dir=../fuchsia-worktrees")
	wtDir := filepath.Join(parent, "fuchsia-worktrees", "legacy-wt")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A directory in the default location must be ignored.
	if err := os.MkdirAll(filepath.Join(root, ".jiri_root", "worktrees", "other"), 0o755); err != nil {
		t.Fatal(err)
	}

	if got := strings.TrimSpace(jiri("worktree", "list")); got != wtDir {
		t.Errorf("Expected `jiri worktree list` to print %q, got %q", wtDir, got)
	}
}
