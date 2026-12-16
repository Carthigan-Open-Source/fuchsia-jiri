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
	"go.fuchsia.dev/jiri/jiritest/xtest"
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

	verifyPackagesLink(t, filepath.Join(root, ".jiri_root", "packages"), wtDir)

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

	// Running jiri update while the parent project is on a local branch records
	// the branch's HEAD (rev2) in update_history/latest while advancing JIRI_HEAD
	// to rev3. Syncing the worktree must follow JIRI_HEAD (rev3) and keep shared
	// refs/remotes/jiri/head at rev3 rather than overwriting it with rev2.
	runSubprocess(t, subprojParentDir, "git", "checkout", "-b", "local-branch")
	subprojRemoteDir := strings.TrimSpace(runSubprocess(t, subprojParentDir, "git", "config", "--get", "remote.origin.url"))
	updateGitRepo(t, subprojRemoteDir, map[string]any{"foo.txt": "upstream v2"})
	rev3 := currentRevision(t, subprojRemoteDir)
	jiri("update")

	jiri("worktree", "sync", wtDir)
	if got := currentRevision(t, subprojWtDir); got != rev3 {
		t.Errorf("Expected worktree revision %s (parent JIRI_HEAD) after parent update on local branch, got %s", rev3, got)
	}
	if got := strings.TrimSpace(runSubprocess(t, subprojWtDir, "git", "rev-parse", "JIRI_HEAD")); got != rev3 {
		t.Errorf("Expected worktree JIRI_HEAD %s, got %s", rev3, got)
	}
	if got := strings.TrimSpace(runSubprocess(t, subprojParentDir, "git", "rev-parse", "refs/remotes/jiri/head")); got != rev3 {
		t.Errorf("Expected shared refs/remotes/jiri/head %s, got %s", rev3, got)
	}

	// Shared local-config ignore/no-update skips updating that project and logs a warning.
	runSubprocess(t, subprojWtDir, "git", "checkout", "--detach", rev1)
	jiriRunInDir(t, root, subprojParentDir, "project-config", "-no-update=true")
	syncOut := jiri("worktree", "sync", wtDir)
	if got := currentRevision(t, subprojWtDir); got != rev1 {
		t.Errorf("Expected no-update project to stay at %s, got %s", rev1, got)
	}
	if !strings.Contains(syncOut, "won't be updated due to its local-config") {
		t.Errorf("Expected local-config warning in sync output, got:\n%s", syncOut)
	}
	jiriRunInDir(t, root, subprojParentDir, "project-config", "-no-update=false")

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

func TestWorktreeSyncProvisionsNewProjectAndSyncsManifest(t *testing.T) {
	t.Parallel()

	subproj1Remote := t.TempDir()
	setupGitRepo(t, subproj1Remote, map[string]any{
		"foo.txt": "subproj1 content",
	})

	subproj2Remote := t.TempDir()
	setupGitRepo(t, subproj2Remote, map[string]any{
		"hello.txt": "subproj2 content",
	})

	extraManifestRemote := t.TempDir()
	setupGitRepo(t, extraManifestRemote, map[string]any{
		"extra_manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "extra-manifest",
					Path:   "extra_manifest_dir",
					Remote: extraManifestRemote,
				},
			},
		},
	})

	manifestRemote := t.TempDir()
	manifest := project.Manifest{
		Projects: []project.Project{
			{
				Name:   "manifest",
				Path:   "manifest_dir",
				Remote: manifestRemote,
			},
			{
				Name:   "subproj1",
				Path:   "subproj1_dir",
				Remote: subproj1Remote,
			},
		},
	}
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})

	root := t.TempDir()
	jiriRun := jiriInit(t, root)
	jiriRun("import", "manifest", manifestRemote)
	jiriRun("update")

	wtDir := filepath.Join(t.TempDir(), "wt")
	jiriRun("worktree", "add", wtDir)

	// Add a new project to the remote manifest and a new top-level import to
	// the parent's .jiri_manifest.
	manifest.Projects = append(manifest.Projects, project.Project{
		Name:   "subproj2",
		Path:   "nested/subproj2_dir",
		Remote: subproj2Remote,
	})
	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})
	jiriRun("import", "-name=extra-manifest", "extra_manifest", extraManifestRemote)

	origWtManifest := readFile(t, filepath.Join(wtDir, jiri.JiriManifestFile))

	// Syncing before the parent has cloned the new import must fail cleanly
	// rather than creating standalone clones in the worktree or mutating .jiri_manifest.
	errOut := jiriMustFailInDir(t, "", wtDir, "worktree", "sync")
	if !strings.Contains(errOut, "jiri update") {
		t.Errorf("Expected error mentioning 'jiri update', got: %s", errOut)
	}
	if got := readFile(t, filepath.Join(wtDir, jiri.JiriManifestFile)); got != origWtManifest {
		t.Errorf("Failed worktree sync mutated worktree .jiri_manifest:\ngot:\n%s\nwant:\n%s", got, origWtManifest)
	}

	jiriRun("update")
	jiriRunInDir(t, "", wtDir, "worktree", "sync")

	// Verify .jiri_manifest in the worktree matches the parent's updated manifest.
	parentManifestContent := readFile(t, filepath.Join(root, jiri.JiriManifestFile))
	wtManifestContent := readFile(t, filepath.Join(wtDir, jiri.JiriManifestFile))
	if wtManifestContent != parentManifestContent {
		t.Errorf("Expected worktree .jiri_manifest to match parent:\ngot:\n%s\nwant:\n%s", wtManifestContent, parentManifestContent)
	}

	// Verify newly added projects are provisioned as git worktrees, not standalone clones.
	for _, relDir := range []string{"nested/subproj2_dir", "extra_manifest_dir"} {
		wtProjDir := filepath.Join(wtDir, relDir)
		dotGit := filepath.Join(wtProjDir, ".git")
		fi, err := os.Lstat(dotGit)
		if err != nil {
			t.Fatalf("Lstat failed for %s: %v", dotGit, err)
		}
		if fi.IsDir() {
			t.Errorf("Expected %s to be a gitdir pointer file, got a standalone .git directory", dotGit)
		}
		gitLink := readFile(t, dotGit)
		if !strings.HasPrefix(gitLink, "gitdir: ") {
			t.Errorf("Expected %s to start with 'gitdir: ', got %q", dotGit, gitLink)
		}
		headRev := currentRevision(t, wtProjDir)
		jiriHead := strings.TrimSpace(runSubprocess(t, wtProjDir, "git", "rev-parse", "JIRI_HEAD"))
		if jiriHead != headRev {
			t.Errorf("Expected JIRI_HEAD %s in %s, got %s", headRev, relDir, jiriHead)
		}
	}
	if got := readFile(t, filepath.Join(wtDir, "nested/subproj2_dir/hello.txt")); got != "subproj2 content" {
		t.Errorf("Unexpected subproj2 content: %q", got)
	}
}

func TestWorktreeSyncZeroCIPDPrebuiltProjectionAndGC(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	manifestRemote := t.TempDir()
	manifest := project.Manifest{
		Projects: []project.Project{
			{
				Name:   "manifest",
				Path:   "manifest_dir",
				Remote: manifestRemote,
			},
		},
		Packages: []project.Package{
			{
				Name:    gnPkgName,
				Path:    "prebuilt/tools/gn1",
				Version: gnV1,
			},
			{
				Name:    gnPkgName,
				Path:    "prebuilt/tools/gn2",
				Version: gnV1,
			},
		},
	}
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})

	root := t.TempDir()
	jiriRun := jiriInit(t, root, "-enable-lockfile=false")
	jiriRun("import", "manifest", manifestRemote)
	jiriRun("update")

	cipdBin := filepath.Join(root, jiri.RootMetaDir, "bin", "cipd")
	poisonCIPD := func() {
		t.Helper()
		if err := os.Remove(cipdBin); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cipdBin, []byte("#!/bin/sh\necho 'unexpected cipd invocation' >&2\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	restoreCIPD := func() {
		t.Helper()
		if err := os.Remove(cipdBin); err != nil {
			t.Fatal(err)
		}
		xtest.EnsureCIPDBinary(t, cipdBin)
	}

	// Poison cipd before worktree add and worktree sync to guarantee zero cipd invocations.
	poisonCIPD()

	wtDir := filepath.Join(t.TempDir(), "wt")
	jiriRun("worktree", "add", wtDir)

	parentGn1Inode := getInode(t, filepath.Join(root, "prebuilt/tools/gn1/gn"))
	wtGn1Inode := getInode(t, filepath.Join(wtDir, "prebuilt/tools/gn1/gn"))
	wtGn2Inode := getInode(t, filepath.Join(wtDir, "prebuilt/tools/gn2/gn"))
	if wtGn1Inode != parentGn1Inode || wtGn2Inode != parentGn1Inode {
		t.Errorf("Expected worktree gn binaries to share inode %d with parent cache, got %d and %d", parentGn1Inode, wtGn1Inode, wtGn2Inode)
	}

	// Steady-state no-op sync also succeeds without invoking cipd.
	jiriRunInDir(t, "", wtDir, "worktree", "sync")

	// Roll gn1 to gnV2 and remove gn2 from the manifest, update parent, then re-poison cipd.
	manifest.Packages = []project.Package{
		{
			Name:    gnPkgName,
			Path:    "prebuilt/tools/gn1",
			Version: gnV2,
		},
	}
	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})
	restoreCIPD()
	jiriRun("update")
	poisonCIPD()

	// Syncing the worktree projects gnV2 from the cache and garbage-collects gn2 without cipd.
	jiriRunInDir(t, "", wtDir, "worktree", "sync")

	parentGn1V2Inode := getInode(t, filepath.Join(root, "prebuilt/tools/gn1/gn"))
	if parentGn1V2Inode == parentGn1Inode {
		t.Fatal("Expected gnV2 to have a distinct inode from gnV1")
	}
	if got := getInode(t, filepath.Join(wtDir, "prebuilt/tools/gn1/gn")); got != parentGn1V2Inode {
		t.Errorf("Expected updated worktree gn1 inode %d, got %d", parentGn1V2Inode, got)
	}
	if fileExists(t, filepath.Join(wtDir, "prebuilt/tools/gn2")) {
		t.Error("Expected obsolete prebuilt/tools/gn2 to be garbage-collected in worktree")
	}
}

func TestWorktreeSyncConditionalHooks(t *testing.T) {
	t.Parallel()

	subprojRemote := t.TempDir()
	setupGitRepo(t, subprojRemote, map[string]any{
		"foo.txt": "v1",
	})
	hookScript := filepath.Join(subprojRemote, "hook.sh")
	writeFile(t, hookScript, "#!/bin/sh\necho ran >> ../hook_runs.txt\n")
	if err := os.Chmod(hookScript, 0o755); err != nil {
		t.Fatal(err)
	}
	runSubprocess(t, subprojRemote, "git", "add", "hook.sh")
	runSubprocess(t, subprojRemote, "git", "commit", "-m", "add hook")

	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest_dir",
					Remote: manifestRemote,
				},
				{
					Name:   "subproj",
					Path:   "subproj_dir",
					Remote: subprojRemote,
				},
			},
			Hooks: []project.Hook{
				{
					Name:        "record-run",
					Action:      "hook.sh",
					ProjectName: "subproj",
				},
			},
		},
	})

	root := t.TempDir()
	jiriRun := jiriInit(t, root)
	jiriRun("import", "manifest", manifestRemote)
	jiriRun("update")

	wtDir := filepath.Join(t.TempDir(), "wt")
	jiriRun("worktree", "add", wtDir)

	hookRunsCount := func() int {
		t.Helper()
		lines := strings.Fields(readFile(t, filepath.Join(wtDir, "hook_runs.txt")))
		return len(lines)
	}

	if got := hookRunsCount(); got != 1 {
		t.Fatalf("Expected hook to run once during worktree add, got %d", got)
	}

	// Re-syncing an already synced worktree must skip hooks.
	jiriRunInDir(t, "", wtDir, "worktree", "sync")
	if got := hookRunsCount(); got != 1 {
		t.Errorf("Expected no-op worktree sync to skip hooks (count 1), got %d", got)
	}

	// Advancing the parent checkout causes the next worktree sync to run hooks.
	updateGitRepo(t, subprojRemote, map[string]any{
		"foo.txt": "v2",
	})
	jiriRun("update")
	jiriRunInDir(t, "", wtDir, "worktree", "sync")
	if got := hookRunsCount(); got != 2 {
		t.Errorf("Expected worktree sync after parent update to run hooks (count 2), got %d", got)
	}
}

// verifyPackagesLink checks that the worktree's .jiri_root/packages is a
// symlink to the package cache at want.
func verifyPackagesLink(t *testing.T, want, wtDir string) {
	t.Helper()
	link := filepath.Join(wtDir, jiri.RootMetaDir, "packages")
	got, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("Readlink failed for %s: %s", link, err)
	}
	if got != want {
		t.Errorf("Expected %s to point to %s, got %s", link, want, got)
	}
	if _, err := os.Stat(link); err != nil {
		t.Errorf("Expected %s to resolve: %s", link, err)
	}
}

func TestWorktreeSyncLinksPackageCache(t *testing.T) {
	t.Parallel()

	root, jiriRun := setupWorktreeTest(t)
	wtDir := filepath.Join(t.TempDir(), "wt")
	jiriRun("worktree", "add", wtDir)
	link := filepath.Join(wtDir, jiri.RootMetaDir, "packages")
	defaultCache := filepath.Join(root, jiri.RootMetaDir, "packages")

	// Worktrees created before the link existed get it on their next sync.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	jiriRunInDir(t, "", wtDir, "worktree", "sync")
	verifyPackagesLink(t, defaultCache, wtDir)

	// A custom package cache path in the parent checkout repoints the link.
	customCache := t.TempDir()
	jiriRun("init", "-package-cache-path="+customCache, root)
	jiriRunInDir(t, "", wtDir, "worktree", "sync")
	verifyPackagesLink(t, customCache, wtDir)

	// A real directory is left alone, since it may hold the only copy of some
	// packages.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(link, 0755); err != nil {
		t.Fatal(err)
	}
	jiriRunInDir(t, "", wtDir, "worktree", "sync")
	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.IsDir() {
		t.Errorf("Expected %s to still be a directory, got mode %s", link, fi.Mode())
	}
}

func TestWorktreeSyncConfigPropagation(t *testing.T) {
	t.Parallel()

	root, jiriRun := setupWorktreeTest(t)
	wtDir := filepath.Join(t.TempDir(), "wt")
	jiriRun("worktree", "add", wtDir)

	if !fileExists(t, filepath.Join(wtDir, jiri.RootMetaDir, jiri.AttrsJSON)) {
		t.Errorf("Expected %s to be written even when manifest has zero packages", jiri.AttrsJSON)
	}

	jiriRun("init", "-keep-git-hooks=true", "-rewrite-sso-to-https=true", "-exclude-dirs=custom_out", "-exclude-dirs=custom_build", root)
	jiriRunInDir(t, "", wtDir, "worktree", "sync")

	wtCfg, err := jiri.ConfigFromFile(filepath.Join(wtDir, jiri.RootMetaDir, jiri.ConfigFile))
	if err != nil {
		t.Fatalf("ConfigFromFile failed: %v", err)
	}
	if !wtCfg.KeepGitHooks {
		t.Error("Expected KeepGitHooks=true to propagate to worktree config")
	}
	if !wtCfg.RewriteSsoToHttps {
		t.Error("Expected RewriteSsoToHttps=true to propagate to worktree config")
	}
	if !slices.Contains(wtCfg.ExcludeDirs, "custom_out") || !slices.Contains(wtCfg.ExcludeDirs, "custom_build") {
		t.Errorf("Expected ExcludeDirs to contain custom_out and custom_build, got %v", wtCfg.ExcludeDirs)
	}
	if wtCfg.WorktreeParentRoot != root {
		t.Errorf("WorktreeParentRoot = %q, want %q", wtCfg.WorktreeParentRoot, root)
	}
	wantUpdateID, err := jiri.GetParentUpdateID(root)
	if err != nil {
		t.Fatalf("GetParentUpdateID failed: %v", err)
	}
	if wantUpdateID == "" || wtCfg.WorktreeCurrentUpdateID != wantUpdateID {
		t.Errorf("WorktreeCurrentUpdateID = %q, want non-empty %q", wtCfg.WorktreeCurrentUpdateID, wantUpdateID)
	}

	// Removing parent .jiri_root/config must reset propagated settings in the
	// worktree back to defaults while preserving worktree identity fields.
	if err := os.Remove(filepath.Join(root, jiri.RootMetaDir, jiri.ConfigFile)); err != nil {
		t.Fatal(err)
	}
	jiriRunInDir(t, "", wtDir, "worktree", "sync")

	wtCfg, err = jiri.ConfigFromFile(filepath.Join(wtDir, jiri.RootMetaDir, jiri.ConfigFile))
	if err != nil {
		t.Fatalf("ConfigFromFile after parent config removal failed: %v", err)
	}
	if wtCfg.KeepGitHooks {
		t.Error("Expected KeepGitHooks to reset to false after parent config removal")
	}
	if wtCfg.RewriteSsoToHttps {
		t.Error("Expected RewriteSsoToHttps to reset to false after parent config removal")
	}
	if len(wtCfg.ExcludeDirs) != 0 {
		t.Errorf("Expected ExcludeDirs to reset to empty, got %v", wtCfg.ExcludeDirs)
	}
	if wtCfg.WorktreeParentRoot != root {
		t.Errorf("WorktreeParentRoot = %q, want %q", wtCfg.WorktreeParentRoot, root)
	}
	if wtCfg.WorktreeCurrentUpdateID != wantUpdateID {
		t.Errorf("WorktreeCurrentUpdateID = %q, want %q", wtCfg.WorktreeCurrentUpdateID, wantUpdateID)
	}
}

func TestWorktreeSyncManifestSymlinkAndRootProject(t *testing.T) {
	t.Parallel()

	t.Run("symlinked_jiri_manifest", func(t *testing.T) {
		t.Parallel()

		subprojRemote := t.TempDir()
		setupGitRepo(t, subprojRemote, map[string]any{
			"foo.txt": "v1",
		})
		extraRemote := t.TempDir()
		setupGitRepo(t, extraRemote, map[string]any{
			"extra_manifest": project.Manifest{
				Projects: []project.Project{
					{
						Name:   "extra",
						Path:   "extra_dir",
						Remote: extraRemote,
					},
				},
			},
		})
		manifestRemote := t.TempDir()
		setupGitRepo(t, manifestRemote, map[string]any{
			"manifest": project.Manifest{
				Projects: []project.Project{
					{
						Name:   "manifest",
						Path:   "manifest_dir",
						Remote: manifestRemote,
					},
					{
						Name:   "subproj",
						Path:   "subproj_dir",
						Remote: subprojRemote,
					},
				},
			},
		})

		extDir := t.TempDir()
		v1Path := filepath.Join(extDir, "manifest_v1.xml")
		v2Path := filepath.Join(extDir, "manifest_v2.xml")
		v1Bytes, err := (&project.Manifest{
			Imports: []project.Import{
				{Name: "manifest", Manifest: "manifest", Remote: manifestRemote},
			},
		}).ToBytes()
		if err != nil {
			t.Fatal(err)
		}
		v2Bytes, err := (&project.Manifest{
			Imports: []project.Import{
				{Name: "manifest", Manifest: "manifest", Remote: manifestRemote},
				{Name: "extra", Manifest: "extra_manifest", Remote: extraRemote},
			},
		}).ToBytes()
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, v1Path, string(v1Bytes))
		writeFile(t, v2Path, string(v2Bytes))

		root := t.TempDir()
		jiriRun := jiriInit(t, root)
		parentManifest := filepath.Join(root, jiri.JiriManifestFile)
		_ = os.Remove(parentManifest)
		if err := os.Symlink(v1Path, parentManifest); err != nil {
			t.Fatal(err)
		}
		jiriRun("update")

		wtDir := filepath.Join(t.TempDir(), "wt")
		jiriRun("worktree", "add", wtDir)

		assertSymlinkTarget := func(path, wantTarget string) {
			t.Helper()
			fi, err := os.Lstat(path)
			if err != nil {
				t.Fatalf("Lstat(%s) failed: %v", path, err)
			}
			if fi.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("Expected %s to be a symlink, got mode %v", path, fi.Mode())
			}
			gotTarget, err := os.Readlink(path)
			if err != nil {
				t.Fatalf("Readlink(%s) failed: %v", path, err)
			}
			if gotTarget != wantTarget {
				t.Errorf("Readlink(%s) = %q, want %q", path, gotTarget, wantTarget)
			}
		}

		wtManifest := filepath.Join(wtDir, jiri.JiriManifestFile)
		assertSymlinkTarget(wtManifest, v1Path)

		if err := os.Remove(parentManifest); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(v2Path, parentManifest); err != nil {
			t.Fatal(err)
		}
		jiriRun("update")
		jiriRunInDir(t, "", wtDir, "worktree", "sync")

		assertSymlinkTarget(wtManifest, v2Path)
		if !fileExists(t, filepath.Join(wtDir, "extra_dir")) {
			t.Error("Expected newly imported extra_dir to be provisioned in worktree")
		}
	})

	t.Run("root_project_tracking_jiri_manifest", func(t *testing.T) {
		t.Parallel()

		subprojRemote := t.TempDir()
		setupGitRepo(t, subprojRemote, map[string]any{
			"sub.txt": "v1",
		})

		rootRemote := t.TempDir()
		innerManifest := project.Manifest{
			Projects: []project.Project{
				{
					Name:   "fuchsia",
					Path:   ".",
					Remote: rootRemote,
				},
			},
		}
		setupGitRepo(t, rootRemote, map[string]any{
			"manifest": innerManifest,
		})

		root := t.TempDir()
		jiriRun := jiriInit(t, root)
		jiriRun("import", "-name=fuchsia", "manifest", rootRemote)
		jiriRun("update")

		// Track .jiri_manifest inside the root git repository and advance to rev1.
		topManifestV1 := readFile(t, filepath.Join(root, jiri.JiriManifestFile))
		updateGitRepo(t, rootRemote, map[string]any{
			jiri.JiriManifestFile: topManifestV1,
		})
		runSubprocess(t, root, "git", "fetch", "origin")
		runSubprocess(t, root, "git", "checkout", "--detach", "-f", "origin/main")
		jiriRun("update")

		wtDir := filepath.Join(t.TempDir(), "wt-root")
		jiriRun("worktree", "add", wtDir)

		// Advance the root repository with a commit that modifies .jiri_manifest
		// and adds subproj.
		innerManifest.Projects = append(innerManifest.Projects, project.Project{
			Name:   "subproj",
			Path:   "subproj_dir",
			Remote: subprojRemote,
		})
		topManifestV2 := "<!-- updated -->\n" + topManifestV1
		updateGitRepo(t, rootRemote, map[string]any{
			"manifest":            innerManifest,
			jiri.JiriManifestFile: topManifestV2,
		})
		jiriRun("update")

		jiriRunInDir(t, "", wtDir, "worktree", "sync")

		if got, want := currentRevision(t, wtDir), currentRevision(t, root); got != want {
			t.Errorf("Worktree root revision = %s, want %s", got, want)
		}
		if got := readFile(t, filepath.Join(wtDir, jiri.JiriManifestFile)); got != topManifestV2 {
			t.Errorf("Worktree .jiri_manifest = %q, want %q", got, topManifestV2)
		}
		if got := readFile(t, filepath.Join(wtDir, "subproj_dir", "sub.txt")); got != "v1" {
			t.Errorf("subproj content = %q, want %q", got, "v1")
		}
	})
}

func TestWorktreeSyncSnapshotRecoveryAndPathCollision(t *testing.T) {
	t.Parallel()

	t.Run("recovers_valid_project_missing_from_worktree_snapshot", func(t *testing.T) {
		t.Parallel()

		subproj1Remote := t.TempDir()
		setupGitRepo(t, subproj1Remote, map[string]any{"a.txt": "v1"})
		subproj2Remote := t.TempDir()
		setupGitRepo(t, subproj2Remote, map[string]any{"b.txt": "v1"})

		manifestRemote := t.TempDir()
		manifest := project.Manifest{
			Projects: []project.Project{
				{Name: "manifest", Path: "manifest_dir", Remote: manifestRemote},
				{Name: "subproj1", Path: "subproj1_dir", Remote: subproj1Remote},
				{Name: "subproj2", Path: "subproj2_dir", Remote: subproj2Remote},
			},
		}
		setupGitRepo(t, manifestRemote, map[string]any{"manifest": manifest})

		root := t.TempDir()
		jiriRun := jiriInit(t, root)
		jiriRun("import", "manifest", manifestRemote)
		jiriRun("update")

		wtDir := filepath.Join(t.TempDir(), "wt")
		jiriRun("worktree", "add", wtDir)

		// Rewrite the worktree snapshot to omit subproj2 while leaving subproj2_dir intact on disk.
		wtLatest := filepath.Join(wtDir, jiri.RootMetaDir, "update_history", "latest")
		snapManifest, err := project.ManifestFromBytes([]byte(readFile(t, wtLatest)))
		if err != nil {
			t.Fatal(err)
		}
		snapManifest.Projects = slices.DeleteFunc(snapManifest.Projects, func(p project.Project) bool {
			return p.Name == "subproj2"
		})
		snapBytes, err := snapManifest.ToBytes()
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, wtLatest, string(snapBytes))

		updateGitRepo(t, subproj2Remote, map[string]any{"b.txt": "v2"})
		jiriRun("update")
		jiriRunInDir(t, "", wtDir, "worktree", "sync")

		if got := readFile(t, filepath.Join(wtDir, "subproj2_dir", "b.txt")); got != "v2" {
			t.Errorf("Recovered subproj2 b.txt = %q, want %q", got, "v2")
		}
		if !strings.Contains(readFile(t, wtLatest), `name="subproj2"`) {
			t.Error("Expected recovered subproj2 to be recorded in updated worktree snapshot")
		}
	})

	t.Run("rejects_unrelated_project_occupying_target_path", func(t *testing.T) {
		t.Parallel()

		oldRemote := t.TempDir()
		setupGitRepo(t, oldRemote, map[string]any{"old.txt": "old content"})
		newRemote := t.TempDir()
		setupGitRepo(t, newRemote, map[string]any{"new.txt": "new content"})

		manifestRemote := t.TempDir()
		manifest := project.Manifest{
			Projects: []project.Project{
				{Name: "manifest", Path: "manifest_dir", Remote: manifestRemote},
				{Name: "old-proj", Path: "old_dir", Remote: oldRemote},
			},
		}
		setupGitRepo(t, manifestRemote, map[string]any{"manifest": manifest})

		root := t.TempDir()
		jiriRun := jiriInit(t, root)
		jiriRun("import", "manifest", manifestRemote)
		jiriRun("update")

		wtDir := filepath.Join(t.TempDir(), "wt")
		jiriRun("worktree", "add", wtDir)

		oldRev := currentRevision(t, filepath.Join(wtDir, "old_dir"))

		// Move old-proj in the worktree to shared_dir, repair its gitlink, and
		// omit old-proj from the worktree snapshot so tryLoadProjectAtPath discovers it.
		wtSharedDir := filepath.Join(wtDir, "shared_dir")
		if err := os.Rename(filepath.Join(wtDir, "old_dir"), wtSharedDir); err != nil {
			t.Fatal(err)
		}
		runSubprocess(t, filepath.Join(root, "old_dir"), "git", "worktree", "repair", wtSharedDir)

		wtLatest := filepath.Join(wtDir, jiri.RootMetaDir, "update_history", "latest")
		snapManifest, err := project.ManifestFromBytes([]byte(readFile(t, wtLatest)))
		if err != nil {
			t.Fatal(err)
		}
		snapManifest.Projects = slices.DeleteFunc(snapManifest.Projects, func(p project.Project) bool {
			return p.Name == "old-proj"
		})
		snapBytes, err := snapManifest.ToBytes()
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, wtLatest, string(snapBytes))

		// Add unrelated new-proj at shared_dir in the manifest and update parent.
		manifest.Projects = append(manifest.Projects, project.Project{
			Name:   "new-proj",
			Path:   "shared_dir",
			Remote: newRemote,
		})
		updateGitRepo(t, manifestRemote, map[string]any{"manifest": manifest})
		jiriRun("update")

		errOut := jiriMustFailInDir(t, "", wtDir, "worktree", "sync")
		if !strings.Contains(errOut, "already occupied") || !strings.Contains(errOut, "old-proj") {
			t.Errorf("Expected path collision error mentioning old-proj, got: %s", errOut)
		}
		if got := currentRevision(t, wtSharedDir); got != oldRev {
			t.Errorf("Unrelated project at shared_dir was mutated: rev = %s, want %s", got, oldRev)
		}
		if got := readFile(t, filepath.Join(wtSharedDir, "old.txt")); got != "old content" {
			t.Errorf("old.txt = %q, want 'old content'", got)
		}
	})

	t.Run("recovers_already_moved_project_with_stale_snapshot_path", func(t *testing.T) {
		t.Parallel()

		movedRemote := t.TempDir()
		setupGitRepo(t, movedRemote, map[string]any{"moved.txt": "v1"})

		manifestRemote := t.TempDir()
		manifest := project.Manifest{
			Projects: []project.Project{
				{Name: "manifest", Path: "manifest_dir", Remote: manifestRemote},
				{Name: "moved-proj", Path: "old_dir", Remote: movedRemote},
			},
		}
		setupGitRepo(t, manifestRemote, map[string]any{"manifest": manifest})

		root := t.TempDir()
		jiriRun := jiriInit(t, root)
		jiriRun("import", "manifest", manifestRemote)
		jiriRun("update")

		wtDir := filepath.Join(t.TempDir(), "wt")
		jiriRun("worktree", "add", wtDir)

		// Move moved-proj to nested/new_dir and advance its revision in the parent checkout.
		updateGitRepo(t, movedRemote, map[string]any{"moved.txt": "v2"})
		manifest.Projects[1].Path = "nested/new_dir"
		updateGitRepo(t, manifestRemote, map[string]any{"manifest": manifest})
		jiriRun("update")

		// Simulate an interrupted sync where old_dir was already moved to nested/new_dir
		// with repaired gitlinks in the worktree while update_history/latest still lists old_dir.
		wtNewDir := filepath.Join(wtDir, "nested", "new_dir")
		if err := os.MkdirAll(filepath.Dir(wtNewDir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(wtDir, "old_dir"), wtNewDir); err != nil {
			t.Fatal(err)
		}
		runSubprocess(t, filepath.Join(root, "nested", "new_dir"), "git", "worktree", "repair", wtNewDir)

		wtLatest := filepath.Join(wtDir, jiri.RootMetaDir, "update_history", "latest")
		if !strings.Contains(readFile(t, wtLatest), `path="old_dir"`) {
			t.Fatal("Expected worktree snapshot to still list old_dir before recovery sync")
		}

		jiriRunInDir(t, "", wtDir, "worktree", "sync")

		if got := readFile(t, filepath.Join(wtNewDir, "moved.txt")); got != "v2" {
			t.Errorf("Recovered moved.txt = %q, want %q", got, "v2")
		}
		wantRev := currentRevision(t, filepath.Join(root, "nested", "new_dir"))
		if got := currentRevision(t, wtNewDir); got != wantRev {
			t.Errorf("Recovered revision = %s, want %s", got, wantRev)
		}
		if got := strings.TrimSpace(runSubprocess(t, wtNewDir, "git", "rev-parse", "JIRI_HEAD")); got != wantRev {
			t.Errorf("Recovered JIRI_HEAD = %s, want %s", got, wantRev)
		}
		wtLatestAfter := readFile(t, wtLatest)
		if !strings.Contains(wtLatestAfter, `path="nested/new_dir"`) || strings.Contains(wtLatestAfter, "old_dir") {
			t.Errorf("Expected worktree snapshot to update path to nested/new_dir, got:\n%s", wtLatestAfter)
		}
	})

	t.Run("rejects_unrelated_project_at_moved_destination_when_old_path_missing", func(t *testing.T) {
		t.Parallel()

		movedRemote := t.TempDir()
		setupGitRepo(t, movedRemote, map[string]any{"moved.txt": "v1"})
		otherRemote := t.TempDir()
		setupGitRepo(t, otherRemote, map[string]any{"other.txt": "other content"})

		manifestRemote := t.TempDir()
		manifest := project.Manifest{
			Projects: []project.Project{
				{Name: "manifest", Path: "manifest_dir", Remote: manifestRemote},
				{Name: "moved-proj", Path: "old_dir", Remote: movedRemote},
				{Name: "other-proj", Path: "other_dir", Remote: otherRemote},
			},
		}
		setupGitRepo(t, manifestRemote, map[string]any{"manifest": manifest})

		root := t.TempDir()
		jiriRun := jiriInit(t, root)
		jiriRun("import", "manifest", manifestRemote)
		jiriRun("update")

		wtDir := filepath.Join(t.TempDir(), "wt")
		jiriRun("worktree", "add", wtDir)

		otherRev := currentRevision(t, filepath.Join(wtDir, "other_dir"))
		otherJiriHead := strings.TrimSpace(runSubprocess(t, filepath.Join(wtDir, "other_dir"), "git", "rev-parse", "JIRI_HEAD"))

		// Remove old_dir in the worktree and place unrelated other-proj at new_dir while
		// the worktree snapshot still lists moved-proj at old_dir.
		if err := os.RemoveAll(filepath.Join(wtDir, "old_dir")); err != nil {
			t.Fatal(err)
		}
		runSubprocess(t, filepath.Join(root, "old_dir"), "git", "worktree", "prune")
		wtNewDir := filepath.Join(wtDir, "new_dir")
		if err := os.Rename(filepath.Join(wtDir, "other_dir"), wtNewDir); err != nil {
			t.Fatal(err)
		}
		runSubprocess(t, filepath.Join(root, "other_dir"), "git", "worktree", "repair", wtNewDir)

		// Move moved-proj to new_dir (and drop other-proj) in the manifest, then update parent.
		updateGitRepo(t, movedRemote, map[string]any{"moved.txt": "v2"})
		manifest.Projects = []project.Project{
			{Name: "manifest", Path: "manifest_dir", Remote: manifestRemote},
			{Name: "moved-proj", Path: "new_dir", Remote: movedRemote},
		}
		updateGitRepo(t, manifestRemote, map[string]any{"manifest": manifest})
		jiriRun("update")

		errOut := jiriMustFailInDir(t, "", wtDir, "worktree", "sync")
		if !strings.Contains(errOut, "already occupied") || !strings.Contains(errOut, "other-proj") {
			t.Errorf("Expected path collision error mentioning other-proj, got: %s", errOut)
		}
		if got := currentRevision(t, wtNewDir); got != otherRev {
			t.Errorf("Unrelated project HEAD was mutated: got %s, want %s", got, otherRev)
		}
		if got := strings.TrimSpace(runSubprocess(t, wtNewDir, "git", "rev-parse", "JIRI_HEAD")); got != otherJiriHead {
			t.Errorf("Unrelated project JIRI_HEAD was mutated: got %s, want %s", got, otherJiriHead)
		}
		if got := strings.TrimSpace(runSubprocess(t, wtNewDir, "git", "rev-parse", "refs/remotes/jiri/head")); got != otherJiriHead {
			t.Errorf("Unrelated project refs/remotes/jiri/head was mutated: got %s, want %s", got, otherJiriHead)
		}
		if got := readFile(t, filepath.Join(wtNewDir, "other.txt")); got != "other content" {
			t.Errorf("other.txt = %q, want %q", got, "other content")
		}
	})
}

func TestWorktreeSyncFallbackToFetchPackages(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	manifestRemote := t.TempDir()
	manifest := project.Manifest{
		Projects: []project.Project{
			{
				Name:   "manifest",
				Path:   "manifest_dir",
				Remote: manifestRemote,
			},
		},
		Packages: []project.Package{
			{
				Name:    gnPkgName,
				Path:    "prebuilt/tools/gn1",
				Version: gnV1,
			},
		},
	}
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})

	root := t.TempDir()
	jiriRun := jiriInit(t, root, "-enable-lockfile=false")
	jiriRun("import", "manifest", manifestRemote)
	jiriRun("update", "-fetch-packages=false")

	if fileExists(t, filepath.Join(root, "prebuilt/tools/gn1/gn")) {
		t.Fatal("Expected parent prebuilt/tools/gn1/gn to be absent when -fetch-packages=false")
	}

	// worktree add falls back to FetchPackages before <wt>/.jiri_manifest is written.
	wtDir := filepath.Join(t.TempDir(), "wt")
	jiriRun("worktree", "add", wtDir)

	wtGn1V1Inode := getInode(t, filepath.Join(wtDir, "prebuilt/tools/gn1/gn"))

	// Roll gn1 to gnV2 and add gn2 in the manifest while keeping parent package stamps absent.
	manifest.Packages = []project.Package{
		{
			Name:    gnPkgName,
			Path:    "prebuilt/tools/gn1",
			Version: gnV2,
		},
		{
			Name:    gnPkgName,
			Path:    "prebuilt/tools/gn2",
			Version: gnV2,
		},
	}
	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})
	jiriRun("update", "-fetch-packages=false")

	// worktree sync falls back to FetchPackages using activePkgs even before <wt>/.jiri_manifest updates.
	jiriRunInDir(t, "", wtDir, "worktree", "sync")

	wtGn1V2Inode := getInode(t, filepath.Join(wtDir, "prebuilt/tools/gn1/gn"))
	if wtGn1V2Inode == wtGn1V1Inode {
		t.Error("Expected prebuilt/tools/gn1/gn in worktree to update from gnV1 to gnV2")
	}
	if !fileExists(t, filepath.Join(wtDir, "prebuilt/tools/gn2/gn")) {
		t.Error("Expected newly added prebuilt/tools/gn2/gn to be fetched into worktree")
	}
}

func TestWorktreeSyncUnappliedLocalManifestPathChange(t *testing.T) {
	t.Parallel()

	subprojRemote := t.TempDir()
	setupGitRepo(t, subprojRemote, map[string]any{
		"foo.txt": "v1",
	})
	hookScript := filepath.Join(subprojRemote, "hook.sh")
	writeFile(t, hookScript, "#!/bin/sh\npwd > ../hook_dir.txt\n")
	if err := os.Chmod(hookScript, 0o755); err != nil {
		t.Fatal(err)
	}
	runSubprocess(t, subprojRemote, "git", "add", "hook.sh")
	runSubprocess(t, subprojRemote, "git", "commit", "-m", "add hook")

	manifestRemote := t.TempDir()
	manifest := project.Manifest{
		Projects: []project.Project{
			{
				Name:   "manifest",
				Path:   "manifest_dir",
				Remote: manifestRemote,
			},
			{
				Name:   "subproj",
				Path:   "subproj_dir_old",
				Remote: subprojRemote,
			},
		},
		Hooks: []project.Hook{
			{
				Name:        "record-dir",
				Action:      "hook.sh",
				ProjectName: "subproj",
			},
		},
	}
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})

	root := t.TempDir()
	jiriRun := jiriInit(t, root)
	jiriRun("import", "manifest", manifestRemote)
	jiriRun("update")

	wtDir := filepath.Join(t.TempDir(), "wt1")
	jiriRun("worktree", "add", wtDir)
	if err := os.Remove(filepath.Join(wtDir, "hook_dir.txt")); err != nil {
		t.Fatal(err)
	}

	// Edit the local manifest in parent to change subproj's path WITHOUT running jiri update yet.
	manifest.Projects[1].Path = "nested/subproj_dir_unapplied"
	manifestBytes, err := manifest.ToBytes()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "manifest_dir", "manifest"), string(manifestBytes))

	// Force writeJiriRevisionFiles (via JIRI_LAST_BASE) and RunHooks (via .jiri_manifest change) to run.
	wtSubprojGitDir := strings.TrimSpace(runSubprocess(t, filepath.Join(wtDir, "subproj_dir_old"), "git", "rev-parse", "--git-dir"))
	if !filepath.IsAbs(wtSubprojGitDir) {
		wtSubprojGitDir = filepath.Join(wtDir, "subproj_dir_old", wtSubprojGitDir)
	}
	writeFile(t, filepath.Join(wtSubprojGitDir, "JIRI_LAST_BASE"), "0123456789abcdef0123456789abcdef01234567\n")
	parentTopManifest := filepath.Join(root, jiri.JiriManifestFile)
	writeFile(t, parentTopManifest, "<!-- trigger -->\n"+readFile(t, parentTopManifest))

	jiriRunInDir(t, "", wtDir, "worktree", "sync")

	wantOldWtPath, err := filepath.EvalSymlinks(filepath.Join(wtDir, "subproj_dir_old"))
	if err != nil {
		t.Fatal(err)
	}
	gotHookDir, err := filepath.EvalSymlinks(strings.TrimSpace(readFile(t, filepath.Join(wtDir, "hook_dir.txt"))))
	if err != nil {
		t.Fatal(err)
	}
	if gotHookDir != wantOldWtPath {
		t.Errorf("Hook ActionPath = %q, want actual on-disk path %q", gotHookDir, wantOldWtPath)
	}

	wtLatest := readFile(t, filepath.Join(wtDir, jiri.RootMetaDir, "update_history", "latest"))
	if !strings.Contains(wtLatest, `path="subproj_dir_old"`) || strings.Contains(wtLatest, "subproj_dir_unapplied") {
		t.Errorf("Expected worktree snapshot to record on-disk path subproj_dir_old, got:\n%s", wtLatest)
	}

	// Provisioning a brand-new worktree while the local manifest edit is still unapplied must also succeed.
	wtDir2 := filepath.Join(t.TempDir(), "wt2")
	jiriRun("worktree", "add", wtDir2)
	if !fileExists(t, filepath.Join(wtDir2, "subproj_dir_old", "foo.txt")) {
		t.Error("Expected newly added worktree to provision subproj at parent's on-disk path subproj_dir_old")
	}

	// Once jiri update -local-manifest applies the move in parent, syncing wt1 relocates it cleanly.
	jiriRun("update", "-local-manifest")
	jiriRunInDir(t, "", wtDir, "worktree", "sync")
	if !fileExists(t, filepath.Join(wtDir, "nested", "subproj_dir_unapplied", "foo.txt")) {
		t.Error("Expected worktree project to relocate to nested/subproj_dir_unapplied after parent update")
	}
}

func TestWorktreeSyncPartialSnapshotAndSubdirRecovery(t *testing.T) {
	t.Parallel()

	t.Run("preserves_parent_revision_for_unpinned_project_on_partial_parent_snapshot", func(t *testing.T) {
		t.Parallel()

		unpinnedRemote := t.TempDir()
		setupGitRepo(t, unpinnedRemote, map[string]any{"u.txt": "v1"})

		manifestRemote := t.TempDir()
		manifest := project.Manifest{
			Projects: []project.Project{
				{Name: "manifest", Path: "manifest_dir", Remote: manifestRemote},
				{Name: "unpinned-proj", Path: "unpinned_dir", Remote: unpinnedRemote},
			},
		}
		setupGitRepo(t, manifestRemote, map[string]any{"manifest": manifest})

		root := t.TempDir()
		jiriRun := jiriInit(t, root)
		jiriRun("import", "manifest", manifestRemote)
		jiriRun("update")

		v1Rev := currentRevision(t, filepath.Join(root, "unpinned_dir"))

		wtDir := filepath.Join(t.TempDir(), "wt")
		jiriRun("worktree", "add", wtDir)

		// Advance unpinnedRemote's main branch to v2 and fetch it into the shared
		// repo so refs/remotes/origin/main points to v2 while parent stays at v1.
		updateGitRepo(t, unpinnedRemote, map[string]any{"u.txt": "v2"})
		runSubprocess(t, filepath.Join(root, "unpinned_dir"), "git", "fetch", "origin")

		// Rewrite parent's update_history/latest so it omits unpinned-proj and
		// includes a stale missing project, triggering the !allExist FullScan fallback.
		parentLatest := filepath.Join(root, jiri.RootMetaDir, "update_history", "latest")
		snapManifest, err := project.ManifestFromBytes([]byte(readFile(t, parentLatest)))
		if err != nil {
			t.Fatal(err)
		}
		snapManifest.Projects = slices.DeleteFunc(snapManifest.Projects, func(p project.Project) bool {
			return p.Name == "unpinned-proj"
		})
		snapManifest.Projects = append(snapManifest.Projects, project.Project{
			Name:   "stale-missing",
			Path:   "missing_dir",
			Remote: unpinnedRemote,
		})
		snapBytes, err := snapManifest.ToBytes()
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, parentLatest, string(snapBytes))

		jiriRunInDir(t, "", wtDir, "worktree", "sync")

		if got := currentRevision(t, filepath.Join(wtDir, "unpinned_dir")); got != v1Rev {
			t.Errorf("unpinned_dir revision = %s, want parent revision %s (not origin/main)", got, v1Rev)
		}
		if got := readFile(t, filepath.Join(wtDir, "unpinned_dir", "u.txt")); got != "v1" {
			t.Errorf("u.txt = %q, want %q", got, "v1")
		}
	})

	t.Run("recovers_already_moved_project_into_own_subdirectory", func(t *testing.T) {
		t.Parallel()

		movedRemote := t.TempDir()
		setupGitRepo(t, movedRemote, map[string]any{"moved.txt": "v1"})

		manifestRemote := t.TempDir()
		manifest := project.Manifest{
			Projects: []project.Project{
				{Name: "manifest", Path: "manifest_dir", Remote: manifestRemote},
				{Name: "moved-proj", Path: "old_dir", Remote: movedRemote},
			},
		}
		setupGitRepo(t, manifestRemote, map[string]any{"manifest": manifest})

		root := t.TempDir()
		jiriRun := jiriInit(t, root)
		jiriRun("import", "manifest", manifestRemote)
		jiriRun("update")

		wtDir := filepath.Join(t.TempDir(), "wt")
		jiriRun("worktree", "add", wtDir)

		// Move moved-proj into a subdirectory of its previous path (old_dir -> old_dir/sub).
		updateGitRepo(t, movedRemote, map[string]any{"moved.txt": "v2"})
		manifest.Projects[1].Path = "old_dir/sub"
		updateGitRepo(t, manifestRemote, map[string]any{"manifest": manifest})
		jiriRun("update")

		// Simulate an interrupted sync where old_dir was already relocated to old_dir/sub
		// (so old_dir still exists on disk as the parent directory, without .git) while
		// the worktree's update_history/latest still records path="old_dir".
		wtSwapDir := filepath.Join(wtDir, "old_dir.swap")
		wtSubDir := filepath.Join(wtDir, "old_dir", "sub")
		if err := os.Rename(filepath.Join(wtDir, "old_dir"), wtSwapDir); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wtDir, "old_dir"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(wtSwapDir, wtSubDir); err != nil {
			t.Fatal(err)
		}
		runSubprocess(t, filepath.Join(root, "old_dir", "sub"), "git", "worktree", "repair", wtSubDir)

		wtLatest := filepath.Join(wtDir, jiri.RootMetaDir, "update_history", "latest")
		if !strings.Contains(readFile(t, wtLatest), `path="old_dir"`) {
			t.Fatal("Expected worktree snapshot to still list old_dir before recovery sync")
		}

		jiriRunInDir(t, "", wtDir, "worktree", "sync")

		if got := readFile(t, filepath.Join(wtSubDir, "moved.txt")); got != "v2" {
			t.Errorf("Recovered moved.txt = %q, want %q", got, "v2")
		}
		wtLatestAfter := readFile(t, wtLatest)
		if !strings.Contains(wtLatestAfter, `path="old_dir/sub"`) {
			t.Errorf("Expected worktree snapshot to update path to old_dir/sub, got:\n%s", wtLatestAfter)
		}
	})
}
