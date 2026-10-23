// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"path/filepath"
	"sync"
	"testing"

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
