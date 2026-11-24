// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/gitutil"
	"go.fuchsia.dev/jiri/jiritest/xtest"
)

// TestUpdateOrCreateCacheConcurrent verifies that concurrent
// updateOrCreateCache calls for the same cache directory, as made when
// LoadWorktreePackageIndex loads several worktree manifests that are missing
// the same manifest project, are serialized rather than racing to create and
// configure one git repository.
func TestUpdateOrCreateCacheConcurrent(t *testing.T) {
	t.Parallel()
	ctx := xtest.NewContext(t)

	remote := filepath.Join(t.TempDir(), "remote")
	if err := gitutil.New().Init(ctx, remote); err != nil {
		t.Fatal(err)
	}
	scm := gitutil.New(gitutil.RootDirOpt(remote))
	if err := scm.CommitWithMessage(ctx, "initial commit"); err != nil {
		t.Fatal(err)
	}
	rev, err := scm.CurrentRevision(ctx)
	if err != nil {
		t.Fatal(err)
	}

	cacheDir := filepath.Join(t.TempDir(), "cache")
	const numCallers = 8
	errs := make([]error, numCallers)
	var wg sync.WaitGroup
	for i := range numCallers {
		wg.Go(func() {
			errs[i] = updateOrCreateCache(ctx, cacheDir, remote, rev, 0)
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("updateOrCreateCache call %d failed: %v", i, err)
		}
	}

	if !gitutil.New(gitutil.RootDirOpt(cacheDir)).IsRevAvailable(ctx, remote, rev) {
		t.Errorf("revision %s isn't available in cache %s", rev, cacheDir)
	}
}

// TestApplyGitHooks verifies that applyGitHooks, which handles projects
// concurrently, applies hooks to every project and returns the error for the
// first failing operation.
func TestApplyGitHooks(t *testing.T) {
	t.Parallel()
	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	// Use fewer jobs than projects so that the concurrency limit binds.
	checkout.Jobs = 3

	hooksDir := filepath.Join(checkout.Root, "githooks")
	if err := os.MkdirAll(filepath.Join(hooksDir, "lib"), 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"pre-push": "pre-push hook", "lib/helper": "helper"} {
		if err := os.WriteFile(filepath.Join(hooksDir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	const numProjects = 8
	var ops []operation
	for i := range numProjects {
		path := filepath.Join(checkout.Root, fmt.Sprintf("project-%d", i))
		if err := gitutil.New().Init(ctx, path); err != nil {
			t.Fatal(err)
		}
		p := Project{Name: fmt.Sprintf("project-%d", i), Path: path}
		if i%2 == 0 {
			p.GitHooks = hooksDir
		}
		if i == 1 {
			p.LocalConfig.NoUpdate = true
		}
		ops = append(ops, nullOperation{commonOperation{project: p}})
	}
	// Operations for projects that were deleted, or whose path is no longer
	// the top level of a git repository, are skipped.
	ops = append(ops,
		nullOperation{commonOperation{project: Project{Name: "deleted", Path: filepath.Join(checkout.Root, "deleted"), GitHooks: hooksDir}}},
		nullOperation{commonOperation{project: Project{Name: "subdir", Path: filepath.Join(checkout.Root, "project-0", "subdir"), GitHooks: hooksDir}}},
	)
	if err := os.MkdirAll(filepath.Join(checkout.Root, "project-0", "subdir"), 0755); err != nil {
		t.Fatal(err)
	}

	if err := applyGitHooks(ctx, ops); err != nil {
		t.Fatalf("applyGitHooks() failed: %v", err)
	}

	checkHooks := func(t *testing.T, i int) {
		t.Helper()
		gitHooks := filepath.Join(checkout.Root, fmt.Sprintf("project-%d", i), ".git", "hooks")
		commitMsg, err := os.ReadFile(filepath.Join(gitHooks, "commit-msg"))
		if wantCommitMsg := i != 1; wantCommitMsg {
			if err != nil || !bytes.Equal(commitMsg, commitMsgHookBytes) {
				t.Errorf("project-%d: commit-msg hook not written (err: %v)", i, err)
			}
		} else if err == nil {
			t.Errorf("project-%d: commit-msg hook written for a no-update project", i)
		}
		for name, want := range map[string]string{"pre-push": "pre-push hook", "lib/helper": "helper"} {
			got, err := os.ReadFile(filepath.Join(gitHooks, name))
			if i%2 == 0 {
				if err != nil || string(got) != want {
					t.Errorf("project-%d: hook %s: got %q (err: %v), want %q", i, name, got, err, want)
				}
			} else if err == nil {
				t.Errorf("project-%d: hook %s copied for a project without githooks", i, name)
			}
		}
	}
	for i := range numProjects {
		checkHooks(t, i)
	}
	if _, err := os.Stat(filepath.Join(checkout.Root, "deleted")); !os.IsNotExist(err) {
		t.Errorf("deleted project was created (err: %v)", err)
	}
	if _, err := os.Stat(filepath.Join(checkout.Root, "project-0", "subdir", ".git")); !os.IsNotExist(err) {
		t.Errorf("hooks applied to subdirectory of a project (err: %v)", err)
	}

	// The error for the first failing operation is returned, and hooks are
	// still applied to the projects of other operations.
	for i := range numProjects {
		hooks := filepath.Join(checkout.Root, fmt.Sprintf("project-%d", i), ".git", "hooks")
		if err := os.RemoveAll(hooks); err != nil {
			t.Fatal(err)
		}
	}
	failing := slices.Clone(ops)
	for _, i := range []int{3, 5} {
		p := failing[i].Project()
		p.GitHooks = filepath.Join(checkout.Root, fmt.Sprintf("missing-%d", i))
		failing[i] = nullOperation{commonOperation{project: p}}
	}
	err := applyGitHooks(ctx, failing)
	if err == nil || !strings.Contains(err.Error(), "missing-3") {
		t.Errorf("applyGitHooks() with failing operations: got error %v, want one for missing-3", err)
	}
	for _, i := range []int{0, 2, 4, 6, 7} {
		checkHooks(t, i)
	}
}

func TestCopyDirectoryTreeWithOverwrite_ReadOnlyAndOverlay(t *testing.T) {
	t.Parallel()

	externalTarget := filepath.Join(t.TempDir(), "external_dir")
	if err := os.MkdirAll(externalTarget, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(externalTarget, "keep.txt"), []byte("external"), 0644); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(t.TempDir(), "dst")
	// Pre-populate a stamped nested child destination that must be preserved.
	nestedDst := filepath.Join(dst, "nested_child")
	if err := os.MkdirAll(nestedDst, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedDst, "child.txt"), []byte("preserve"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := NewCacheStamp(nestedDst).Write(WorkspaceDestination{
		RelPath: "prebuilt/parent/nested_child",
		Instances: []PackageCacheInstance{{
			Name:       "fuchsia/child",
			Version:    "v1",
			InstanceID: "1111111111111111111111111111111111111111111",
		}},
	}); err != nil {
		t.Fatal(err)
	}

	wantMtime1 := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	wantMtime2 := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)

	src1 := filepath.Join(t.TempDir(), "inst1")
	roSub := filepath.Join(src1, "ro_dir")
	if err := os.MkdirAll(roSub, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roSub, "shared.txt"), []byte("v1"), 0444); err != nil {
		t.Fatal(err)
	}
	only1Path := filepath.Join(roSub, "only1.txt")
	if err := os.WriteFile(only1Path, []byte("one"), 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(only1Path, wantMtime1, wantMtime1); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roSub, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roSub, 0755) })
	// File and directory symlinks (including a symlink to a stamped directory)
	// that src2 will replace with real directories.
	if err := os.WriteFile(filepath.Join(src1, "file_to_dir"), []byte("old-file"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalTarget, filepath.Join(src1, "sym_to_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(nestedDst, filepath.Join(src1, "sym_to_stamped_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nonexistent-target", filepath.Join(src1, "dangling_to_dir")); err != nil {
		t.Fatal(err)
	}
	// Subdir that will be made read-only in dst before src2 replaces it with a regular file.
	dirToFile := filepath.Join(src1, "dir_to_file", "sub")
	if err := os.MkdirAll(dirToFile, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirToFile, "old.txt"), []byte("old"), 0444); err != nil {
		t.Fatal(err)
	}

	src2 := filepath.Join(t.TempDir(), "inst2")
	for _, dir := range []string{"ro_dir", "nested_child", "file_to_dir", "sym_to_dir", "sym_to_stamped_dir", "dangling_to_dir"} {
		if err := os.MkdirAll(filepath.Join(src2, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	shared2Path := filepath.Join(src2, "ro_dir", "shared.txt")
	if err := os.WriteFile(shared2Path, []byte("v2"), 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(shared2Path, wantMtime2, wantMtime2); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src2, "nested_child", "child.txt"), []byte("clobber"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src2, "file_to_dir", "new.txt"), []byte("from-dir"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src2, "sym_to_dir", "in_overlay.txt"), []byte("overlay"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src2, "sym_to_stamped_dir", "replaced.txt"), []byte("replaced"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src2, "dangling_to_dir", "in_dangling.txt"), []byte("dangling"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src2, "dir_to_file"), []byte("now-a-file"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := copyDirectoryTreeWithOverwrite(src1, dst); err != nil {
		t.Fatalf("copyDirectoryTreeWithOverwrite(src1) failed: %v", err)
	}
	// Restrict dst/dir_to_file/sub to 0555 so overlaying src2's regular file
	// exercises makeDirectoriesWritable before os.RemoveAll.
	dstDirToFileSub := filepath.Join(dst, "dir_to_file", "sub")
	if err := os.Chmod(dstDirToFileSub, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dstDirToFileSub, 0755) })

	if err := copyDirectoryTreeWithOverwrite(src2, dst); err != nil {
		t.Fatalf("copyDirectoryTreeWithOverwrite(src2) overlay failed: %v", err)
	}

	dstShared := filepath.Join(dst, "ro_dir", "shared.txt")
	if got, err := os.ReadFile(dstShared); err != nil || string(got) != "v2" {
		t.Errorf("shared.txt = %q (err=%v), want %q", string(got), err, "v2")
	}
	if fi, err := os.Lstat(dstShared); err != nil || fi.Mode().Perm() != 0444 {
		t.Errorf("shared.txt perm = %v (err=%v), want 0444", fi.Mode().Perm(), err)
	} else if !fi.ModTime().Equal(wantMtime2) {
		t.Errorf("shared.txt mtime = %v, want %v", fi.ModTime(), wantMtime2)
	}
	dstOnly1 := filepath.Join(dst, "ro_dir", "only1.txt")
	if got, err := os.ReadFile(dstOnly1); err != nil || string(got) != "one" {
		t.Errorf("only1.txt = %q (err=%v), want %q", string(got), err, "one")
	}
	if fi, err := os.Lstat(dstOnly1); err != nil || fi.Mode().Perm() != 0444 {
		t.Errorf("only1.txt perm = %v (err=%v), want 0444", fi.Mode().Perm(), err)
	} else if !fi.ModTime().Equal(wantMtime1) {
		t.Errorf("only1.txt mtime = %v, want %v", fi.ModTime(), wantMtime1)
	}
	if fi, err := os.Lstat(filepath.Join(dst, "ro_dir")); err != nil || fi.Mode().Perm() != 0755 {
		t.Errorf("ro_dir perm = %v (err=%v), want 0755", fi.Mode().Perm(), err)
	}
	if got, err := os.ReadFile(filepath.Join(nestedDst, "child.txt")); err != nil || string(got) != "preserve" {
		t.Errorf("nested_child/child.txt = %q (err=%v), want %q", string(got), err, "preserve")
	}
	if got, err := os.ReadFile(filepath.Join(dst, "file_to_dir", "new.txt")); err != nil || string(got) != "from-dir" {
		t.Errorf("file_to_dir/new.txt = %q (err=%v), want %q", string(got), err, "from-dir")
	}
	if fi, err := os.Lstat(filepath.Join(dst, "sym_to_dir")); err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		t.Errorf("expected sym_to_dir to be replaced with a real directory, got fi=%v err=%v", fi, err)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "sym_to_dir", "in_overlay.txt")); err != nil || string(got) != "overlay" {
		t.Errorf("sym_to_dir/in_overlay.txt = %q (err=%v), want %q", string(got), err, "overlay")
	}
	if _, err := os.Stat(filepath.Join(externalTarget, "in_overlay.txt")); !os.IsNotExist(err) {
		t.Errorf("expected external symlink target not to be written through, got err=%v", err)
	}
	if fi, err := os.Lstat(filepath.Join(dst, "sym_to_stamped_dir")); err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		t.Errorf("expected sym_to_stamped_dir to be replaced with a real directory, got fi=%v err=%v", fi, err)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "sym_to_stamped_dir", "replaced.txt")); err != nil || string(got) != "replaced" {
		t.Errorf("sym_to_stamped_dir/replaced.txt = %q (err=%v), want %q", string(got), err, "replaced")
	}
	if _, err := os.Stat(filepath.Join(nestedDst, "replaced.txt")); !os.IsNotExist(err) {
		t.Errorf("expected nested stamped dir not to be written through symlink, got err=%v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "dangling_to_dir", "in_dangling.txt")); err != nil || string(got) != "dangling" {
		t.Errorf("dangling_to_dir/in_dangling.txt = %q (err=%v), want %q", string(got), err, "dangling")
	}
	if got, err := os.ReadFile(filepath.Join(dst, "dir_to_file")); err != nil || string(got) != "now-a-file" {
		t.Errorf("dir_to_file = %q (err=%v), want %q", string(got), err, "now-a-file")
	}
}

func TestWorkspaceDestinationLink_CrossFSFallbackCopy(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	cache := NewPackageCache(checkout.PackageCacheDir())

	inst1 := PackageCacheInstance{
		Name:       "fuchsia/pkg1",
		Version:    "v1",
		InstanceID: "1111111111111111111111111111111111111111111",
	}
	inst2 := PackageCacheInstance{
		Name:       "fuchsia/pkg2",
		Version:    "v2",
		InstanceID: "2222222222222222222222222222222222222222222",
	}

	inst1Dir := cache.InstanceDir(inst1)
	if err := os.MkdirAll(filepath.Join(inst1Dir, "ro_sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inst1Dir, "ro_sub", "only1.txt"), []byte("one"), 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inst1Dir, "ro_sub", "shared.txt"), []byte("v1"), 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(inst1Dir, "ro_sub"), 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(inst1Dir, "ro_sub"), 0755) })

	inst2Dir := cache.InstanceDir(inst2)
	if err := os.MkdirAll(filepath.Join(inst2Dir, "ro_sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inst2Dir, "ro_sub", "shared.txt"), []byte("v2"), 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(inst2Dir, "nested_child"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inst2Dir, "nested_child", "child.txt"), []byte("clobber"), 0644); err != nil {
		t.Fatal(err)
	}

	dest := WorkspaceDestination{
		RelPath:   "prebuilt/multi",
		Instances: []PackageCacheInstance{inst1, inst2},
	}
	destDir := dest.AbsDir(checkout.Root)

	// Pre-populate a stamped nested child destination that fallback copy must preserve.
	nestedDst := filepath.Join(destDir, "nested_child")
	if err := os.MkdirAll(nestedDst, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedDst, "child.txt"), []byte("preserve"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := NewCacheStamp(nestedDst).Write(WorkspaceDestination{
		RelPath: "prebuilt/multi/nested_child",
		Instances: []PackageCacheInstance{{
			Name:       "fuchsia/child",
			Version:    "v1",
			InstanceID: "3333333333333333333333333333333333333333333",
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate inst1 hard-linking cleanly and inst2 failing with EXDEV so the
	// fallback path must clean partial hardlinks and copy all instances.
	linkCalls := 0
	err := dest.linkWith(ctx, checkout.Root, cache, func(src, dst string) error {
		linkCalls++
		if linkCalls == 1 {
			return linkDirectoryTreeWithOverwrite(src, dst)
		}
		return &os.LinkError{Op: "link", Old: src, New: dst, Err: syscall.EXDEV}
	})
	if err != nil {
		t.Fatalf("dest.linkWith fallback copy failed: %v", err)
	}

	only1Dst := filepath.Join(destDir, "ro_sub", "only1.txt")
	sharedDst := filepath.Join(destDir, "ro_sub", "shared.txt")
	if got, err := os.ReadFile(only1Dst); err != nil || string(got) != "one" {
		t.Errorf("only1.txt = %q (err=%v), want %q", string(got), err, "one")
	}
	if got, err := os.ReadFile(sharedDst); err != nil || string(got) != "v2" {
		t.Errorf("shared.txt = %q (err=%v), want %q", string(got), err, "v2")
	}
	if got, err := os.ReadFile(filepath.Join(nestedDst, "child.txt")); err != nil || string(got) != "preserve" {
		t.Errorf("nested_child/child.txt = %q (err=%v), want %q", string(got), err, "preserve")
	}

	// Verify partial hardlinks from inst1 were replaced by independent copies.
	src1Info, err := os.Stat(filepath.Join(inst1Dir, "ro_sub", "only1.txt"))
	if err != nil {
		t.Fatal(err)
	}
	dst1Info, err := os.Stat(only1Dst)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(src1Info, dst1Info) {
		t.Errorf("expected fallback copy %s not to share inode with cache file", only1Dst)
	}
	if !dest.IsUpToDate(checkout.Root, cache) {
		t.Errorf("expected destination to be up to date after fallback copy")
	}
}
