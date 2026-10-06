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
func Clean(jirix *jiri.X, root string) error {
	wsJirix, err := getWorkspaceContext(jirix, root)
	if err != nil {
		return err
	}
	jirix = wsJirix

	projects, err := LocalProjects(jirix, FullScan)
	if err != nil {
		return err
	}

	var projs []Project
	for _, proj := range projects {
		projs = append(projs, proj)
	}

	return runProjectsParallel(jirix, projs, func(proj Project) error {
		relPath, err := filepath.Rel(jirix.Root, proj.Path)
		if err != nil {
			return err
		}

		git := gitutil.New(jiri.WithX(context.TODO(), jirix), gitutil.RootDirOpt(proj.Path))

		dirty, err := git.IsDirty()
		if err != nil {
			return fmt.Errorf("failed to check status for %s: %v", proj.Name, err)
		}

		if dirty {
			// Refresh the Git index stat cache before checking status again.
			if err := git.RefreshIndex(); err != nil {
				return fmt.Errorf("git refresh index failed for %s: %v", proj.Name, err)
			}
			dirty, err = git.IsDirty()
			if err != nil {
				return fmt.Errorf("failed to check status after refresh for %s: %v", proj.Name, err)
			}
		}

		isOnBranch := git.IsOnBranch()

		if dirty {
			if err := git.Reset("HEAD"); err != nil {
				return fmt.Errorf("git reset failed for %s: %v", proj.Name, err)
			}
		}

		if isOnBranch {
			if err := git.Checkout("HEAD", gitutil.DetachOpt(true)); err != nil {
				return fmt.Errorf("git checkout detach failed for %s: %v", proj.Name, err)
			}
		}

		isRootProject := relPath == "."
		if isRootProject {
			excludes := []string{
				jiri.RootMetaDir,
			}
			excludes = append(excludes, jirix.ExcludeDirs...)
			if err := git.Clean(excludes, gitutil.ForceOpt(true), gitutil.DirsOpt(true)); err != nil {
				return fmt.Errorf("git clean failed for root project: %v", err)
			}
		} else {
			if err := git.Clean(nil, gitutil.ForceOpt(true), gitutil.DirsOpt(true)); err != nil {
				return fmt.Errorf("git clean failed for %s: %v", proj.Name, err)
			}
		}
		return nil
	})
}
