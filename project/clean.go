// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"context"
	"fmt"
	"path/filepath"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/gitutil"
)

// Clean resets and cleans the Jiri workspace (main tree or worktree) at root.
// It discards uncommitted changes and untracked files, and detaches HEAD if on a branch,
// while preserving git-ignored files (such as build caches in out/ and Jiri metadata in .jiri_root/).
func Clean(ctx context.Context, root string) error {
	checkout, err := getWorkspaceContext(ctx, root)
	if err != nil {
		return err
	}
	ctx = jiri.WithCheckout(ctx, checkout)

	projects, err := LocalProjects(ctx, FullScan)
	if err != nil {
		return err
	}

	var projs []Project
	for _, proj := range projects {
		projs = append(projs, proj)
	}

	return runProjectsParallel(ctx, projs, func(proj Project) error {
		if isJJWorkspace(proj.Path) {
			return cleanJJProject(ctx, proj)
		}
		relPath, err := filepath.Rel(checkout.Root, proj.Path)
		if err != nil {
			return err
		}
		return cleanGitProject(ctx, proj, relPath == ".", checkout.ExcludeDirs)
	})
}

// cleanJJProject cleans the jj workspace of proj. git reset/checkout/clean
// would fight jj over the working copy, so it starts a fresh working-copy
// commit on @- instead; the old one keeps the changes (including untracked
// files), so they can be recovered.
func cleanJJProject(ctx context.Context, proj Project) error {
	_, err := runJJ(ctx, proj.Path, "new", "@-")
	return err
}

// cleanGitProject resets and cleans the git repository or worktree of proj.
// For the root project, it keeps .jiri_root and excludeDirs.
func cleanGitProject(ctx context.Context, proj Project, isRootProject bool, excludeDirs []string) error {
	git := gitutil.New(gitutil.RootDirOpt(proj.Path))

	dirty, err := git.IsDirty(ctx)
	if err != nil {
		return fmt.Errorf("failed to check status for %s: %v", proj.Name, err)
	}

	if dirty {
		// Refresh the Git index stat cache before checking status again.
		if err := git.RefreshIndex(ctx); err != nil {
			return fmt.Errorf("git refresh index failed for %s: %v", proj.Name, err)
		}
		dirty, err = git.IsDirty(ctx)
		if err != nil {
			return fmt.Errorf("failed to check status after refresh for %s: %v", proj.Name, err)
		}
	}

	isOnBranch := git.IsOnBranch(ctx)

	if dirty {
		if err := git.Reset(ctx, "HEAD"); err != nil {
			return fmt.Errorf("git reset failed for %s: %v", proj.Name, err)
		}
	}

	if isOnBranch {
		if err := git.Checkout(ctx, "HEAD", gitutil.DetachOpt(true)); err != nil {
			return fmt.Errorf("git checkout detach failed for %s: %v", proj.Name, err)
		}
	}

	if isRootProject {
		excludes := []string{
			jiri.RootMetaDir,
		}
		excludes = append(excludes, excludeDirs...)
		if err := git.Clean(ctx, excludes, gitutil.ForceOpt(true), gitutil.DirsOpt(true)); err != nil {
			return fmt.Errorf("git clean failed for root project: %v", err)
		}
	} else {
		if err := git.Clean(ctx, nil, gitutil.ForceOpt(true), gitutil.DirsOpt(true)); err != nil {
			return fmt.Errorf("git clean failed for %s: %v", proj.Name, err)
		}
	}
	return nil
}
