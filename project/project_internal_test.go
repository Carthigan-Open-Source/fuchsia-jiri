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
	"testing"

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
