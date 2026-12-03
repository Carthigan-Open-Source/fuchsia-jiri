// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cipd"
	"go.fuchsia.dev/jiri/gitutil"
	"go.fuchsia.dev/jiri/log"
	"golang.org/x/sync/errgroup"
)

func getProjectsThatNeedWorktrees(ctx context.Context) (rootProj *Project, projectsThatNeedWorktrees []Project, parentProjects Projects, manifestProjects Projects, pkgs Packages, err error) {
	checkout := jiri.CheckoutFromContext(ctx)
	parentProjects, err = LocalProjects(ctx, FullScan)
	if err != nil {
		return
	}

	localManifestProjects, err := getDefaultLocalManifestProjects(ctx)
	if err != nil {
		return
	}

	manifestProjects, _, pkgs, err = LoadManifestFile(ctx, checkout.JiriManifestFile(), parentProjects, localManifestProjects)
	if err != nil {
		return
	}

	if err := FilterOptionalProjectsPackages(ctx, checkout.FetchingAttrs, manifestProjects, pkgs); err != nil {
		return nil, nil, nil, nil, nil, err
	}

	for _, proj := range manifestProjects {
		if parentProj, ok := parentProjects[proj.Key()]; ok {
			relPath, err := filepath.Rel(checkout.Root, parentProj.Path)
			if err != nil {
				return nil, nil, nil, nil, nil, err
			}
			if relPath == "." {
				p := parentProj
				rootProj = &p
			} else {
				projectsThatNeedWorktrees = append(projectsThatNeedWorktrees, parentProj)
			}
		}
	}
	return
}

func WorktreeAdd(ctx context.Context, wtRoot string) error {
	checkout := jiri.CheckoutFromContext(ctx)
	if wtRoot == "" {
		return fmt.Errorf("worktree path is required")
	}
	if !filepath.IsAbs(wtRoot) {
		wtRoot = filepath.Clean(filepath.Join(checkout.Cwd, wtRoot))
	}
	var err error
	ctx, checkout, err = getMainCheckoutContext(ctx)
	if err != nil {
		return err
	}

	rootProj, projectsThatNeedWorktrees, _, _, _, err := getProjectsThatNeedWorktrees(ctx)
	if err != nil {
		return err
	}

	log.Debugf(ctx, "Projects that need worktrees: %d", len(projectsThatNeedWorktrees))
	for _, p := range projectsThatNeedWorktrees {
		log.Debugf(ctx, "Needing worktree: %s", p.Name)
	}

	if rootProj == nil && len(projectsThatNeedWorktrees) == 0 {
		return fmt.Errorf("no projects to provision")
	}

	// Provision root project first if it exists.
	if rootProj != nil {
		if err := createWorktree(ctx, *rootProj, checkout.Root, wtRoot); err != nil {
			return err
		}
	} else {
		// If no root project, we still need to create the worktree root directory.
		if err := os.MkdirAll(wtRoot, 0755); err != nil {
			return err
		}
	}

	// Create .jiri_root in worktree.
	wtJiriRoot := filepath.Join(wtRoot, jiri.RootMetaDir)
	if err := os.MkdirAll(wtJiriRoot, 0755); err != nil {
		return err
	}

	// Symlink bin directory from parent.
	parentBinDir := checkout.BinDir()
	wtBinDir := filepath.Join(wtJiriRoot, "bin")
	if err := os.Symlink(parentBinDir, wtBinDir); err != nil {
		return err
	}

	// Copy config files.
	parentConfigPath := filepath.Join(checkout.RootMetaDir(), jiri.ConfigFile)
	wtConfigPath := filepath.Join(wtJiriRoot, jiri.ConfigFile)

	cfg, err := jiri.ConfigFromFile(parentConfigPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		cfg = &jiri.Config{}
	}
	// Write parent_root to config; WorktreeSync persists WorktreeCurrentUpdateID
	// after syncing projects, packages, and hooks.
	cfg.WorktreeParentRoot = checkout.Root
	cfg.WorktreeCurrentUpdateID = ""
	if err := cfg.Write(wtConfigPath); err != nil {
		return err
	}

	// Copy update_history/latest from parent.
	parentLatestLink := checkout.UpdateHistoryLatestLink()
	if _, err := os.Stat(parentLatestLink); err == nil {
		wtUpdateHistoryDir := filepath.Join(wtJiriRoot, "update_history")
		if err := os.MkdirAll(wtUpdateHistoryDir, 0755); err != nil {
			return err
		}
		wtLatestLink := filepath.Join(wtUpdateHistoryDir, "latest")
		content, err := os.ReadFile(parentLatestLink)
		if err != nil {
			return err
		}
		if err := os.WriteFile(wtLatestLink, content, 0644); err != nil {
			return err
		}
	}

	if err := createWorktrees(ctx, projectsThatNeedWorktrees, checkout.Root, wtRoot); err != nil {
		return err
	}

	if err := registerWorktree(ctx, wtRoot); err != nil {
		return err
	}

	// Sync projects and run hooks.
	return WorktreeSync(ctx, wtRoot, false /*convertMismatched*/)
}

// groupProjectsByDepth groups projects by their path depth relative to rootPath,
// and returns the sorted depths.
func groupProjectsByDepth(projects []Project, rootPath string) (map[int][]Project, []int, error) {
	groups := make(map[int][]Project)
	var depths []int
	for _, proj := range projects {
		relPath, err := filepath.Rel(rootPath, proj.Path)
		if err != nil {
			return nil, nil, err
		}
		components := strings.Split(filepath.ToSlash(relPath), "/")
		depth := len(components)
		if _, ok := groups[depth]; !ok {
			depths = append(depths, depth)
		}
		groups[depth] = append(groups[depth], proj)
	}
	sort.Ints(depths)
	return groups, depths, nil
}

// runProjectsParallel runs a task function f concurrently for all projects in
// a slice, limited to the Jobs setting of ctx's Checkout and collecting all
// errors returned.
func runProjectsParallel(ctx context.Context, projects []Project, f func(Project) error) error {
	checkout := jiri.CheckoutFromContext(ctx)
	if len(projects) == 0 {
		return nil
	}
	limit := make(chan struct{}, checkout.Jobs)
	var g errgroup.Group
	var mu sync.Mutex
	var errs []error

	for _, proj := range projects {
		limit <- struct{}{}
		if err := ctx.Err(); err != nil {
			// Report cancellation once rather than as a failure for every
			// remaining project.
			<-limit
			mu.Lock()
			errs = append(errs, err)
			mu.Unlock()
			break
		}
		p := proj
		g.Go(func() error {
			defer func() { <-limit }()
			if err := f(p); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
			return nil
		})
	}

	g.Wait()
	return errors.Join(errs...)
}

// runProjectsParallelWithDepth groups projects by path depth relative to rootPath,
// and runs the task function f concurrently for each depth level sequentially
// (either shallower-to-deeper, or deeper-to-shallower if reverse is true).
func runProjectsParallelWithDepth(ctx context.Context, projects []Project, rootPath string, reverse bool, f func(Project) error) error {
	groups, depths, err := groupProjectsByDepth(projects, rootPath)
	if err != nil {
		return err
	}

	if reverse {
		slices.Reverse(depths)
	}

	for _, depth := range depths {
		group := groups[depth]
		if err := runProjectsParallel(ctx, group, f); err != nil {
			return err
		}
	}
	return nil
}

func createWorktrees(ctx context.Context, projects []Project, parentRoot, wtRoot string) error {
	jiri.TimerPush(ctx, "create worktrees")
	defer jiri.TimerPop(ctx)
	return runProjectsParallelWithDepth(ctx, projects, parentRoot, false /*reverse*/, func(p Project) error {
		return createWorktree(ctx, p, parentRoot, wtRoot)
	})
}

func createWorktree(ctx context.Context, proj Project, parentRoot, wtRoot string) error {
	relPath, err := filepath.Rel(parentRoot, proj.Path)
	if err != nil {
		return err
	}
	wtProjPath := filepath.Join(wtRoot, relPath)

	parentProjGit := gitutil.New(gitutil.RootDirOpt(proj.Path))
	if err := parentProjGit.WorktreePrune(ctx); err != nil {
		return err
	}
	rev, err := parentProjGit.CurrentRevision(ctx)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(wtProjPath), 0755); err != nil {
		return err
	}

	if usesJJ(proj.Path) {
		// Name the workspace after the worktree.
		if err := addJJWorkspace(ctx, proj.Path, wtProjPath, filepath.Base(wtRoot), rev); err != nil {
			return err
		}
	} else {
		isRootProject := relPath == "."
		if err := parentProjGit.WorktreeAdd(ctx, wtProjPath, rev, gitutil.ForceOpt(isRootProject), gitutil.DetachOpt(true)); err != nil {
			return fmt.Errorf("git worktree add failed for %s: %v", proj.Name, err)
		}
	}

	return nil
}

func getWorkspaceContext(ctx context.Context, root string) (*jiri.Checkout, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	if root == "" {
		root = checkout.Root
	}
	if !filepath.IsAbs(root) {
		root = filepath.Clean(filepath.Join(checkout.Cwd, root))
	}

	wsCheckout := *checkout
	wsCheckout.Root = root
	wsCheckout.Cwd = root
	if root != checkout.Root {
		wsCheckout.WorktreeParentRoot = ""
		wsCheckout.WorktreeCurrentUpdateID = ""
	}

	cfgPath := filepath.Join(root, jiri.RootMetaDir, jiri.ConfigFile)
	cfg, err := jiri.ConfigFromFile(cfgPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if root != checkout.Root {
			if err := wsCheckout.ApplyConfig(&jiri.Config{}); err != nil {
				return nil, err
			}
		}
		return &wsCheckout, nil
	}
	wsCheckout.WorktreeParentRoot = cfg.WorktreeParentRoot
	wsCheckout.WorktreeCurrentUpdateID = cfg.WorktreeCurrentUpdateID
	cfg.InheritParentPrebuilt(wsCheckout.WorktreeParentRoot)
	if err := wsCheckout.ApplyConfig(cfg); err != nil {
		return nil, err
	}
	return &wsCheckout, nil
}

// getMainCheckoutContext returns a context and Checkout rooted at the parent
// main checkout when ctx carries a worktree Checkout. If ctx already carries
// the main checkout, it is returned unchanged.
func getMainCheckoutContext(ctx context.Context) (context.Context, *jiri.Checkout, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	for checkout.WorktreeParentRoot != "" {
		parentRoot := checkout.WorktreeParentRoot
		var err error
		checkout, err = getWorkspaceContext(ctx, parentRoot)
		if err != nil {
			return nil, nil, err
		}
		if checkout.WorktreeParentRoot == parentRoot {
			checkout.WorktreeParentRoot = ""
		}
		ctx = jiri.WithCheckout(ctx, checkout)
	}
	return ctx, checkout, nil
}

// WorktreeSync synchronizes the worktree at wtRoot with its parent checkout.
// Worktree projects that don't match their main-checkout project (a git
// worktree where the main checkout now uses jj, or vice versa) are converted
// in place if convertMismatched is set, and are an error otherwise.
func WorktreeSync(ctx context.Context, wtRoot string, convertMismatched bool) error {
	checkout, err := getWorkspaceContext(ctx, wtRoot)
	if err != nil {
		return err
	}
	ctx = jiri.WithCheckout(ctx, checkout)

	if checkout.WorktreeParentRoot == "" {
		return fmt.Errorf("not in a worktree")
	}

	wasSynced := checkout.WorktreeSynced()

	parentConfigPath := filepath.Join(checkout.WorktreeParentRoot, jiri.RootMetaDir, jiri.ConfigFile)
	parentCfg, err := jiri.ConfigFromFile(parentConfigPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		parentCfg = &jiri.Config{}
	}
	if err := checkout.ApplyConfig(parentCfg); err != nil {
		return err
	}

	parentCheckout := *checkout
	parentCheckout.Root = checkout.WorktreeParentRoot
	parentCheckout.Cwd = checkout.WorktreeParentRoot
	parentCheckout.WorktreeParentRoot = ""
	parentCheckout.WorktreeCurrentUpdateID = ""
	parentCtx := jiri.WithCheckout(ctx, &parentCheckout)

	jiri.TimerPush(ctx, "load parent projects")
	parentLocalProjects, targetRevisions, err := loadParentProjectsForWorktreeSync(parentCtx)
	jiri.TimerPop(ctx)
	if err != nil {
		return err
	}

	jiri.TimerPush(ctx, "load worktree projects")
	worktreeProjects, relocated, err := loadAndRelocateWorktreeProjects(ctx, &parentCheckout, parentLocalProjects)
	jiri.TimerPop(ctx)
	if err != nil {
		return err
	}

	localManifestProjects, err := getDefaultLocalManifestProjects(parentCtx)
	if err != nil {
		return err
	}
	jiri.TimerPush(ctx, "load manifest")
	targetProjects, hooks, pkgs, err := loadManifestFile(parentCtx, parentCheckout.JiriManifestFile(), maps.Clone(parentLocalProjects), localManifestProjects, true /*disallowClone*/)
	jiri.TimerPop(ctx)
	if err != nil {
		return err
	}
	alignedHookPaths := make(map[HookKey]string, len(hooks))
	for _, key := range sortedProjectKeys(targetProjects) {
		tp := targetProjects[key]
		origManifestPath := filepath.Clean(tp.Path)
		if err := tp.relativizePaths(parentCheckout.Root); err != nil {
			return err
		}
		tp.absolutizePaths(checkout.Root)
		if parentProj, ok := parentLocalProjects[key]; ok {
			relParentPath, err := filepath.Rel(parentCheckout.Root, parentProj.Path)
			if err != nil {
				return err
			}
			tp.Path = filepath.Join(checkout.Root, relParentPath)
		}
		targetProjects[key] = tp
		for hKey, hook := range hooks {
			cleanHookProj := filepath.Clean(hook.ProjectName)
			if filepath.Clean(hook.ActionPath) == origManifestPath &&
				(tp.Name == cleanHookProj || strings.HasSuffix(tp.Name, string(filepath.Separator)+cleanHookProj)) {
				alignedHookPaths[hKey] = tp.Path
			}
		}
	}
	for _, key := range slices.SortedFunc(maps.Keys(hooks), func(a, b HookKey) int {
		return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.projectName, b.projectName))
	}) {
		hook := hooks[key]
		if alignedPath, ok := alignedHookPaths[key]; ok {
			hook.ActionPath = alignedPath
		} else {
			relActionPath, err := filepath.Rel(parentCheckout.Root, hook.ActionPath)
			if err != nil {
				return err
			}
			hook.ActionPath = filepath.Join(checkout.Root, relActionPath)
		}
		hooks[key] = hook
	}
	if err := FilterOptionalProjectsPackages(ctx, checkout.FetchingAttrs, targetProjects, pkgs); err != nil {
		return err
	}

	if err := probeUnrepresentedTargetPaths(ctx, worktreeProjects, targetProjects); err != nil {
		return err
	}
	MatchLocalWithRemote(worktreeProjects, targetProjects)

	// Convert worktree projects that are git worktrees while the main checkout
	// uses jj, or vice versa (or fail, unless convertMismatched is set). Any jj
	// workspace created by the conversion is named after the worktree directory,
	// matching the name WorktreeAdd gives new workspaces.
	converted, err := convertMismatchedWorktreeProjects(ctx, worktreeProjects, parentLocalProjects, convertMismatched, filepath.Base(checkout.Root))
	if err != nil {
		return err
	}

	for key, tp := range targetProjects {
		if rev, ok := targetRevisions[key]; ok {
			tp.Revision = rev
			targetProjects[key] = tp
		}
	}

	jiri.TimerPush(ctx, "sync worktree projects")
	projectsChanged, err := syncWorktreeProjects(ctx, &parentCheckout, parentLocalProjects, worktreeProjects, targetProjects)
	jiri.TimerPop(ctx)
	if err != nil {
		return err
	}
	projectsChanged = projectsChanged || relocated || converted

	jiri.TimerPush(ctx, "sync worktree packages")
	packagesChanged, err := syncWorktreePackages(ctx, &parentCheckout, pkgs)
	jiri.TimerPop(ctx)
	if err != nil {
		return err
	}

	manifestChanged, err := syncWorktreeManifest(checkout.WorktreeParentRoot, checkout.Root)
	if err != nil {
		return err
	}

	if err := linkWorktreePackageCache(ctx, checkout); err != nil {
		return err
	}

	if err := writeUpdateHistorySnapshotFromProjects(ctx, worktreeProjects, hooks, pkgs); err != nil {
		return err
	}

	if (!wasSynced || projectsChanged || packagesChanged || manifestChanged) && len(hooks) > 0 {
		if err := RunHooks(ctx, hooks, DefaultHookTimeout); err != nil {
			return err
		}
	}

	syncWorktreeConfigFile(ctx, checkout, parentCfg)
	return nil
}

// linkWorktreePackageCache points the worktree's .jiri_root/packages at the
// package cache it shares with its parent checkout.
//
// Jiri itself always finds the cache via PackageCacheDir(), but tools outside
// Jiri expect <root>/.jiri_root/packages to exist, e.g. to check that a
// prebuilt resolves into the package cache. Doing this on every sync, rather
// than only in WorktreeAdd, also fixes worktrees created before the link
// existed.
func linkWorktreePackageCache(ctx context.Context, checkout *jiri.Checkout) error {
	target := checkout.PackageCacheDir()
	link := filepath.Join(checkout.RootMetaDir(), "packages")
	fi, err := os.Lstat(link)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case fi.Mode()&os.ModeSymlink == 0:
		// Don't delete a real directory, which may hold packages that nothing
		// else has a copy of.
		log.Warningf(ctx, "Not linking %s to the shared package cache because it isn't a symlink; to share the cache, move its contents into %s and delete it", link, target)
		return nil
	default:
		if current, err := os.Readlink(link); err == nil && current == target {
			return nil
		}
	}
	// The cache may not exist yet if no packages have been fetched, and a
	// dangling link would break tools that resolve it.
	if err := os.MkdirAll(target, 0755); err != nil {
		return err
	}
	// Create the link under a temporary name and rename it into place, so
	// that concurrent syncs of the same worktree don't fail with EEXIST.
	tmp := fmt.Sprintf("%s.tmp%d", link, os.Getpid())
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, link); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// syncWorktreeManifest synchronizes .jiri_manifest from parentRoot into wtRoot,
// preserving valid in-checkout relative symlinks, rewriting external or
// parent-only relative symlinks to parentRoot, and avoiding unnecessary writes.
func syncWorktreeManifest(parentRoot, wtRoot string) (bool, error) {
	parentManifest := filepath.Join(parentRoot, jiri.JiriManifestFile)
	wtManifest := filepath.Join(wtRoot, jiri.JiriManifestFile)

	fi, err := os.Lstat(parentManifest)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}

	if fi.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(parentManifest)
		if err != nil {
			return false, err
		}
		if !filepath.IsAbs(target) {
			parentTarget := filepath.Join(parentRoot, target)
			rel, relErr := filepath.Rel(parentRoot, parentTarget)
			if relErr != nil || !filepath.IsLocal(rel) || !filepath.IsLocal(target) {
				target = parentTarget
			} else if _, statErr := os.Stat(filepath.Join(wtRoot, target)); statErr != nil {
				target = parentTarget
			}
		}
		if wtFi, err := os.Lstat(wtManifest); err == nil {
			if wtFi.Mode()&os.ModeSymlink != 0 {
				if wtTarget, err := os.Readlink(wtManifest); err == nil && wtTarget == target {
					return false, nil
				}
			}
			if err := os.Remove(wtManifest); err != nil {
				return false, err
			}
		} else if !os.IsNotExist(err) {
			return false, err
		}
		if err := os.Symlink(target, wtManifest); err != nil {
			return false, err
		}
		return true, nil
	}

	content, err := os.ReadFile(parentManifest)
	if err != nil {
		return false, err
	}
	if wtFi, err := os.Lstat(wtManifest); err == nil {
		if wtFi.Mode().IsRegular() {
			if existing, err := os.ReadFile(wtManifest); err == nil && bytes.Equal(existing, content) {
				return false, nil
			}
		}
	} else if !os.IsNotExist(err) {
		return false, err
	}

	tmpFile, err := os.CreateTemp(wtRoot, ".jiri_manifest.tmp*")
	if err != nil {
		return false, err
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			os.Remove(tmpPath)
		}
	}()
	if _, err := tmpFile.Write(content); err != nil {
		tmpFile.Close()
		return false, err
	}
	if err := tmpFile.Close(); err != nil {
		return false, err
	}
	if err := os.Chmod(tmpPath, fi.Mode().Perm()); err != nil {
		return false, err
	}
	if err := os.Rename(tmpPath, wtManifest); err != nil {
		return false, err
	}
	cleanupTmp = false
	return true, nil
}

// syncWorktreeConfigFile persists parent config settings and the current parent
// update ID into <wt>/.jiri_root/config when changed.
func syncWorktreeConfigFile(ctx context.Context, checkout *jiri.Checkout, parentCfg *jiri.Config) {
	cfgPath := filepath.Join(checkout.Root, jiri.RootMetaDir, jiri.ConfigFile)
	existingCfg, err := jiri.ConfigFromFile(cfgPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Warningf(ctx, "Failed to read config %s: %v", cfgPath, err)
		return
	}

	newCfg := *parentCfg
	newCfg.PartialSkip = slices.Clone(parentCfg.PartialSkip)
	newCfg.ExcludeDirs = slices.Clone(parentCfg.ExcludeDirs)
	newCfg.WorktreeParentRoot = checkout.WorktreeParentRoot
	newCfg.WorktreeCurrentUpdateID = checkout.WorktreeCurrentUpdateID
	if parentID, err := jiri.GetParentUpdateID(checkout.WorktreeParentRoot); err == nil {
		newCfg.WorktreeCurrentUpdateID = parentID
		checkout.WorktreeCurrentUpdateID = parentID
	}

	if existingCfg != nil && reflect.DeepEqual(existingCfg, &newCfg) {
		return
	}
	if err := newCfg.Write(cfgPath); err != nil {
		log.Warningf(ctx, "Failed to write config: %v", err)
	}
}

// sortedProjectKeys returns keys from projects in deterministic ProjectKey order.
func sortedProjectKeys(projects Projects) []ProjectKey {
	return slices.SortedFunc(maps.Keys(projects), func(a, b ProjectKey) int {
		return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.remote, b.remote))
	})
}

// resolveProjectGitDirs resolves a project's per-worktree git directory and
// shared common git directory directly from <projPath>/.git without spawning git.
func resolveProjectGitDirs(projPath string) (gitDir, commonGitDir string, ok bool) {
	if evaluated, err := filepath.EvalSymlinks(projPath); err == nil {
		projPath = evaluated
	}
	dotGit := filepath.Join(projPath, ".git")
	fi, err := os.Stat(dotGit)
	if err != nil {
		return "", "", false
	}
	if fi.IsDir() {
		gitDir = dotGit
	} else {
		data, err := os.ReadFile(dotGit)
		if err != nil {
			return "", "", false
		}
		line := strings.TrimSpace(string(data))
		after, found := strings.CutPrefix(line, "gitdir:")
		if !found {
			return "", "", false
		}
		gitDir = strings.TrimSpace(after)
		if !filepath.IsAbs(gitDir) {
			gitDir = filepath.Join(projPath, gitDir)
		}
	}

	if _, err := os.Stat(filepath.Join(gitDir, "HEAD")); err != nil {
		return "", "", false
	}

	commonGitDir = gitDir
	if commonBytes, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		relCommon := strings.TrimSpace(string(commonBytes))
		if relCommon != "" {
			if filepath.IsAbs(relCommon) {
				commonGitDir = filepath.Clean(relCommon)
			} else {
				commonGitDir = filepath.Join(gitDir, relCommon)
			}
		}
	}

	if _, err := os.Stat(filepath.Join(commonGitDir, jiri.ProjectMetaDir, jiri.ProjectMetaFile)); err != nil {
		return "", "", false
	}
	return gitDir, commonGitDir, true
}

// readHeadRevision returns the commit SHA checked out at projPath, reading
// detached HEAD directly from <gitDir>/HEAD when possible and falling back to git.
func readHeadRevision(ctx context.Context, projPath, gitDir string) (string, error) {
	if headBytes, err := os.ReadFile(filepath.Join(gitDir, "HEAD")); err == nil {
		head := strings.TrimSpace(string(headBytes))
		if sha1Re.MatchString(head) {
			return head, nil
		}
	}
	return gitutil.New(gitutil.RootDirOpt(projPath)).CurrentRevision(ctx)
}

// readLooseOrPackedRef reads an exact ref's SHA from a loose file under baseDir
// or from <commonGitDir>/packed-refs without spawning git.
func readLooseOrPackedRef(baseDir, commonGitDir, ref string) (string, bool) {
	if data, err := os.ReadFile(filepath.Join(baseDir, filepath.FromSlash(ref))); err == nil {
		val := strings.TrimSpace(string(data))
		if sha1Re.MatchString(val) {
			return val, true
		}
		return "", false
	}
	if packedData, err := os.ReadFile(filepath.Join(commonGitDir, "packed-refs")); err == nil {
		suffix := " " + ref
		for line := range strings.SplitSeq(string(packedData), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "#") || strings.HasPrefix(line, "^") {
				continue
			}
			if before, found := strings.CutSuffix(line, suffix); found && sha1Re.MatchString(before) {
				return before, true
			}
		}
	}
	return "", false
}

// readProjectJiriHead reads the project's JIRI_HEAD SHA without spawning git
// when using the files ref backend, falling back to git for reftable repos.
func readProjectJiriHead(ctx context.Context, projPath, gitDir, commonGitDir string) (string, bool) {
	if jh, ok := readLooseOrPackedRef(gitDir, commonGitDir, "JIRI_HEAD"); ok {
		return jh, true
	}
	if isPathDir(filepath.Join(gitDir, "reftable")) || isPathDir(filepath.Join(commonGitDir, "reftable")) {
		jh, err := gitutil.New(gitutil.RootDirOpt(projPath)).CurrentRevisionForRef(ctx, "JIRI_HEAD")
		if err == nil && sha1Re.MatchString(jh) {
			return jh, true
		}
	}
	return "", false
}

// jiriRevisionFilesUpToDate reports whether JIRI_HEAD and refs/remotes/jiri/head
// already point to expectedRev and legacy JIRI_LAST_BASE is absent.
func jiriRevisionFilesUpToDate(ctx context.Context, projPath, gitDir, commonGitDir, expectedRev string) bool {
	if !sha1Re.MatchString(expectedRev) {
		return false
	}
	if _, err := os.Lstat(filepath.Join(gitDir, "JIRI_LAST_BASE")); err == nil {
		return false
	}
	if jh, ok := readLooseOrPackedRef(gitDir, commonGitDir, "JIRI_HEAD"); ok && jh == expectedRev {
		if rjh, ok := readLooseOrPackedRef(commonGitDir, commonGitDir, "refs/remotes/jiri/head"); ok && rjh == expectedRev {
			return true
		}
	}
	if isPathDir(filepath.Join(gitDir, "reftable")) || isPathDir(filepath.Join(commonGitDir, "reftable")) {
		scm := gitutil.New(gitutil.RootDirOpt(projPath))
		jh, err1 := scm.CurrentRevisionForRef(ctx, "JIRI_HEAD")
		rjh, err2 := scm.CurrentRevisionForRef(ctx, "refs/remotes/jiri/head")
		return err1 == nil && jh == expectedRev && err2 == nil && rjh == expectedRev
	}
	return false
}

// tryLoadProjectAtPath loads Jiri project metadata and current HEAD revision
// for path if path is a valid Jiri git repository or worktree.
func tryLoadProjectAtPath(ctx context.Context, projPath string) (Project, bool, error) {
	gitDir, commonGitDir, ok := resolveProjectGitDirs(projPath)
	if !ok {
		return Project{}, false, nil
	}
	metadataFile := filepath.Join(commonGitDir, jiri.ProjectMetaDir, jiri.ProjectMetaFile)
	proj, err := ProjectFromFile(ctx, metadataFile)
	if err != nil {
		return Project{}, false, err
	}
	proj.Path = projPath
	localConfigFile := filepath.Join(commonGitDir, jiri.ProjectMetaDir, jiri.ProjectConfigFile)
	proj.LocalConfig, err = LocalConfigFromFile(ctx, localConfigFile)
	if err != nil {
		return Project{}, false, fmt.Errorf("Error while reading config for project %s(%s): %s", proj.Name, projPath, err)
	}
	rev, err := readHeadRevision(ctx, projPath, gitDir)
	if err != nil {
		return Project{}, false, err
	}
	proj.Revision = rev
	return *proj, true, nil
}

// loadParentProjectsForWorktreeSync loads the parent checkout's local projects
// and target sync-point revisions, reading update_history/latest directly in
// pure Go when all snapshot projects exist on disk and falling back to FullScan.
//
// Because update_history/latest records each project's checked-out HEAD at the
// time of jiri update (which may be a local branch rather than JIRI_HEAD), each
// project's JIRI_HEAD is preferred whenever update_history/latest exists.
func loadParentProjectsForWorktreeSync(parentCtx context.Context) (Projects, map[ProjectKey]string, error) {
	parentCheckout := jiri.CheckoutFromContext(parentCtx)
	parentLatestSnapshot := parentCheckout.UpdateHistoryLatestLink()
	latestSnapshotExists, err := isFile(parentLatestSnapshot)
	if err != nil {
		return nil, nil, err
	}

	targetRevisions := make(map[ProjectKey]string)
	if latestSnapshotExists {
		snapshotProjects, _, _, err := LoadSnapshotFile(parentCtx, parentLatestSnapshot)
		if err != nil && err != errVersionMismatch {
			return nil, nil, err
		}
		if err == nil {
			allExist := true
			for _, key := range sortedProjectKeys(snapshotProjects) {
				p := snapshotProjects[key]
				targetRevisions[key] = p.Revision
				gitDir, commonGitDir, ok := resolveProjectGitDirs(p.Path)
				if !ok {
					allExist = false
					continue
				}
				localConfigFile := filepath.Join(commonGitDir, jiri.ProjectMetaDir, jiri.ProjectConfigFile)
				p.LocalConfig, err = LocalConfigFromFile(parentCtx, localConfigFile)
				if err != nil {
					return nil, nil, fmt.Errorf("Error while reading config for project %s(%s): %s", p.Name, p.Path, err)
				}
				if jh, ok := readProjectJiriHead(parentCtx, p.Path, gitDir, commonGitDir); ok {
					targetRevisions[key] = jh
				}
				snapshotProjects[key] = p
			}
			if allExist {
				return snapshotProjects, targetRevisions, nil
			}
		}
	}

	parentLocalProjects, err := LocalProjects(parentCtx, FullScan)
	if err != nil {
		return nil, nil, err
	}
	for key, p := range parentLocalProjects {
		if latestSnapshotExists {
			if gitDir, commonGitDir, ok := resolveProjectGitDirs(p.Path); ok {
				if jh, ok := readProjectJiriHead(parentCtx, p.Path, gitDir, commonGitDir); ok {
					targetRevisions[key] = jh
					continue
				}
			}
		}
		if _, ok := targetRevisions[key]; !ok {
			targetRevisions[key] = p.Revision
		}
	}
	return parentLocalProjects, targetRevisions, nil
}

// loadAndRelocateWorktreeProjects relocates any worktree projects whose paths
// moved in the parent checkout and loads the worktree's local projects without
// scanning the full directory tree when update_history/latest is available.
func loadAndRelocateWorktreeProjects(ctx context.Context, parentCheckout *jiri.Checkout, parentLocalProjects Projects) (Projects, bool, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	wtLatestSnapshot := checkout.UpdateHistoryLatestLink()
	ok, err := isFile(wtLatestSnapshot)
	if err != nil {
		return nil, false, fmt.Errorf("checking worktree snapshot %s: %w", wtLatestSnapshot, err)
	}
	if !ok {
		projs, err := LocalProjects(ctx, FullScan)
		return projs, false, err
	}

	wtSnapshotProjects, _, _, err := LoadSnapshotFile(ctx, wtLatestSnapshot)
	if err != nil {
		if err == errVersionMismatch {
			projs, scanErr := LocalProjects(ctx, FullScan)
			return projs, false, scanErr
		}
		return nil, false, fmt.Errorf("loading worktree snapshot %s: %w", wtLatestSnapshot, err)
	}

	relocated, err := relocateSnapshotWorktreeProjects(ctx, parentCheckout, parentLocalProjects, wtSnapshotProjects)
	if err != nil {
		return nil, false, err
	}

	worktreeProjects := make(Projects, len(wtSnapshotProjects))
	for _, key := range sortedProjectKeys(wtSnapshotProjects) {
		p := wtSnapshotProjects[key]
		gitDir, commonGitDir, dirsOK := resolveProjectGitDirs(p.Path)
		if !dirsOK {
			if _, statErr := os.Stat(filepath.Join(p.Path, ".git")); os.IsNotExist(statErr) {
				// Project directory is missing in the worktree; omit so
				// syncWorktreeProjects can re-provision it if still in manifest.
				continue
			}
			projs, scanErr := LocalProjects(ctx, FullScan)
			return projs, relocated, scanErr
		}
		localConfigFile := filepath.Join(commonGitDir, jiri.ProjectMetaDir, jiri.ProjectConfigFile)
		p.LocalConfig, err = LocalConfigFromFile(ctx, localConfigFile)
		if err != nil {
			return nil, relocated, fmt.Errorf("Error while reading config for project %s(%s): %s", p.Name, p.Path, err)
		}
		p.Revision, err = readHeadRevision(ctx, p.Path, gitDir)
		if err != nil {
			return nil, relocated, fmt.Errorf("Can't get revision for project %q: %v", p.Name, err)
		}
		worktreeProjects[key] = p
	}
	return worktreeProjects, relocated, nil
}

// probeUnrepresentedTargetPaths checks target project paths not yet present in
// worktreeProjects and loads any existing Jiri project on disk under its own
// ProjectKey so MatchLocalWithRemote can validate Name/Remote identity.
func probeUnrepresentedTargetPaths(ctx context.Context, worktreeProjects, targetProjects Projects) error {
	occupiedPaths := make(map[string]bool, len(worktreeProjects))
	for _, wp := range worktreeProjects {
		occupiedPaths[filepath.Clean(wp.Path)] = true
	}
	for _, key := range sortedProjectKeys(targetProjects) {
		tp := targetProjects[key]
		cleanPath := filepath.Clean(tp.Path)
		if occupiedPaths[cleanPath] {
			continue
		}
		existing, ok, err := tryLoadProjectAtPath(ctx, tp.Path)
		if err != nil {
			return err
		}
		if ok {
			if _, exists := worktreeProjects[existing.Key()]; !exists {
				worktreeProjects[existing.Key()] = existing
			}
			occupiedPaths[cleanPath] = true
		}
	}
	return nil
}

// checkNewWorktreeProjectPath verifies that tp.Path is not already occupied by
// an unrelated project, repository, or non-empty directory before provisioning.
func checkNewWorktreeProjectPath(tp Project, isRootProject bool, worktreeProjects Projects) error {
	cleanTarget := filepath.Clean(tp.Path)
	for _, wk := range sortedProjectKeys(worktreeProjects) {
		wp := worktreeProjects[wk]
		if filepath.Clean(wp.Path) == cleanTarget {
			return fmt.Errorf("cannot provision project %q at %s: path is already occupied by project %q (%s)", tp.Name, tp.Path, wp.Name, wp.Remote)
		}
	}
	if isRootProject {
		for _, vcsEntry := range []string{".git", ".jj"} {
			if _, err := os.Lstat(filepath.Join(tp.Path, vcsEntry)); err == nil {
				return fmt.Errorf("cannot provision project %q at %s: path is already occupied by an existing repository", tp.Name, tp.Path)
			}
		}
		return nil
	}
	fi, err := os.Lstat(tp.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("cannot provision project %q at %s: path already exists and is not a directory", tp.Name, tp.Path)
	}
	empty, err := isEmpty(tp.Path)
	if err != nil {
		return err
	}
	if !empty {
		return fmt.Errorf("cannot provision project %q at %s: directory already exists and is not empty", tp.Name, tp.Path)
	}
	return nil
}

// syncWorktreeProjects provisions missing manifest projects as git worktrees
// (or jj workspaces), checks out target revisions in parallel, and keeps
// JIRI_HEAD and refs/remotes/jiri/head synchronized.
func syncWorktreeProjects(ctx context.Context, parentCheckout *jiri.Checkout, parentLocalProjects, worktreeProjects, targetProjects Projects) (bool, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	var changed atomic.Bool

	var missingRootProj *Project
	var missingSubProjs []Project
	for _, key := range sortedProjectKeys(targetProjects) {
		tp := targetProjects[key]
		if _, exists := worktreeProjects[key]; exists {
			continue
		}
		parentProj, ok := parentLocalProjects[key]
		if !ok {
			return false, fmt.Errorf("project %q (%s) is missing in parent checkout %s; run 'jiri update' first", tp.Name, tp.Path, parentCheckout.Root)
		}
		relPath, err := filepath.Rel(parentCheckout.Root, parentProj.Path)
		if err != nil {
			return false, err
		}
		isRootProject := relPath == "."
		if err := checkNewWorktreeProjectPath(tp, isRootProject, worktreeProjects); err != nil {
			return false, err
		}
		if isRootProject {
			p := parentProj
			missingRootProj = &p
		} else {
			missingSubProjs = append(missingSubProjs, parentProj)
		}
	}

	parentCtx := jiri.WithCheckout(ctx, parentCheckout)
	if missingRootProj != nil {
		if err := createWorktree(parentCtx, *missingRootProj, parentCheckout.Root, checkout.Root); err != nil {
			return false, err
		}
		changed.Store(true)
	}
	if len(missingSubProjs) > 0 {
		if err := createWorktrees(parentCtx, missingSubProjs, parentCheckout.Root, checkout.Root); err != nil {
			return false, err
		}
		changed.Store(true)
	}
	if missingRootProj != nil || len(missingSubProjs) > 0 {
		created := missingSubProjs
		if missingRootProj != nil {
			created = append([]Project{*missingRootProj}, created...)
		}
		for _, parentProj := range created {
			key := parentProj.Key()
			tp := targetProjects[key]
			wp, ok, err := tryLoadProjectAtPath(ctx, tp.Path)
			if err != nil {
				return false, err
			}
			if !ok {
				return false, fmt.Errorf("newly provisioned worktree project %q missing git metadata at %s", tp.Name, tp.Path)
			}
			wp.ComputedKey = key
			worktreeProjects[key] = wp
		}
	}

	var projs []Project
	for _, key := range sortedProjectKeys(worktreeProjects) {
		if _, ok := targetProjects[key]; ok {
			wp := worktreeProjects[key]
			if wp.LocalConfig.Ignore || wp.LocalConfig.NoUpdate {
				log.Warningf(ctx, "Project %s(%s) won't be updated due to its local-config", wp.Name, wp.Path)
				continue
			}
			projs = append(projs, wp)
		}
	}

	var mu sync.Mutex
	err := runProjectsParallel(ctx, projs, func(wp Project) error {
		key := wp.Key()
		targetProj := targetProjects[key]

		gitDir, commonGitDir, gitDirsOK := resolveProjectGitDirs(wp.Path)
		currentRev := wp.Revision

		targetRev := targetProj.Revision
		if targetRev == "" || targetRev == "HEAD" {
			targetRev = "refs/remotes/origin/main"
		}

		var resolvedTargetRev string
		if sha1Re.MatchString(currentRev) && currentRev == targetRev {
			resolvedTargetRev = currentRev
		} else {
			scm := gitutil.New(gitutil.RootDirOpt(wp.Path))
			var err error
			resolvedTargetRev, err = scm.CurrentRevisionForRef(ctx, targetRev)
			if err != nil {
				if err := scm.Fetch(ctx, "origin"); err != nil {
					return fmt.Errorf("failed to fetch for %s: %v", wp.Name, err)
				}
				resolvedTargetRev, err = scm.CurrentRevisionForRef(ctx, targetRev)
				if err != nil {
					return fmt.Errorf("failed to resolve %s after fetch for %s: %v", targetRev, wp.Name, err)
				}
			}
		}

		updated := targetProj
		updated.Path = wp.Path
		updated.LocalConfig = wp.LocalConfig
		updated.Revision = resolvedTargetRev

		// Update JIRI_HEAD and refs/remotes/jiri/head before checking out so
		// secondary jj workspaces auto-import resolvedTargetRev even when it is
		// only on detached HEAD in the parent checkout.
		if !gitDirsOK || !jiriRevisionFilesUpToDate(ctx, updated.Path, gitDir, commonGitDir, resolvedTargetRev) {
			if err := updated.writeJiriRevisionFiles(ctx); err != nil {
				return err
			}
		}

		if currentRev != resolvedTargetRev {
			if isJJWorkspace(wp.Path) {
				if err := checkoutJJWorkspace(ctx, wp.Path, resolvedTargetRev); err != nil {
					return fmt.Errorf("failed to check out %s to %s: %v", wp.Name, resolvedTargetRev, err)
				}
			} else {
				scm := gitutil.New(gitutil.RootDirOpt(wp.Path))
				if err := scm.Checkout(ctx, resolvedTargetRev, gitutil.DetachOpt(true)); err != nil {
					return fmt.Errorf("failed to checkout %s to %s: %v", wp.Name, resolvedTargetRev, err)
				}
			}
			changed.Store(true)
		}

		mu.Lock()
		worktreeProjects[key] = updated
		mu.Unlock()
		return nil
	})
	return changed.Load(), err
}

// syncWorktreePackages projects prebuilt hardlink forests into the worktree
// directly from the parent checkout's cache stamps and shared package cache
// without invoking CIPD, falling back to FetchPackages when a non-CIPD
// prebuilt provider is configured or when the parent cache is unmigrated,
// incomplete, or out of date.
func syncWorktreePackages(ctx context.Context, parentCheckout *jiri.Checkout, pkgs Packages) (bool, error) {
	if len(pkgs) == 0 {
		if err := garbageCollectObsoletePrebuilt(ctx, pkgs); err != nil {
			return false, err
		}
		if err := writeAttributesJSON(ctx); err != nil {
			return false, err
		}
		return false, nil
	}

	checkout := jiri.CheckoutFromContext(ctx)
	if checkout != nil && checkout.PrebuiltProvider != "" && checkout.PrebuiltProvider != jiri.DefaultPrebuiltProvider {
		if err := FetchPackages(ctx, pkgs, DefaultPackageTimeout); err != nil {
			return false, err
		}
		return true, nil
	}

	hasInternalPkgs := false
	for _, pkg := range pkgs {
		if pkg.Internal {
			hasInternalPkgs = true
			break
		}
	}

	pkgsWAccess, changed, ok, err := tryLinkPackagesFromParentCache(ctx, parentCheckout, pkgs, hasInternalPkgs)
	if err != nil {
		return false, err
	}
	if !ok {
		log.Debugf(ctx, "Parent package cache incomplete or out of date; falling back to FetchPackages")
		if err := FetchPackages(ctx, pkgs, DefaultPackageTimeout); err != nil {
			return false, err
		}
		return true, nil
	}

	if err := garbageCollectObsoletePrebuilt(ctx, pkgsWAccess); err != nil {
		return false, err
	}
	if hasInternalPkgs {
		if err := writePackageJSON(ctx, len(pkgs) == len(pkgsWAccess)); err != nil {
			return false, err
		}
	}
	if err := writeAttributesJSON(ctx); err != nil {
		return false, err
	}
	return changed, nil
}

type expectedPkgInstance struct {
	pkg             Package
	concreteName    string
	expectedID      string
	expectedVersion string
}

// resolvePkgForCurrentPlatform expands pkg's CIPD path for cipd.CurrentPlatform
// and extracts its pinned instance ID (if locked or raw instance ID) or tag.
func resolvePkgForCurrentPlatform(pkg Package) (expectedPkgInstance, bool, error) {
	p := pkg
	plats, err := p.GetPlatforms()
	if err != nil {
		return expectedPkgInstance{}, false, err
	}
	decl, err := cipd.Decl(p.Name, plats)
	if err != nil {
		return expectedPkgInstance{}, false, err
	}
	expanded, err := cipd.ResolvePlatforms(decl, []cipd.Platform{cipd.CurrentPlatform})
	if err != nil {
		return expectedPkgInstance{}, false, err
	}
	if len(expanded) == 0 {
		return expectedPkgInstance{}, false, nil
	}
	concreteName := strings.TrimRight(expanded[0], "/")
	res := expectedPkgInstance{
		pkg:             pkg,
		concreteName:    concreteName,
		expectedVersion: pkg.Version,
	}
	if len(pkg.Instances) > 0 {
		for _, inst := range pkg.Instances {
			if strings.TrimRight(inst.Name, "/") == concreteName {
				res.expectedID = inst.ID
				return res, true, nil
			}
		}
		res.expectedID = pkg.Instances[0].ID
		return res, true, nil
	}
	if cipd.IsInstanceID(pkg.Version) {
		res.expectedID = pkg.Version
	}
	return res, true, nil
}

// tryLinkPackagesFromParentCache attempts to project all manifest packages for
// the worktree directly from the parent checkout's .jiri_cache_hash stamps and
// shared .jiri_root/packages/instances cache while holding cache.Lock().
// It returns ok=false (without error) when any precondition fails so the caller
// can release the lock and fall back to FetchPackages.
func tryLinkPackagesFromParentCache(ctx context.Context, parentCheckout *jiri.Checkout, pkgs Packages, hasInternalPkgs bool) (Packages, bool, bool, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	if checkout.PrebuiltProvider != "" && checkout.PrebuiltProvider != jiri.DefaultPrebuiltProvider {
		return nil, false, false, nil
	}
	cache := NewPackageCache(checkout.PackageCacheDir())

	unlock, err := cache.Lock()
	if err != nil {
		return nil, false, false, err
	}
	defer unlock()

	if !cache.isFormatVersionCurrent() {
		return nil, false, false, nil
	}
	if _, err := os.Lstat(filepath.Join(checkout.Root, ".cipd")); err == nil {
		return nil, false, false, nil
	}
	parentAttrsBytes, err := os.ReadFile(filepath.Join(parentCheckout.RootMetaDir(), jiri.AttrsJSON))
	if err != nil {
		return nil, false, false, nil
	}
	var parentAttrsList []string
	if err := json.Unmarshal(parentAttrsBytes, &parentAttrsList); err != nil || parentAttrsList == nil {
		return nil, false, false, nil
	}
	parentAttrs := make(attributes, len(parentAttrsList))
	for _, attr := range parentAttrsList {
		if key := strings.TrimSpace(attr); key != "" {
			parentAttrs[key] = true
		}
	}
	if !maps.Equal(parentAttrs, newAttributes(checkout.FetchingAttrs)) {
		return nil, false, false, nil
	}

	parentInternalAccess := true
	if hasInternalPkgs {
		var ok bool
		parentInternalAccess, ok = readCachedInternalAccess(jiri.WithCheckout(ctx, parentCheckout))
		if !ok {
			return nil, false, false, nil
		}
	}

	groups := make(map[string][]Package)
	pkgsWAccess := make(Packages, len(pkgs))
	for _, pkgKey := range slices.SortedFunc(maps.Keys(pkgs), func(a, b PackageKey) int {
		return cmp.Or(cmp.Compare(a.path, b.path), cmp.Compare(a.name, b.name))
	}) {
		pkg := pkgs[pkgKey]
		if pkg.Internal && !parentInternalAccess {
			continue
		}
		if !pkg.ShouldMaterializeInSource() {
			pkgsWAccess[pkg.Key()] = pkg
			continue
		}
		relPath, err := pkg.ResolvePath()
		if err != nil {
			return nil, false, false, err
		}
		groups[relPath] = append(groups[relPath], pkg)
	}

	destinations := make([]WorkspaceDestination, 0, len(groups))

	for _, relPath := range slices.Sorted(maps.Keys(groups)) {
		wtDestDir := filepath.Join(checkout.Root, relPath)
		if fi, err := os.Lstat(wtDestDir); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return nil, false, false, nil
		}

		var applicable []expectedPkgInstance
		for _, pkg := range groups[relPath] {
			exp, ok, err := resolvePkgForCurrentPlatform(pkg)
			if err != nil {
				return nil, false, false, err
			}
			if !ok {
				pkgsWAccess[pkg.Key()] = pkg
				continue
			}
			applicable = append(applicable, exp)
		}
		if len(applicable) == 0 {
			continue
		}

		parentDestDir := filepath.Join(parentCheckout.Root, relPath)
		stampData, err := NewCacheStamp(parentDestDir).ReadData()
		if err != nil {
			return nil, false, false, nil
		}

		if stampData.Virtualized || len(stampData.Instances) == 0 || filepath.Clean(stampData.TargetPath) != filepath.Clean(relPath) {
			return nil, false, false, nil
		}
		for _, inst := range stampData.Instances {
			if !cache.InstanceExists(inst) {
				return nil, false, false, nil
			}
		}

		used := make([]bool, len(stampData.Instances))
		for _, ap := range applicable {
			matchedIdx := -1
			for idx, inst := range stampData.Instances {
				if used[idx] {
					continue
				}
				instName := strings.TrimRight(inst.Name, "/")
				nameMatch := instName == ap.concreteName || (len(ap.pkg.Instances) > 0 && instName == strings.TrimRight(ap.pkg.Name, "/"))
				if !nameMatch {
					continue
				}
				if ap.expectedID != "" {
					if inst.InstanceID != ap.expectedID {
						continue
					}
				} else if inst.Version != ap.expectedVersion {
					continue
				}
				matchedIdx = idx
				break
			}
			if matchedIdx < 0 {
				return nil, false, false, nil
			}
			used[matchedIdx] = true
			pkgsWAccess[ap.pkg.Key()] = ap.pkg
		}

		for _, u := range used {
			if !u {
				return nil, false, false, nil
			}
		}

		destinations = append(destinations, WorkspaceDestination{
			RelPath:   relPath,
			Instances: stampData.Instances,
		})
	}

	changed := false
	for _, wave := range PartitionDestinationsByAncestry(destinations) {
		for _, dest := range wave {
			if dest.IsUpToDate(checkout.Root, cache) {
				continue
			}
			changed = true
			if err := dest.Link(ctx, checkout.Root, cache); err != nil {
				return nil, false, false, fmt.Errorf("failed to link destination %s: %w", dest.RelPath, err)
			}
		}
	}

	return pkgsWAccess, changed, true, nil
}

func WorktreePrune(ctx context.Context) error {
	ctx, checkout, err := getMainCheckoutContext(ctx)
	if err != nil {
		return err
	}
	paths, err := WorktreeList(ctx)
	if err != nil {
		return err
	}
	for _, p := range paths {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			if err := deregisterWorktree(ctx, p); err != nil {
				log.Warningf(ctx, "Failed to deregister missing worktree %s: %v", p, err)
			}
		}
	}

	parentProjects, err := LocalProjects(ctx, FullScan)
	if err != nil {
		return err
	}
	manifestProjects, _, _, err := LoadManifestFile(ctx, checkout.JiriManifestFile(), parentProjects, nil)
	if err != nil {
		return err
	}

	var multiErr error
	for _, proj := range manifestProjects {
		if parentProj, ok := parentProjects[proj.Key()]; ok {
			git := gitutil.New(gitutil.RootDirOpt(parentProj.Path))
			if err := git.WorktreePrune(ctx); err != nil {
				multiErr = errors.Join(multiErr, fmt.Errorf("failed to prune worktrees in %s: %v", parentProj.Name, err))
			}
		}
	}
	localManifestProjects, err := getDefaultLocalManifestProjects(ctx)
	if err != nil {
		return errors.Join(multiErr, err)
	}
	if err := PackageGC(ctx, localManifestProjects); err != nil {
		log.Warningf(ctx, "Package garbage collection failed: %v", err)
	}
	return multiErr
}

// WorktreeRemove safely removes a Jiri worktree at the given path.
func WorktreeRemove(ctx context.Context, wtRoot string, force bool) error {
	checkout := jiri.CheckoutFromContext(ctx)
	if !filepath.IsAbs(wtRoot) {
		wtRoot = filepath.Clean(filepath.Join(checkout.Cwd, wtRoot))
	}
	var err error
	ctx, _, err = getMainCheckoutContext(ctx)
	if err != nil {
		return err
	}

	if _, err := os.Stat(wtRoot); os.IsNotExist(err) {
		list, errList := WorktreeList(ctx)
		if errList != nil {
			return errList
		}
		if !slices.Contains(list, wtRoot) {
			return fmt.Errorf("worktree %q not found", wtRoot)
		}
		// If the worktree directory was already deleted manually on disk,
		// run prune on parent repos to clean up orphaned git worktree metadata.
		return WorktreePrune(ctx)
	}

	wtCheckout, err := getWorkspaceContext(ctx, wtRoot)
	if err != nil {
		return err
	}

	wtProjects, err := LocalProjects(jiri.WithCheckout(ctx, wtCheckout), FullScan)
	if err != nil {
		return err
	}

	// Collect package paths (needed for safety checks and cleanup)
	var pkgPaths []string
	localManifestProjects, err := getDefaultLocalManifestProjects(jiri.WithCheckout(ctx, wtCheckout))
	if err == nil {
		_, _, pkgs, err := LoadManifestFile(jiri.WithCheckout(ctx, wtCheckout), filepath.Join(wtRoot, jiri.JiriManifestFile), wtProjects, localManifestProjects)
		if err == nil {
			for _, pkg := range pkgs {
				pkgPaths = append(pkgPaths, filepath.Join(wtRoot, pkg.Path))
			}
		}
	}

	// Sort the projects between root project and the rest of the projects.
	var rootProj *Project
	var otherProjects []Project
	for _, wtProj := range wtProjects {
		relPath, err := filepath.Rel(wtCheckout.Root, wtProj.Path)
		if err != nil {
			return err
		}
		if relPath == "." {
			rootProj = &wtProj
		} else {
			otherProjects = append(otherProjects, wtProj)
		}
	}

	// Safety checks
	if !force {
		err := func() error {
			jiri.TimerPush(ctx, "safety checks")
			defer jiri.TimerPop(ctx)
			allWtsToCheck := append([]Project{}, otherProjects...)
			if rootProj != nil {
				allWtsToCheck = append(allWtsToCheck, *rootProj)
			}
			return runProjectsParallel(ctx, allWtsToCheck, func(p Project) error {
				dirtyFiles, err := getDirtyFiles(ctx, p, wtProjects, pkgPaths)
				if err != nil {
					return err
				}
				if len(dirtyFiles) > 0 {
					return fmt.Errorf("worktree %s contains modified or untracked files:\n%s", p.Name, strings.Join(dirtyFiles, "\n"))
				}
				return nil
			})
		}()
		if err != nil {
			return err
		}
		// If we got here, all worktrees are clean (except for ignored submodules or Jiri metadata).
		// We can now force remove them to bypass Git's submodule safety checks.
		force = true
	}

	parentProjects, err := LocalProjects(ctx, FullScan)
	if err != nil {
		return err
	}

	if len(otherProjects) > 0 {
		jiri.TimerPush(ctx, "remove project worktrees")
		err := runProjectsParallelWithDepth(ctx, otherProjects, wtCheckout.Root, true /*reverse*/, func(p Project) error {
			return removeProjectWorktree(ctx, p, parentProjects, force)
		})
		jiri.TimerPop(ctx)
		if err != nil {
			return err
		}
	}

	// Remove root project worktree last.
	if rootProj != nil {
		cleanupJiriMetadata(ctx, wtCheckout.Root, pkgPaths)
		jiri.TimerPush(ctx, "remove root worktree")
		err := removeProjectWorktree(ctx, *rootProj, parentProjects, force)
		jiri.TimerPop(ctx)
		if err != nil {
			return err
		}
	}

	if err := os.RemoveAll(wtCheckout.Root); err != nil {
		return err
	}
	if err := deregisterWorktree(ctx, wtRoot); err != nil {
		return err
	}
	return nil
}

// removeProjectWorktree deregisters a project's git worktree from its parent repository.
// If the parent project no longer exists in the parent workspace (for example, if it was
// removed in a recent manifest update), git worktree deregistration is skipped with a warning
// since the parent repository no longer exists to perform cleanup.
func removeProjectWorktree(ctx context.Context, wtProj Project, parentProjects Projects, force bool) error {
	parentProj, ok := parentProjects[wtProj.Key()]
	if !ok {
		log.Warningf(ctx, "Parent project for %s not found in parent workspace. Skipping git worktree cleanup.", wtProj.Name)
		return nil
	}

	if isJJWorkspace(wtProj.Path) {
		return removeJJWorkspace(ctx, wtProj.Path, parentProj.Path, force)
	}

	parentProjGit := gitutil.New(gitutil.RootDirOpt(parentProj.Path))

	if err := parentProjGit.WorktreeRemove(ctx, wtProj.Path, gitutil.ForceOpt(force)); err != nil {
		// Don't delete the directory out from under git if it only failed
		// because the command was canceled.
		if force && ctx.Err() == nil {
			log.Warningf(ctx, "git worktree remove failed for %s (%v); proceeding with directory cleanup", wtProj.Name, err)
			if err := os.RemoveAll(wtProj.Path); err != nil && !os.IsNotExist(err) {
				log.Warningf(ctx, "failed to delete worktree directory %s: %v", wtProj.Name, err)
			}
			return nil
		}
		return fmt.Errorf("git worktree remove failed for %s: %v", wtProj.Name, err)
	}

	return nil
}

func WorktreeList(ctx context.Context) ([]string, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	regPath := getWorktreesRegistryPath(ctx)
	list, err := readRegistry(regPath)
	if err != nil {
		if os.IsNotExist(err) {
			// Fallback: if registry doesn't exist, we might have legacy worktrees in the worktrees dir.
			wtRootParent := checkout.WorktreesDir()
			dirEntries, errDir := os.ReadDir(wtRootParent)
			if errDir != nil {
				if os.IsNotExist(errDir) {
					return nil, nil
				}
				return nil, errDir
			}
			var legacyList []string
			for _, entry := range dirEntries {
				if entry.IsDir() {
					legacyList = append(legacyList, filepath.Join(wtRootParent, entry.Name()))
				}
			}
			sort.Strings(legacyList)
			return legacyList, nil
		}
		return nil, err
	}
	sort.Strings(list)
	return list, nil
}

// WorktreeInfo holds path and sync status of a worktree.
type WorktreeInfo struct {
	Path    string
	Synced  bool
	Missing bool
}

// WorktreeListWithStatus returns a list of Jiri worktrees with their sync status.
func WorktreeListWithStatus(ctx context.Context) ([]WorktreeInfo, error) {
	paths, err := WorktreeList(ctx)
	if err != nil {
		return nil, err
	}
	var list []WorktreeInfo
	for _, p := range paths {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			list = append(list, WorktreeInfo{
				Path:    p,
				Synced:  false,
				Missing: true,
			})
		} else {
			wtCheckout, err := getWorkspaceContext(ctx, p)
			if err != nil {
				return nil, err
			}
			list = append(list, WorktreeInfo{
				Path:    p,
				Synced:  wtCheckout.WorktreeSynced(),
				Missing: false,
			})
		}
	}
	return list, nil
}

// PackageGC removes obsolete prebuilts from the main checkout and all of its
// worktrees.
//
// localManifestProjects is used when loading the manifest of the checkout in
// ctx, so callers that just fetched packages (e.g. `jiri update
// -local-manifest-project=foo`) don't have GC delete packages that only exist
// in local manifest changes. All other workspaces use their default local
// manifest projects.
func PackageGC(ctx context.Context, localManifestProjects []string) error {
	checkout := jiri.CheckoutFromContext(ctx)
	mainRoot := checkout.Root
	if checkout.WorktreeParentRoot != "" {
		mainRoot = checkout.WorktreeParentRoot
	}
	worktrees, err := WorktreeList(ctx)
	if err != nil {
		return err
	}
	cleanObsoletePrebuiltsForWorkspace(ctx, mainRoot, localManifestProjects)
	for _, wt := range worktrees {
		cleanObsoletePrebuiltsForWorkspace(ctx, wt, localManifestProjects)
	}
	return nil
}

// cleanObsoletePrebuiltsForWorkspace loads the manifest for a given workspace root
// (the main checkout or an active worktree) and cleans up any obsolete prebuilt
// directories or legacy symlinks by delegating to garbageCollectObsoletePrebuilt.
//
// This is separate from garbageCollectObsoletePrebuilt because garbageCollectObsoletePrebuilt
// operates on an already-resolved package list (e.g. during FetchPackages in the active checkout),
// whereas cleanObsoletePrebuiltsForWorkspace resolves the workspace context and loads the manifest
// for an arbitrary workspace root before invoking garbage collection.
//
// currentLocalManifestProjects is only used if wsRoot is the current
// workspace; other workspaces use their default local manifest projects.
func cleanObsoletePrebuiltsForWorkspace(ctx context.Context, wsRoot string, currentLocalManifestProjects []string) {
	checkout := jiri.CheckoutFromContext(ctx)
	prebuiltDir := filepath.Join(wsRoot, "prebuilt")
	if _, err := os.Stat(prebuiltDir); err != nil {
		return
	}
	manifestFile := filepath.Join(wsRoot, jiri.JiriManifestFile)
	if _, err := os.Stat(manifestFile); err != nil {
		return
	}
	wsCheckout, err := getWorkspaceContext(ctx, wsRoot)
	if err != nil {
		return
	}
	if wsCheckout.Root == checkout.Root && checkout.WorktreeParentRoot == "" {
		wsCheckout.WorktreeParentRoot = ""
	}
	projects, err := LocalProjects(jiri.WithCheckout(ctx, wsCheckout), FastScan)
	if err != nil {
		return
	}
	localManifestProjects := currentLocalManifestProjects
	if wsCheckout.Root != checkout.Root {
		localManifestProjects, _ = getDefaultLocalManifestProjects(jiri.WithCheckout(ctx, wsCheckout))
	}
	manifestProjects, _, pkgs, err := LoadManifestFile(jiri.WithCheckout(ctx, wsCheckout), manifestFile, projects, localManifestProjects)
	if err != nil {
		return
	}
	_ = FilterOptionalProjectsPackages(jiri.WithCheckout(ctx, wsCheckout), wsCheckout.FetchingAttrs, manifestProjects, pkgs)
	if err := garbageCollectObsoletePrebuilt(jiri.WithCheckout(ctx, wsCheckout), pkgs); err != nil {
		log.Warningf(ctx, "Failed to clean obsolete prebuilts in %s: %v", wsRoot, err)
	}
}

func getDefaultLocalManifestProjects(ctx context.Context) ([]string, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	manifest, err := ManifestFromFile(ctx, checkout.JiriManifestFile())
	if err != nil {
		return nil, err
	}
	var localManifestProjects []string
	for _, imp := range manifest.Imports {
		localManifestProjects = append(localManifestProjects, imp.Name)
	}
	return localManifestProjects, nil
}

func getWorktreesRegistryPath(ctx context.Context) string {
	checkout := jiri.CheckoutFromContext(ctx)
	root := checkout.Root
	if checkout.WorktreeParentRoot != "" {
		root = checkout.WorktreeParentRoot
	}
	return filepath.Join(root, ".jiri_root", "worktrees_registry")
}

func registerWorktree(ctx context.Context, path string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	regPath := getWorktreesRegistryPath(ctx)

	wts, err := readRegistry(regPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	if slices.Contains(wts, path) {
		return nil // Already registered
	}

	wts = append(wts, path)
	return writeRegistry(regPath, wts)
}

func deregisterWorktree(ctx context.Context, path string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	regPath := getWorktreesRegistryPath(ctx)

	wts, err := readRegistry(regPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	var newWts []string
	for _, wt := range wts {
		if wt != path {
			newWts = append(newWts, wt)
		}
	}

	return writeRegistry(regPath, newWts)
}

func readRegistry(regPath string) ([]string, error) {
	data, err := os.ReadFile(regPath)
	if err != nil {
		return nil, err
	}
	var wts []string
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			wts = append(wts, line)
		}
	}
	return wts, nil
}

func writeRegistry(regPath string, wts []string) error {
	if err := os.MkdirAll(filepath.Dir(regPath), 0755); err != nil {
		return err
	}
	data := strings.Join(wts, "\n")
	if len(wts) > 0 {
		data += "\n"
	}
	return os.WriteFile(regPath, []byte(data), 0644)
}

func cleanupJiriMetadata(ctx context.Context, wtRoot string, pkgPaths []string) {
	// Remove package symlinks (old style worktrees) or hard-linked directories (new style).
	for _, pkgPath := range pkgPaths {
		if fi, err := os.Lstat(pkgPath); err == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				// Old style worktree used symlinks for packages.
				if err := os.Remove(pkgPath); err != nil {
					log.Warningf(ctx, "Failed to remove package symlink %s: %v", pkgPath, err)
				}
			} else if fi.IsDir() {
				// New style worktree uses hard-linked directories.
				// We identify them by checking for the `.jiri_cache_hash` file.
				hashFile := filepath.Join(pkgPath, ".jiri_cache_hash")
				if _, err := os.Stat(hashFile); err == nil {
					if err := os.RemoveAll(pkgPath); err != nil {
						log.Warningf(ctx, "Failed to remove package directory %s: %v", pkgPath, err)
					}
				}
			}
		}
	}

	// Remove .jiri_manifest
	manifestPath := filepath.Join(wtRoot, jiri.JiriManifestFile)
	if err := os.Remove(manifestPath); err != nil && !os.IsNotExist(err) {
		log.Warningf(ctx, "Failed to remove %s: %v", manifestPath, err)
	}

	// Remove .jiri_root
	jiriRootPath := filepath.Join(wtRoot, jiri.RootMetaDir)
	if err := os.RemoveAll(jiriRootPath); err != nil {
		log.Warningf(ctx, "Failed to remove %s: %v", jiriRootPath, err)
	}
}

func getDirtyFiles(ctx context.Context, wtProj Project, allProjects Projects, pkgPaths []string) ([]string, error) {
	wtGit := gitutil.New(gitutil.RootDirOpt(wtProj.Path))
	items, err := wtGit.Status(ctx)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}

	// Find nested projects
	var nestedProjRelPaths []string
	for _, p := range allProjects {
		if p.Key() == wtProj.Key() {
			continue
		}
		relPath, err := filepath.Rel(wtProj.Path, p.Path)
		if err == nil && !strings.HasPrefix(relPath, "..") && relPath != "." {
			nestedProjRelPaths = append(nestedProjRelPaths, filepath.Clean(relPath))
		}
	}

	var dirtyFiles []string
	for _, item := range items {
		// We need to check both Path and OldPath (if rename)
		pathsToCheck := []string{item.Path}
		if item.OldPath != "" {
			pathsToCheck = append(pathsToCheck, item.OldPath)
		}

		for _, path := range pathsToCheck {
			cleanedPath := filepath.Clean(path)

			if cleanedPath == jiri.JiriManifestFile || cleanedPath == jiri.RootMetaDir || strings.HasPrefix(cleanedPath, jiri.RootMetaDir+string(filepath.Separator)) {
				continue
			}

			// Filter out nested project paths
			isNestedProj := false
			for _, npPath := range nestedProjRelPaths {
				if cleanedPath == npPath || strings.HasPrefix(cleanedPath, npPath+string(filepath.Separator)) {
					isNestedProj = true
					break
				}
			}
			if isNestedProj {
				continue
			}

			// Filter out package paths
			isPkg := false
			for _, pkgPath := range pkgPaths {
				relPkgPath, err := filepath.Rel(wtProj.Path, pkgPath)
				if err == nil && filepath.Clean(relPkgPath) == cleanedPath {
					isPkg = true
					break
				}
			}
			if isPkg {
				continue
			}

			// Reconstruct status line for reporting
			statusStr := fmt.Sprintf("%c%c %s", item.X, item.Y, path)
			dirtyFiles = append(dirtyFiles, statusStr)
		}
	}

	return dirtyFiles, nil
}

// relocateSnapshotWorktreeProjects detects projects in wtSnapshotProjects whose
// paths changed in the parent workspace (for example, after a manifest update),
// renames their worktree directories, repairs bidirectional git/jj pointers,
// and updates their paths in wtSnapshotProjects in place.
//
// ctx carries the worktree's Checkout; parentCheckout carries the parent's.
func relocateSnapshotWorktreeProjects(ctx context.Context, parentCheckout *jiri.Checkout, parentLocalProjects, wtSnapshotProjects Projects) (bool, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	relocated := false

	for _, key := range sortedProjectKeys(wtSnapshotProjects) {
		prevProj := wtSnapshotProjects[key]
		parentProj, ok := parentLocalProjects[key]
		if !ok {
			// Project in snapshot is not in parent workspace (removed or filtered).
			continue
		}

		relPrevPath, err := filepath.Rel(checkout.Root, prevProj.Path)
		if err != nil {
			return relocated, fmt.Errorf("calculating relative path for previous project %s (%s) relative to %s: %w", prevProj.Name, prevProj.Path, checkout.Root, err)
		}
		relParentPath, err := filepath.Rel(parentCheckout.Root, parentProj.Path)
		if err != nil {
			return relocated, fmt.Errorf("calculating relative path for parent project %s (%s) relative to %s: %w", parentProj.Name, parentProj.Path, parentCheckout.Root, err)
		}
		if relPrevPath == relParentPath {
			continue
		}

		// Verify whether the project exists at the previous path in the worktree.
		if _, err := os.Stat(filepath.Join(prevProj.Path, ".git")); err != nil {
			if os.IsNotExist(err) {
				// Project does not exist at previous path (may have already been moved or not checked out).
				continue
			}
			return relocated, fmt.Errorf("checking worktree project path %s: %w", prevProj.Path, err)
		}

		// Edge case: the manifest may move a project into a subdirectory of its
		// old path (e.g. third_party/foo -> third_party/foo/foo) or up into its
		// parent, so the destination may exist and contain (or be inside) the
		// project. Validate and move like `jiri update` does in the parent: via a
		// swap directory, since a directory can't be renamed into itself.
		newWtProjPath := filepath.Join(checkout.Root, relParentPath)
		if err := checkMoveDestination(prevProj.Path, newWtProjPath); err != nil {
			return relocated, fmt.Errorf("cannot move worktree project %s from %s to %s: %w", prevProj.Name, prevProj.Path, newWtProjPath, err)
		}
		if err := renameDir(ctx, prevProj.Path, newWtProjPath); err != nil {
			return relocated, fmt.Errorf("renaming worktree project %s directory from %s to %s: %w", prevProj.Name, prevProj.Path, newWtProjPath, err)
		}

		// Repair bidirectional gitlinks between worktree and parent. Do this only
		// after the move succeeds, so a failed move leaves consistent links.
		if err := repairWorktreeGitLink(newWtProjPath, parentProj.Path); err != nil {
			return relocated, fmt.Errorf("repairing gitlink for project %s (%s -> %s): %w", prevProj.Name, prevProj.Path, newWtProjPath, err)
		}
		if isJJWorkspace(newWtProjPath) {
			if err := repairJJRepoPointer(newWtProjPath, parentProj.Path); err != nil {
				return relocated, fmt.Errorf("repairing jj repo pointer for project %s (%s -> %s): %w", prevProj.Name, prevProj.Path, newWtProjPath, err)
			}
		}

		oldWtProjPath := prevProj.Path
		prevProj.Path = newWtProjPath
		wtSnapshotProjects[key] = prevProj
		relocated = true
		log.Debugf(ctx, "Moved worktree project %s from %s to %s and repaired gitlink", prevProj.Name, oldWtProjPath, newWtProjPath)
	}
	return relocated, nil
}

// repairWorktreeGitLink updates the bidirectional gitlink pointers between a worktree
// project and its parent repository after a directory move.
//
// A git worktree contains a .git file with:
//
//	gitdir: <parent_proj_path>/.git/worktrees/<wt_name>
//
// And the parent contains a corresponding metadata file at:
//
//	<parent_proj_path>/.git/worktrees/<wt_name>/gitdir
//
// which contains:
//
//	<wt_proj_path>/.git
//
// Both files must be updated so Git commands in both the worktree and parent can
// locate each other. Call this after moving the worktree project to wtProjPath.
func repairWorktreeGitLink(wtProjPath, parentProjPath string) error {
	dotGitPath := filepath.Join(wtProjPath, ".git")
	contentBytes, err := os.ReadFile(dotGitPath)
	if err != nil {
		return fmt.Errorf("reading worktree .git file %s: %w", dotGitPath, err)
	}

	content := strings.TrimSpace(string(contentBytes))
	if !strings.HasPrefix(content, "gitdir: ") {
		return fmt.Errorf("invalid gitlink format in %s", dotGitPath)
	}
	gitdir := strings.TrimSpace(strings.TrimPrefix(content, "gitdir: "))
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Clean(filepath.Join(wtProjPath, gitdir))
	}

	// Extract the worktree name from the existing gitdir path (.../.git/worktrees/<wt_name>).
	parts := strings.Split(gitdir, string(filepath.Separator))
	wtName := ""
	for i, part := range slices.Backward(parts) {
		if part == "worktrees" && i < len(parts)-1 {
			wtName = parts[i+1]
			break
		}
	}
	if wtName == "" {
		return fmt.Errorf("could not find worktree name in gitdir %q", gitdir)
	}

	// Update the worktree's .git file to point to the parent's new gitdir location.
	newGitDir := filepath.Join(parentProjPath, ".git", "worktrees", wtName)
	newContent := fmt.Sprintf("gitdir: %s\n", newGitDir)
	if err := os.WriteFile(dotGitPath, []byte(newContent), 0o644); err != nil {
		return fmt.Errorf("writing worktree .git file %s: %w", dotGitPath, err)
	}

	// Update the parent's gitdir file to point to the worktree's new .git location.
	parentGitDirFile := filepath.Join(newGitDir, "gitdir")
	newWtGitDir := filepath.Join(wtProjPath, ".git")
	if err := os.WriteFile(parentGitDirFile, []byte(newWtGitDir+"\n"), 0o644); err != nil {
		return fmt.Errorf("writing parent gitdir file %s: %w", parentGitDirFile, err)
	}

	return nil
}
