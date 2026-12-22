// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

func TestWorkspaceDestinationLink_OverrideAbsDirDereferencesCIPDCacheSymlinks(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	cache := NewPackageCache(checkout.PackageCacheDir())

	inst := PackageCacheInstance{
		Name:       "fuchsia/tools/sympkg",
		Version:    "v1",
		InstanceID: "5555555555555555555555555555555555555555555",
	}

	// Host files/dirs outside cache.Root() used to ensure external package symlinks
	// are preserved verbatim rather than dereferenced/copied from the host.
	hostDir := filepath.Join(t.TempDir(), "host_dir")
	if err := os.MkdirAll(hostDir, 0755); err != nil {
		t.Fatal(err)
	}
	hostFile := filepath.Join(hostDir, "secret.txt")
	if err := os.WriteFile(hostFile, []byte("host-secret"), 0644); err != nil {
		t.Fatal(err)
	}
	danglingHostPath := filepath.Join(t.TempDir(), "does-not-exist", "libc.so.6")

	// Simulate a CIPD symlink-mode package store under .jiri_root/packages/.cipd/pkgs/0/<iid>/
	// with a _current symlink, a symlinked bin/ directory containing an intra-package relative
	// symlink, a symlinked top-level regular file, an intra-package symlink via _current,
	// package-authored escaping relative symlinks, a package-authored symlink named "_current",
	// and external (live + dangling) package-authored symlinks.
	slotDir := filepath.Join(cache.Root(), ".cipd", "pkgs", "0")
	verDir := filepath.Join(slotDir, inst.InstanceID)
	if err := os.MkdirAll(filepath.Join(verDir, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slotDir, "description.json"), []byte(`{"package":"fuchsia/tools/sympkg"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(verDir, "bin", "tool.real"), []byte("#!/bin/sh\necho hi\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("tool.real", filepath.Join(verDir, "bin", "tool")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(verDir, "standalone.bin"), []byte("payload"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("standalone.bin", filepath.Join(verDir, "alias.bin")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostDir, filepath.Join(verDir, "ext_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostFile, filepath.Join(verDir, "ext_file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(danglingHostPath, filepath.Join(verDir, "ext_dangling")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..", filepath.Join(verDir, "esc_parent")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../description.json", filepath.Join(verDir, "esc_meta")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("standalone.bin", filepath.Join(verDir, "_current")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(inst.InstanceID, filepath.Join(slotDir, "_current")); err != nil {
		t.Fatal(err)
	}

	instDir := cache.InstanceDir(inst)
	if err := os.MkdirAll(instDir, 0755); err != nil {
		t.Fatal(err)
	}
	// CIPD symlink-mode entries under instances/<iid>/ point via ../../.cipd/pkgs/0/_current/...
	for _, name := range []string{"bin", "standalone.bin", "alias.bin", "ext_dir", "ext_file", "ext_dangling", "esc_parent", "esc_meta", "_current"} {
		if err := os.Symlink(filepath.Join("..", "..", ".cipd", "pkgs", "0", "_current", name), filepath.Join(instDir, name)); err != nil {
			t.Fatal(err)
		}
	}

	// 1. With OverrideAbsDir (-output-dir), cache symlinks are materialized standalone
	// inside OverrideAbsDir, intra-package relative symlinks stay relative, and external
	// or escaping package symlinks are preserved verbatim (never copying host files/dirs
	// or .cipd/pkgs internals and never leaving ../../.cipd/pkgs/... symlinks behind).
	overrideDir := filepath.Join(t.TempDir(), "prebuilt", "tools", "sympkg")
	overrideDest := WorkspaceDestination{
		RelPath:        "prebuilt/tools/sympkg",
		Instances:      []PackageCacheInstance{inst},
		OverrideAbsDir: overrideDir,
	}
	if err := overrideDest.Link(ctx, checkout.Root, cache); err != nil {
		t.Fatalf("overrideDest.Link failed: %v", err)
	}

	canonCache := canonicalizePath(cache.Root())
	checkLinked := func(dir string) {
		t.Helper()
		if fi, err := os.Lstat(filepath.Join(dir, "bin")); err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			t.Errorf("expected dir/bin to be a real directory, got fi=%v err=%v", fi, err)
		}
		if target, err := os.Readlink(filepath.Join(dir, "bin", "tool")); err != nil || target != "tool.real" {
			t.Errorf("expected intra-package symlink bin/tool -> tool.real, got %q (err=%v)", target, err)
		}
		if fi, err := os.Lstat(filepath.Join(dir, "standalone.bin")); err != nil || fi.Mode()&os.ModeSymlink != 0 {
			t.Errorf("expected dir/standalone.bin to be a real file (not symlink), got fi=%v err=%v", fi, err)
		}
		if got, err := os.ReadFile(filepath.Join(dir, "standalone.bin")); err != nil || string(got) != "payload" {
			t.Errorf("standalone.bin content = %q (err=%v), want %q", string(got), err, "payload")
		}
		for name, wantTarget := range map[string]string{
			"alias.bin":    "standalone.bin",
			"_current":     "standalone.bin",
			"esc_parent":   "..",
			"esc_meta":     "../description.json",
			"ext_dir":      hostDir,
			"ext_file":     hostFile,
			"ext_dangling": danglingHostPath,
		} {
			target, err := os.Readlink(filepath.Join(dir, name))
			if err != nil || target != wantTarget {
				t.Errorf("expected symlink %s -> %q (preserved verbatim), got %q (err=%v)", name, wantTarget, target, err)
			}
		}
		// Verify no symlink anywhere inside dir points into cache.Root().
		if err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Type()&os.ModeSymlink != 0 {
				target, err := os.Readlink(path)
				if err != nil {
					return err
				}
				resolved := target
				if !filepath.IsAbs(resolved) {
					resolved = filepath.Join(filepath.Dir(path), target)
				}
				if isPathWithin(canonCache, canonicalizePath(resolved)) || strings.Contains(target, ".cipd") {
					t.Errorf("symlink %s -> %s points into package cache", path, target)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkLinked(overrideDir)

	// 2. Missing target inside .cipd/pkgs returns an error instead of leaving a broken
	// ../../.cipd/pkgs/... symlink behind.
	missingInst := PackageCacheInstance{
		Name:       "fuchsia/tools/missing",
		Version:    "v1",
		InstanceID: "6666666666666666666666666666666666666666666",
	}
	missingInstDir := cache.InstanceDir(missingInst)
	if err := os.MkdirAll(missingInstDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "..", ".cipd", "pkgs", "0", "_current", "missing.bin"), filepath.Join(missingInstDir, "missing.bin")); err != nil {
		t.Fatal(err)
	}
	missingDest := WorkspaceDestination{
		RelPath:        "prebuilt/tools/missing",
		Instances:      []PackageCacheInstance{missingInst},
		OverrideAbsDir: filepath.Join(t.TempDir(), "prebuilt", "tools", "missing"),
	}
	if err := missingDest.Link(ctx, checkout.Root, cache); err == nil {
		t.Errorf("expected missing .cipd/pkgs target to return error, got nil")
	}

	// 3. Symlink traversing an escaping parent inside .cipd/pkgs fails closed without copying host files.
	escapeParentInst := PackageCacheInstance{
		Name:       "fuchsia/tools/escapeparent",
		Version:    "v1",
		InstanceID: "6767676767676767676767676767676767676767676",
	}
	escapeParentInstDir := cache.InstanceDir(escapeParentInst)
	if err := os.MkdirAll(escapeParentInstDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "..", ".cipd", "pkgs", "0", "_current", "ext_dir", "secret.txt"), filepath.Join(escapeParentInstDir, "stolen.txt")); err != nil {
		t.Fatal(err)
	}
	escapeParentOut := filepath.Join(t.TempDir(), "prebuilt", "tools", "escapeparent")
	escapeParentDest := WorkspaceDestination{
		RelPath:        "prebuilt/tools/escapeparent",
		Instances:      []PackageCacheInstance{escapeParentInst},
		OverrideAbsDir: escapeParentOut,
	}
	if err := escapeParentDest.Link(ctx, checkout.Root, cache); err == nil {
		t.Errorf("expected symlink through escaping parent dir inside .cipd/pkgs to fail closed, got nil")
	}
	if _, err := os.Stat(filepath.Join(escapeParentOut, "stolen.txt")); !os.IsNotExist(err) {
		t.Errorf("expected stolen.txt not to be materialized from hostDir, got err=%v", err)
	}

	// 4. CIPD copy-mode escaping relative symlinks (1, 2, and 3+ levels) are preserved
	// verbatim under OverrideAbsDir rather than failing ENOENT, copying cache dirs, or
	// rewriting into .jiri_root.
	copyModeInst := PackageCacheInstance{
		Name:       "fuchsia/tools/copymode",
		Version:    "v1",
		InstanceID: "6868686868686868686868686868686868686868686",
	}
	copyModeInstDir := cache.InstanceDir(copyModeInst)
	if err := os.MkdirAll(copyModeInstDir, 0755); err != nil {
		t.Fatal(err)
	}
	copyModeLinks := map[string]string{
		"rel1": "../sibling/bar",
		"up1":  "..",
		"up2":  "../..",
		"rel3": "../../../other/bar",
	}
	for name, target := range copyModeLinks {
		if err := os.Symlink(target, filepath.Join(copyModeInstDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	copyModeOut := filepath.Join(t.TempDir(), "prebuilt", "tools", "copymode")
	copyModeDest := WorkspaceDestination{
		RelPath:        "prebuilt/tools/copymode",
		Instances:      []PackageCacheInstance{copyModeInst},
		OverrideAbsDir: copyModeOut,
	}
	if err := copyModeDest.Link(ctx, checkout.Root, cache); err != nil {
		t.Fatalf("copyModeDest.Link failed: %v", err)
	}
	for name, wantTarget := range copyModeLinks {
		gotTarget, err := os.Readlink(filepath.Join(copyModeOut, name))
		if err != nil || gotTarget != wantTarget {
			t.Errorf("copy-mode escaping symlink %s = %q (err=%v), want %q", name, gotTarget, err, wantTarget)
		}
	}

	// 5. Symlinked cache root still dereferences absolute cache symlinks.
	symCacheLink := filepath.Join(t.TempDir(), "cache-link")
	if err := os.Symlink(cache.Root(), symCacheLink); err != nil {
		t.Fatal(err)
	}
	absInst := PackageCacheInstance{
		Name:       "fuchsia/tools/abssym",
		Version:    "v1",
		InstanceID: "7777777777777777777777777777777777777777777",
	}
	absInstDir := cache.InstanceDir(absInst)
	if err := os.MkdirAll(absInstDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(canonCache, ".cipd", "pkgs", "0", "_current", "standalone.bin"), filepath.Join(absInstDir, "abs.bin")); err != nil {
		t.Fatal(err)
	}
	absOverrideDir := filepath.Join(t.TempDir(), "prebuilt", "tools", "abssym")
	absDest := WorkspaceDestination{
		RelPath:        "prebuilt/tools/abssym",
		Instances:      []PackageCacheInstance{absInst},
		OverrideAbsDir: absOverrideDir,
	}
	if err := absDest.Link(ctx, checkout.Root, NewPackageCache(symCacheLink)); err != nil {
		t.Fatalf("absDest.Link via symlinked cache root failed: %v", err)
	}
	if fi, err := os.Lstat(filepath.Join(absOverrideDir, "abs.bin")); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Errorf("expected abs.bin to be materialized via symlinked cache root, got fi=%v err=%v", fi, err)
	}

	// 6. Standard in-source links materialize symlinks into .cipd/pkgs the same
	// way, but tolerate missing targets.
	inSourceDest := WorkspaceDestination{
		RelPath:   "prebuilt/tools/sympkg",
		Instances: []PackageCacheInstance{inst},
	}
	if err := inSourceDest.Link(ctx, checkout.Root, cache); err != nil {
		t.Fatalf("inSourceDest.Link failed: %v", err)
	}
	checkLinked(filepath.Join(checkout.Root, "prebuilt", "tools", "sympkg"))
	inSourceMissingDest := WorkspaceDestination{
		RelPath:   "prebuilt/tools/missing",
		Instances: []PackageCacheInstance{missingInst},
	}
	if err := inSourceMissingDest.Link(ctx, checkout.Root, cache); err != nil {
		t.Fatalf("inSourceMissingDest.Link failed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(checkout.Root, "prebuilt", "tools", "missing", "missing.bin")); err != nil {
		t.Errorf("expected dangling missing.bin symlink to be kept: %v", err)
	}
}

func TestWorkspaceDestinationLink_MaterializesLegacyCacheSymlinksInPlace(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	cache := NewPackageCache(checkout.PackageCacheDir())
	inst := PackageCacheInstance{
		Name:       "fuchsia/tools/legacy",
		Version:    "v1",
		InstanceID: "7777777777777777777777777777777777777777777",
	}
	if err := os.MkdirAll(cache.InstanceDir(inst), 0755); err != nil {
		t.Fatal(err)
	}
	slotDir := filepath.Join(cache.Root(), ".cipd", "pkgs", "0")
	verDir := filepath.Join(slotDir, inst.InstanceID)
	if err := os.MkdirAll(filepath.Join(verDir, "dir"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"rel.bin", "abs.bin", filepath.Join("dir", "file")} {
		if err := os.WriteFile(filepath.Join(verDir, name), []byte(name), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(inst.InstanceID, filepath.Join(slotDir, "_current")); err != nil {
		t.Fatal(err)
	}

	// Lay out the destination the way an older Jiri linked it.
	dest := WorkspaceDestination{RelPath: "prebuilt/tools/legacy", Instances: []PackageCacheInstance{inst}}
	destDir := dest.AbsDir(checkout.Root)
	nestedDir := filepath.Join(destDir, "nested")
	if err := os.MkdirAll(nestedDir, 0755); err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(slotDir, "_current")
	relTo := func(dir, target string) string {
		rel, err := filepath.Rel(dir, target)
		if err != nil {
			t.Fatal(err)
		}
		return rel
	}
	for link, target := range map[string]string{
		filepath.Join(destDir, "rel.bin"):    relTo(destDir, filepath.Join(current, "rel.bin")),
		filepath.Join(destDir, "abs.bin"):    filepath.Join(current, "abs.bin"),
		filepath.Join(destDir, "dir"):        relTo(destDir, filepath.Join(current, "dir")),
		filepath.Join(destDir, "dangling"):   relTo(destDir, filepath.Join(current, "missing")),
		filepath.Join(nestedDir, "skip.bin"): relTo(nestedDir, filepath.Join(current, "rel.bin")),
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	// Destinations nested inside another have their own stamp and are
	// upgraded separately.
	if err := os.WriteFile(NewCacheStamp(nestedDir).Path(), []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	stamp := dest.Stamp(checkout.Root)
	if err := stamp.Write(dest); err != nil {
		t.Fatal(err)
	}
	data, err := stamp.ReadData()
	if err != nil {
		t.Fatal(err)
	}
	data.DereferencedCacheSymlinks = false
	legacy, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stamp.Path(), legacy, 0644); err != nil {
		t.Fatal(err)
	}

	if err := dest.Link(ctx, checkout.Root, cache); err != nil {
		t.Fatalf("Link failed: %s", err)
	}

	for _, name := range []string{"rel.bin", "abs.bin", filepath.Join("dir", "file")} {
		path := filepath.Join(destDir, name)
		if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {
			t.Errorf("Expected %s to be materialized, got fi=%v err=%v", path, fi, err)
		}
	}
	for _, path := range []string{filepath.Join(destDir, "dangling"), filepath.Join(nestedDir, "skip.bin")} {
		if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("Expected %s to be left as a symlink, got fi=%v err=%v", path, fi, err)
		}
	}
	if !dest.IsUpToDate(checkout.Root, cache) {
		t.Errorf("Expected %s to be up to date after the upgrade", destDir)
	}
}

func TestValidateOverrideOutputDir_ProtectedAndSymlinks(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)

	// 1. If <wsRoot>/prebuilt is itself a symlink to an external directory, both
	// <wsRoot>/prebuilt and its canonical target must be rejected.
	realPrebuilt := filepath.Join(t.TempDir(), "fast_prebuilt")
	if err := os.MkdirAll(realPrebuilt, 0755); err != nil {
		t.Fatal(err)
	}
	wsPrebuilt := filepath.Join(checkout.Root, "prebuilt")
	if err := os.Symlink(realPrebuilt, wsPrebuilt); err != nil {
		t.Fatal(err)
	}
	for _, cand := range []string{wsPrebuilt, realPrebuilt, filepath.Join(realPrebuilt, "pkg")} {
		if err := validateOverrideOutputDir(checkout.Root, cand); err == nil {
			t.Errorf("expected symlinked prebuilt candidate %q to be rejected", cand)
		}
	}

	// 2. A symlink inside <wsRoot>/prebuilt pointing outside must still be rejected
	// via its lexical cleanOut path, and an ancestor of a symlinked wsRoot must be rejected.
	outsideTarget := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outsideTarget, 0755); err != nil {
		t.Fatal(err)
	}
	extLinkInPrebuilt := filepath.Join(realPrebuilt, "ext_link")
	if err := os.Symlink(outsideTarget, extLinkInPrebuilt); err != nil {
		t.Fatal(err)
	}
	if err := validateOverrideOutputDir(checkout.Root, filepath.Join(wsPrebuilt, "ext_link")); err == nil {
		t.Errorf("expected symlink inside protected prebuilt/ pointing outside to be rejected")
	}
	symBase := t.TempDir()
	symParent := filepath.Join(symBase, "link_parent")
	if err := os.Symlink(filepath.Dir(checkout.Root), symParent); err != nil {
		t.Fatal(err)
	}
	symWsRoot := filepath.Join(symParent, filepath.Base(checkout.Root))
	if err := validateOverrideOutputDir(symWsRoot, symBase); err == nil {
		t.Errorf("expected ancestor %q of symlinked wsRoot %q to be rejected", symBase, symWsRoot)
	}

	// 3. Dangling symlink at <wsRoot>/prebuilt (or candidate traversing a dangling
	// symlink into <wsRoot>/prebuilt) must still be canonicalized and rejected.
	danglingCtx := xtest.NewContext(t)
	danglingCheckout := jiri.CheckoutFromContext(danglingCtx)
	uncreatedPrebuilt := filepath.Join(t.TempDir(), "uncreated_prebuilt")
	if err := os.Symlink(uncreatedPrebuilt, filepath.Join(danglingCheckout.Root, "prebuilt")); err != nil {
		t.Fatal(err)
	}
	if err := validateOverrideOutputDir(danglingCheckout.Root, filepath.Join(uncreatedPrebuilt, "pkg")); err == nil {
		t.Errorf("expected target of dangling <wsRoot>/prebuilt symlink to be rejected")
	}
	danglingCandStage := t.TempDir()
	if err := os.Symlink(filepath.Join(danglingCheckout.Root, "prebuilt"), filepath.Join(danglingCandStage, "link_to_prebuilt")); err != nil {
		t.Fatal(err)
	}
	if err := validateOverrideOutputDir(danglingCheckout.Root, filepath.Join(danglingCandStage, "link_to_prebuilt", "pkg")); err == nil {
		t.Errorf("expected candidate traversing dangling symlink to <wsRoot>/prebuilt to be rejected")
	}

	// 4. extraProtectedDirs are enforced even when wsRoot is empty.
	extCache := filepath.Join(t.TempDir(), "ext_cache")
	if err := os.MkdirAll(extCache, 0755); err != nil {
		t.Fatal(err)
	}
	if err := validateOverrideOutputDir("", filepath.Join(extCache, "sub"), extCache); err == nil {
		t.Errorf("expected extraProtectedDir to be rejected even when wsRoot is empty")
	}

	// 5. WorkspaceDestination.Link rejects OverrideAbsDir resolving through a
	// symlink into an external cache.Root(), and IsUpToDate returns false on
	// forbidden OverrideAbsDir or out-of-bounds RequiredRelPaths.
	cache := NewPackageCache(extCache)
	inst := PackageCacheInstance{
		Name:       "fuchsia/pkg",
		Version:    "v1",
		InstanceID: "8888888888888888888888888888888888888888888",
	}
	if err := os.MkdirAll(cache.InstanceDir(inst), 0755); err != nil {
		t.Fatal(err)
	}
	stageRoot := t.TempDir()
	if err := os.Symlink(extCache, filepath.Join(stageRoot, "prebuilt")); err != nil {
		t.Fatal(err)
	}
	dest := WorkspaceDestination{
		RelPath:        "prebuilt/pkg",
		Instances:      []PackageCacheInstance{inst},
		OverrideAbsDir: filepath.Join(stageRoot, "prebuilt", "pkg"),
	}
	if err := dest.Link(ctx, checkout.Root, cache); err == nil {
		t.Errorf("expected Link to reject OverrideAbsDir resolving into cache.Root()")
	}

	// AbsDir cleans trailing slashes and symlink/.. paths so trailing-slash
	// OverrideAbsDir symlinks cannot bypass os.Lstat symlink checks.
	symTargetDir := filepath.Join(t.TempDir(), "real_target")
	if err := os.MkdirAll(symTargetDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(symTargetDir, "keep.txt"), []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}
	trailingSym := filepath.Join(t.TempDir(), "out_link")
	if err := os.Symlink(symTargetDir, trailingSym); err != nil {
		t.Fatal(err)
	}
	trailingDest := WorkspaceDestination{
		RelPath:        "prebuilt/pkg",
		Instances:      []PackageCacheInstance{inst},
		OverrideAbsDir: trailingSym + string(filepath.Separator),
	}
	if got := trailingDest.AbsDir(checkout.Root); got != trailingSym {
		t.Errorf("AbsDir() = %q, want cleaned %q", got, trailingSym)
	}
	if err := trailingDest.Link(ctx, checkout.Root, cache); err == nil {
		t.Errorf("expected trailing-slash symlink OverrideAbsDir to be rejected")
	}
	if got, err := os.ReadFile(filepath.Join(symTargetDir, "keep.txt")); err != nil || string(got) != "keep" {
		t.Errorf("expected symlink target to remain intact, got %q (err=%v)", string(got), err)
	}

	// IsUpToDate rejects escaping RequiredRelPaths and forbidden OverrideAbsDir.
	validOut := filepath.Join(t.TempDir(), "prebuilt", "pkg")
	if err := os.MkdirAll(validOut, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(validOut), "sibling.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	validDest := WorkspaceDestination{
		RelPath:          "prebuilt/pkg",
		Instances:        []PackageCacheInstance{inst},
		OverrideAbsDir:   validOut,
		RequiredRelPaths: []string{"prebuilt/sibling.txt"},
	}
	if err := NewCacheStamp(validOut).Write(validDest); err != nil {
		t.Fatal(err)
	}
	if validDest.IsUpToDate(checkout.Root, cache) {
		t.Errorf("expected IsUpToDate to return false for escaping RequiredRelPaths")
	}
	protectedStamped := filepath.Join(realPrebuilt, "stamped_pkg")
	if err := os.MkdirAll(protectedStamped, 0755); err != nil {
		t.Fatal(err)
	}
	forbiddenDest := WorkspaceDestination{
		RelPath:        "prebuilt/stamped_pkg",
		Instances:      []PackageCacheInstance{inst},
		OverrideAbsDir: protectedStamped,
	}
	if err := NewCacheStamp(protectedStamped).Write(forbiddenDest); err != nil {
		t.Fatal(err)
	}
	if forbiddenDest.IsUpToDate(checkout.Root, cache) {
		t.Errorf("expected IsUpToDate to return false for forbidden OverrideAbsDir under prebuilt/")
	}
}

func TestCheckSafeToCleanOverrideDir(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	cache := NewPackageCache(checkout.PackageCacheDir())

	parentInst := PackageCacheInstance{
		Name:       "fuchsia/parent",
		Version:    "v1",
		InstanceID: "9999999999999999999999999999999999999999999",
	}
	childInst := PackageCacheInstance{
		Name:       "fuchsia/child",
		Version:    "v1",
		InstanceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	if err := os.MkdirAll(filepath.Join(cache.InstanceDir(parentInst), "child"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache.InstanceDir(parentInst), "parent.txt"), []byte("p"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache.InstanceDir(parentInst), "child", "placeholder.txt"), []byte("from-parent"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cache.InstanceDir(childInst), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache.InstanceDir(childInst), "child.txt"), []byte("c"), 0644); err != nil {
		t.Fatal(err)
	}

	// 1. Unstamped parent containing a stamped child PLUS an unrelated user file
	// must be rejected without wiping the user file.
	stage1 := t.TempDir()
	parentDir1 := filepath.Join(stage1, "prebuilt", "parent")
	childDir1 := filepath.Join(parentDir1, "child")
	if err := os.MkdirAll(childDir1, 0755); err != nil {
		t.Fatal(err)
	}
	precious := filepath.Join(parentDir1, "precious.txt")
	if err := os.WriteFile(precious, []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := NewCacheStamp(childDir1).Write(WorkspaceDestination{
		RelPath:   "prebuilt/parent/child",
		Instances: []PackageCacheInstance{childInst},
	}); err != nil {
		t.Fatal(err)
	}
	if err := checkSafeToCleanOverrideDir(parentDir1, "prebuilt/parent"); err == nil {
		t.Errorf("expected unstamped dir with sibling user file alongside nested stamp to be rejected")
	}
	// Also reject unstamped sibling subdir alongside nested stamp.
	if err := os.Remove(precious); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(parentDir1, "user_dir"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := checkSafeToCleanOverrideDir(parentDir1, "prebuilt/parent"); err == nil {
		t.Errorf("expected unstamped dir with unstamped sibling subdir alongside nested stamp to be rejected")
	}
	// Once only the stamped nested child remains, parent cleaning is allowed.
	if err := os.RemoveAll(filepath.Join(parentDir1, "user_dir")); err != nil {
		t.Fatal(err)
	}
	if err := checkSafeToCleanOverrideDir(parentDir1, "prebuilt/parent"); err != nil {
		t.Errorf("expected dir containing exclusively a nested stamped child to be allowed, got %v", err)
	}

	// 2. Wave 0 parent populating child/ followed by Wave 1 child succeeds because
	// the parent carries a matching .jiri_cache_hash stamp.
	stage2 := t.TempDir()
	parentDest := WorkspaceDestination{
		RelPath:        "prebuilt/parent",
		Instances:      []PackageCacheInstance{parentInst},
		OverrideAbsDir: filepath.Join(stage2, "prebuilt", "parent"),
	}
	childDest := WorkspaceDestination{
		RelPath:        "prebuilt/parent/child",
		Instances:      []PackageCacheInstance{childInst},
		OverrideAbsDir: filepath.Join(stage2, "prebuilt", "parent", "child"),
	}
	if err := parentDest.Link(ctx, checkout.Root, cache); err != nil {
		t.Fatalf("Wave 0 parent Link failed: %v", err)
	}
	if err := childDest.Link(ctx, checkout.Root, cache); err != nil {
		t.Fatalf("Wave 1 child Link after parent populated child/ failed: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(childDest.OverrideAbsDir, "child.txt")); err != nil || string(got) != "c" {
		t.Errorf("child.txt = %q (err=%v), want %q", string(got), err, "c")
	}
	if _, err := os.Stat(filepath.Join(childDest.OverrideAbsDir, "placeholder.txt")); !os.IsNotExist(err) {
		t.Errorf("expected parent placeholder.txt to be cleaned by Wave 1 child Link, got %v", err)
	}

	// 3. Stamped parent with an intermediate symlink sub -> externalDir must NOT
	// authorize wiping externalDir/child via hasMatchingStampedAncestor.
	externalUserDir := filepath.Join(t.TempDir(), "user_external")
	externalChildDir := filepath.Join(externalUserDir, "child")
	if err := os.MkdirAll(externalChildDir, 0755); err != nil {
		t.Fatal(err)
	}
	externalKeep := filepath.Join(externalChildDir, "important.txt")
	if err := os.WriteFile(externalKeep, []byte("do-not-wipe"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalUserDir, filepath.Join(parentDest.OverrideAbsDir, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := checkSafeToCleanOverrideDir(filepath.Join(parentDest.OverrideAbsDir, "sub", "child"), "prebuilt/parent/sub/child"); err == nil {
		t.Errorf("expected intermediate symlink inside stamped parent not to authorize wiping external child dir")
	}

	// 4. Interrupted extraction leaving partial files + read-only .jiri_cache_in_progress
	// (no .jiri_cache_hash) recovers cleanly on retry and removes the marker.
	stage3 := t.TempDir()
	retryDir := filepath.Join(stage3, "prebuilt", "parent", "child")
	if err := os.MkdirAll(retryDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(retryDir, "partial.tmp"), []byte("partial"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := markOverrideInProgress(retryDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(retryDir, overrideInProgressFileName), 0444); err != nil {
		t.Fatal(err)
	}
	retryDest := WorkspaceDestination{
		RelPath:        "prebuilt/parent/child",
		Instances:      []PackageCacheInstance{childInst},
		OverrideAbsDir: retryDir,
	}
	if err := retryDest.Link(ctx, checkout.Root, cache); err != nil {
		t.Fatalf("retry Link after interrupted extraction failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(retryDir, overrideInProgressFileName)); !os.IsNotExist(err) {
		t.Errorf("expected %s to be removed after successful Link, got %v", overrideInProgressFileName, err)
	}
	if _, err := os.Stat(filepath.Join(retryDir, "partial.tmp")); !os.IsNotExist(err) {
		t.Errorf("expected stale partial.tmp to be cleaned on retry, got %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(retryDir, "child.txt")); err != nil || string(got) != "c" {
		t.Errorf("child.txt after retry = %q (err=%v), want %q", string(got), err, "c")
	}

	// 5. A symlink named .jiri_cache_in_progress must not pass checkSafeToCleanOverrideDir
	// and must not have its target truncated by markOverrideInProgress.
	stage4 := t.TempDir()
	symMarkerDir := filepath.Join(stage4, "prebuilt", "parent", "child")
	if err := os.MkdirAll(symMarkerDir, 0755); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(t.TempDir(), "do_not_truncate.txt")
	if err := os.WriteFile(targetFile, []byte("precious-data"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetFile, filepath.Join(symMarkerDir, overrideInProgressFileName)); err != nil {
		t.Fatal(err)
	}
	if err := checkSafeToCleanOverrideDir(symMarkerDir, "prebuilt/parent/child"); err == nil {
		t.Errorf("expected symlinked %s marker to be rejected", overrideInProgressFileName)
	}
	if err := markOverrideInProgress(symMarkerDir); err == nil {
		t.Errorf("expected markOverrideInProgress to reject symlinked marker")
	}
	if got, err := os.ReadFile(targetFile); err != nil || string(got) != "precious-data" {
		t.Errorf("symlink marker target was modified: got %q (err=%v)", string(got), err)
	}
}

func TestEnsureDestinationViaRBE_RejectsOverrideAbsDir(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	dest := WorkspaceDestination{
		RelPath: "prebuilt/tools/pkg",
		Instances: []PackageCacheInstance{{
			Name:       "fuchsia/tools/pkg",
			Version:    "v1",
			InstanceID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		}},
		OverrideAbsDir: filepath.Join(t.TempDir(), "prebuilt", "tools", "pkg"),
	}
	_, _, err := EnsureDestinationViaRBE(ctx, checkout.Root, dest, nil, nil, nil, 5)
	if err == nil || !strings.Contains(err.Error(), "OverrideAbsDir") {
		t.Fatalf("expected EnsureDestinationViaRBE to reject OverrideAbsDir, got %v", err)
	}
}

func TestRetryWithBackoff_CanceledContext(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name           string
		fnErr          error
		wantExactMatch bool
		wantErr        error
	}{
		{
			name:    "non_context_error_returns_ctx_err",
			fnErr:   &grpcStatusError{code: "14", message: "unavailable"},
			wantErr: context.Canceled,
		},
		{
			name:           "wrapped_context_error_preserved",
			fnErr:          fmt.Errorf("rpc failed: %w", context.Canceled),
			wantExactMatch: true,
			wantErr:        context.Canceled,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			calls := 0
			err := retryWithBackoff(ctx, 5*time.Second, func() error {
				calls++
				cancel()
				return tc.fnErr
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("retryWithBackoff() error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantExactMatch && err != tc.fnErr {
				t.Errorf("retryWithBackoff() error = %v, want preserved %v", err, tc.fnErr)
			}
			if calls != 1 {
				t.Errorf("calls = %d, want 1", calls)
			}
		})
	}
}
