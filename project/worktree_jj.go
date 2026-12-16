// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"go.fuchsia.dev/jiri/gitutil"
	"go.fuchsia.dev/jiri/log"
)

// Projects whose repository in the main checkout is a colocated Jujutsu (jj)
// repo get colocated jj workspaces in worktrees instead of plain git
// worktrees. A colocated jj workspace is also a git worktree (it has a .git
// file), and jj keeps that worktree's HEAD at the workspace's parent commit
// (@-), so git commands work in it as usual. Only creating, syncing, and
// removing the workspace, which would otherwise confuse jj, need jj commands.

// isJJRepo reports whether dir is a jj repository or workspace.
func isJJRepo(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".jj", "repo"))
	return err == nil
}

// isJJWorkspace reports whether dir is a secondary jj workspace, i.e. one
// created with `jj workspace add`, whose .jj/repo is a file pointing at the
// main checkout's repo.
func isJJWorkspace(dir string) bool {
	fi, err := os.Stat(filepath.Join(dir, ".jj", "repo"))
	return err == nil && !fi.IsDir()
}

// usesJJ reports whether the main-checkout project at path uses jj, in which
// case its worktrees are jj workspaces. jiri only finds projects with a .git,
// so such a jj repo is always colocated, as `jj workspace add --colocate`
// requires.
func usesJJ(path string) bool {
	return isJJRepo(path)
}

func runJJ(ctx context.Context, repo string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "jj", append([]string{"--no-pager", "--color=never", "-R", repo}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("jj %s in %s failed: %v\n%s", strings.Join(args, " "), repo, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// addJJWorkspace creates a colocated jj workspace named name at wsPath, whose
// working-copy commit is a new commit on top of rev.
func addJJWorkspace(ctx context.Context, parentPath, wsPath, name, rev string) error {
	if _, err := runJJ(ctx, parentPath, "workspace", "add", "--colocate", "--name", name, "-r", rev, wsPath); err != nil {
		if strings.Contains(err.Error(), "--colocate") {
			return fmt.Errorf("%v\njiri worktrees need a jj version that supports `jj workspace add --colocate`", err)
		}
		return err
	}
	return nil
}

// jjWorkspaceName returns the name of the jj workspace at wsPath.
func jjWorkspaceName(ctx context.Context, wsPath string) (string, error) {
	name, err := runJJ(ctx, wsPath, "--ignore-working-copy", "workspace", "list", "-T", "if(target.current_working_copy(), name)")
	if err != nil {
		return "", err
	}
	if name == "" {
		return "", fmt.Errorf("%s is not a tracked jj workspace", wsPath)
	}
	return name, nil
}

// checkoutJJWorkspace moves the jj workspace at wsPath to a new working-copy
// commit on top of rev. As usual with `jj new`, uncommitted changes in the
// workspace, including new files, stay in the previous working-copy commit
// rather than being carried over or lost.
func checkoutJJWorkspace(ctx context.Context, wsPath, rev string) error {
	// Edge case: if another workspace rewrote this workspace's working-copy
	// commit (e.g. by rebasing a stack from the main checkout), jj refuses to
	// run commands here until the working copy is updated.
	if _, err := runJJ(ctx, wsPath, "workspace", "update-stale"); err != nil {
		return err
	}
	_, err := runJJ(ctx, wsPath, "new", rev)
	return err
}

// removeJJWorkspace forgets the jj workspace at wsPath in the main-checkout
// repo at parentPath (which also removes its git worktree) and deletes it.
func removeJJWorkspace(ctx context.Context, wsPath, parentPath string, force bool) error {
	name, err := jjWorkspaceName(ctx, wsPath)
	if err == nil {
		// --ignore-working-copy: forgetting doesn't need either working copy, and
		// a stale one would otherwise make jj refuse.
		_, err = runJJ(ctx, parentPath, "--ignore-working-copy", "workspace", "forget", name)
	}
	if err != nil {
		if !force || ctx.Err() != nil {
			return err
		}
		log.Warningf(ctx, "Forgetting jj workspace %s failed (%v); proceeding with directory cleanup", wsPath, err)
	}
	if err := os.RemoveAll(wsPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return gitutil.New(gitutil.RootDirOpt(parentPath)).WorktreePrune(ctx)
}

// repairJJRepoPointer points the moved jj workspace at wsPath back at the
// main-checkout repo at parentPath. jj may store the pointer as a relative
// path, which breaks when the workspace moves to a different depth.
func repairJJRepoPointer(wsPath, parentPath string) error {
	return os.WriteFile(filepath.Join(wsPath, ".jj", "repo"), []byte(filepath.Join(parentPath, ".jj", "repo")), 0o644)
}

// convertWorktreeProject converts the worktree project at wtProj.Path between
// a plain git worktree and a colocated jj workspace in place, to match whether
// its main-checkout project at parentProj.Path uses jj. Files, including
// uncommitted changes, are left in place.
func convertWorktreeProject(ctx context.Context, wtProj, parentProj Project, wsName string) error {
	if !isJJRepo(parentProj.Path) {
		// A colocated jj workspace is already a git worktree; just drop jj.
		return os.RemoveAll(filepath.Join(wtProj.Path, ".jj"))
	}

	// Edge case: `jj workspace add` refuses a non-empty directory, so create
	// the workspace in a temporary directory at the same revision and move its
	// .git and .jj into place.
	rev, err := gitutil.New(gitutil.RootDirOpt(wtProj.Path)).CurrentRevision(ctx)
	if err != nil {
		return fmt.Errorf("reading current revision of %s: %w", wtProj.Path, err)
	}
	tmpDir := wtProj.Path + ".jj-tmp"
	_ = os.RemoveAll(tmpDir)
	if err := addJJWorkspace(ctx, parentProj.Path, tmpDir, wsName, rev); err != nil {
		_ = os.RemoveAll(tmpDir)
		return err
	}
	parentGit := gitutil.New(gitutil.RootDirOpt(parentProj.Path))
	// Drop the old git worktree: without its .git file, prune removes it.
	if err := os.Remove(filepath.Join(wtProj.Path, ".git")); err != nil {
		return err
	}
	if err := parentGit.WorktreePrune(ctx); err != nil {
		return err
	}
	for _, name := range []string{".git", ".jj"} {
		if err := os.Rename(filepath.Join(tmpDir, name), filepath.Join(wtProj.Path, name)); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(tmpDir); err != nil {
		return err
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", parentProj.Path, "worktree", "repair", wtProj.Path).CombinedOutput(); err != nil {
		return fmt.Errorf("git worktree repair failed for %s: %v\n%s", wtProj.Path, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// convertMismatchedWorktreeProjects finds worktree projects whose type (git
// worktree or jj workspace) doesn't match their main-checkout project, e.g.
// because jj was set up in the main checkout after the worktree was created.
// If convert is set, it converts them and reports whether any project was
// converted; otherwise it returns an error.
func convertMismatchedWorktreeProjects(ctx context.Context, worktreeProjects, parentProjects Projects, convert bool, wsName string) (bool, error) {
	var converted bool
	var errs []error
	for _, key := range sortedProjectKeys(worktreeProjects) {
		wp := worktreeProjects[key]
		pp, ok := parentProjects[key]
		if !ok {
			continue
		}
		if usesJJ(pp.Path) == isJJWorkspace(wp.Path) {
			continue
		}
		if !convert {
			errs = append(errs, fmt.Errorf("worktree project %s does not match %s (one uses jj, the other doesn't); rerun with -force to convert it in place", wp.Path, pp.Path))
			continue
		}
		log.Infof(ctx, "Converting worktree project %s to match %s", wp.Path, pp.Path)
		if err := convertWorktreeProject(ctx, wp, pp, wsName); err != nil {
			errs = append(errs, fmt.Errorf("converting %s: %w", wp.Path, err))
			continue
		}
		converted = true
	}
	return converted, errors.Join(errs...)
}
