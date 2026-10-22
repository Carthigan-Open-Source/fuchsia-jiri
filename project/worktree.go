// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.fuchsia.dev/jiri"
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

	cfg := &jiri.Config{}
	if _, err := os.Stat(parentConfigPath); err == nil {
		cfg, err = jiri.ConfigFromFile(parentConfigPath)
		if err != nil {
			return err
		}
	}
	// Write parent_root to config.
	cfg.WorktreeParentRoot = checkout.Root
	if parentID, err := jiri.GetParentUpdateID(checkout.Root); err == nil {
		cfg.WorktreeCurrentUpdateID = parentID
	}
	if err := cfg.Write(wtConfigPath); err != nil {
		return err
	}

	// Symlink or copy .jiri_manifest from parent.
	parentManifest := filepath.Join(checkout.Root, jiri.JiriManifestFile)
	wtManifest := filepath.Join(wtRoot, jiri.JiriManifestFile)
	if fi, err := os.Lstat(parentManifest); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(parentManifest)
			if err != nil {
				return err
			}
			if err := os.Symlink(target, wtManifest); err != nil {
				return err
			}
		} else {
			content, err := os.ReadFile(parentManifest)
			if err != nil {
				return err
			}
			if err := os.WriteFile(wtManifest, content, fi.Mode().Perm()); err != nil {
				return err
			}
		}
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
	if _, err := os.Stat(cfgPath); err == nil {
		cfg, err := jiri.ConfigFromFile(cfgPath)
		if err != nil {
			return nil, err
		}
		wsCheckout.WorktreeParentRoot = cfg.WorktreeParentRoot
		wsCheckout.WorktreeCurrentUpdateID = cfg.WorktreeCurrentUpdateID
		if wsCheckout.WorktreeParentRoot != "" {
			parentCfgPath := filepath.Join(wsCheckout.WorktreeParentRoot, jiri.RootMetaDir, jiri.ConfigFile)
			if parentCfg, pErr := jiri.ConfigFromFile(parentCfgPath); pErr == nil && parentCfg != nil {
				if parentCfg.PrebuiltProvider != "" {
					cfg.PrebuiltProvider = parentCfg.PrebuiltProvider
				}
				if parentCfg.PrebuiltTTLRefresh != "" {
					cfg.PrebuiltTTLRefresh = parentCfg.PrebuiltTTLRefresh
				}
				if parentCfg.RBEInstance != "" {
					cfg.RBEInstance = parentCfg.RBEInstance
				}
				if parentCfg.RBEService != "" {
					cfg.RBEService = parentCfg.RBEService
				}
				if parentCfg.ABFSCacheDir != "" {
					cfg.ABFSCacheDir = parentCfg.ABFSCacheDir
				}
			}
		}
		wsCheckout.PrebuiltProvider = cfg.PrebuiltProvider
		if wsCheckout.PrebuiltProvider == "" {
			wsCheckout.PrebuiltProvider = jiri.DefaultPrebuiltProvider
		}
		wsCheckout.PrebuiltTTLRefresh = jiri.DefaultPrebuiltTTLRefresh
		if cfg.PrebuiltTTLRefresh != "" {
			ttl, err := time.ParseDuration(cfg.PrebuiltTTLRefresh)
			if err != nil || ttl <= 0 {
				return nil, fmt.Errorf("'config>prebuilt_ttl_refresh' should be a positive duration: %v", err)
			}
			wsCheckout.PrebuiltTTLRefresh = ttl
		}
		wsCheckout.RBEInstance = cfg.RBEInstance
		wsCheckout.RBEService = cfg.RBEService
		wsCheckout.ABFSCacheDir = cfg.ABFSCacheDir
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

	parentCheckoutPtr, err := getWorkspaceContext(ctx, checkout.WorktreeParentRoot)
	if err != nil {
		return err
	}
	parentCheckout := *parentCheckoutPtr
	parentCheckout.WorktreeParentRoot = ""
	checkout.PrebuiltProvider = parentCheckout.PrebuiltProvider
	checkout.PrebuiltTTLRefresh = parentCheckout.PrebuiltTTLRefresh
	checkout.RBEInstance = parentCheckout.RBEInstance
	checkout.RBEService = parentCheckout.RBEService
	checkout.ABFSCacheDir = parentCheckout.ABFSCacheDir

	parentLocalProjects, err := LocalProjects(jiri.WithCheckout(ctx, &parentCheckout), FullScan)
	if err != nil {
		return err
	}

	// If project paths changed in the parent repository (e.g. via manifest updates),
	// repair broken gitlinks and rename directories in the worktree before scanning.
	if err := relocateMovedWorktreeProjects(ctx, &parentCheckout, parentLocalProjects); err != nil {
		return err
	}

	worktreeProjects, err := LocalProjects(ctx, FullScan)
	if err != nil {
		return err
	}

	// Convert worktree projects that are git worktrees while the main checkout
	// uses jj, or vice versa (or fail, unless convertMismatched is set). Any jj
	// workspace created by the conversion is named after the worktree directory,
	// matching the name WorktreeAdd gives new workspaces.
	if err := convertMismatchedWorktreeProjects(ctx, worktreeProjects, parentLocalProjects, convertMismatched, filepath.Base(checkout.Root)); err != nil {
		return err
	}

	parentManifestFile := filepath.Join(checkout.WorktreeParentRoot, jiri.JiriManifestFile)
	localManifestProjects, err := getDefaultLocalManifestProjects(ctx)
	if err != nil {
		return err
	}
	parentProjects, hooks, pkgs, err := LoadManifestFile(ctx, parentManifestFile, parentLocalProjects, localManifestProjects)
	if err != nil {
		return err
	}
	if err := FilterOptionalProjectsPackages(ctx, checkout.FetchingAttrs, parentProjects, pkgs); err != nil {
		return err
	}

	MatchLocalWithRemote(worktreeProjects, parentProjects)

	var targetRevisions map[ProjectKey]string

	parentLatestSnapshot := filepath.Join(checkout.WorktreeParentRoot, jiri.RootMetaDir, "update_history", "latest")
	latestSnapshotExists, err := isFile(parentLatestSnapshot)
	if err != nil {
		return err
	}

	if latestSnapshotExists {
		snapshotProjects, _, _, err := LoadSnapshotFile(ctx, parentLatestSnapshot)
		if err != nil {
			return err
		}
		targetRevisions = make(map[ProjectKey]string)
		for key, p := range snapshotProjects {
			targetRevisions[key] = p.Revision
		}
	} else {
		targetRevisions = make(map[ProjectKey]string)
		for key, p := range parentLocalProjects {
			targetRevisions[key] = p.Revision
		}
	}

	for key, pp := range parentProjects {
		if rev, ok := targetRevisions[key]; ok {
			pp.Revision = rev
			parentProjects[key] = pp
		}
	}

	// Checkout projects in parallel.
	if err := checkoutProjects(ctx, worktreeProjects, parentProjects); err != nil {
		return err
	}

	// Reload local projects after checkout to ensure correct revisions in memory.
	worktreeProjects, err = LocalProjects(ctx, FullScan)
	if err != nil {
		return err
	}
	MatchLocalWithRemote(worktreeProjects, parentProjects)

	params := UpdateUniverseParams{
		RunHooks:             true,
		FetchPackages:        true,
		RunHookTimeout:       DefaultHookTimeout,
		FetchPackagesTimeout: DefaultPackageTimeout,
		SkipStatus:           true,
	}

	cfgPath := filepath.Join(checkout.Root, jiri.RootMetaDir, jiri.ConfigFile)
	parentCfgPath := filepath.Join(checkout.WorktreeParentRoot, jiri.RootMetaDir, jiri.ConfigFile)
	if cfg, err := jiri.ConfigFromFile(cfgPath); err == nil {
		if parentCfg, pErr := jiri.ConfigFromFile(parentCfgPath); pErr == nil {
			cfg.PrebuiltProvider = parentCfg.PrebuiltProvider
			cfg.PrebuiltTTLRefresh = parentCfg.PrebuiltTTLRefresh
			cfg.RBEInstance = parentCfg.RBEInstance
			cfg.RBEService = parentCfg.RBEService
			cfg.ABFSCacheDir = parentCfg.ABFSCacheDir
		}
		_ = cfg.Write(cfgPath)
	}

	if err := updateProjects(ctx, worktreeProjects, parentProjects, hooks, pkgs, false /*snapshot*/, params); err != nil {
		return err
	}

	cfg, err := jiri.ConfigFromFile(cfgPath)
	if err == nil {
		if parentCfg, pErr := jiri.ConfigFromFile(parentCfgPath); pErr == nil {
			cfg.PrebuiltProvider = parentCfg.PrebuiltProvider
			cfg.PrebuiltTTLRefresh = parentCfg.PrebuiltTTLRefresh
			cfg.RBEInstance = parentCfg.RBEInstance
			cfg.RBEService = parentCfg.RBEService
			cfg.ABFSCacheDir = parentCfg.ABFSCacheDir
		}
		if parentID, err := jiri.GetParentUpdateID(checkout.WorktreeParentRoot); err == nil {
			cfg.WorktreeCurrentUpdateID = parentID
		}
		if err := cfg.Write(cfgPath); err != nil {
			log.Warningf(ctx, "Failed to write config: %v", err)
		} else {
			checkout.WorktreeCurrentUpdateID = cfg.WorktreeCurrentUpdateID
		}
	}
	return nil
}

func checkoutProjects(ctx context.Context, worktreeProjects, parentProjects Projects) error {
	var projs []Project
	for key, wtProj := range worktreeProjects {
		if _, ok := parentProjects[key]; ok {
			projs = append(projs, wtProj)
		}
	}

	return runProjectsParallel(ctx, projs, func(wp Project) error {
		parentProj := parentProjects[wp.Key()]
		scm := gitutil.New(gitutil.RootDirOpt(wp.Path))
		currentRev, err := scm.CurrentRevision(ctx)
		if err != nil {
			return err
		}

		targetRev := parentProj.Revision
		if targetRev == "" || targetRev == "HEAD" {
			targetRev = "refs/remotes/origin/main"
		}

		resolvedTargetRev, err := scm.CurrentRevisionForRef(ctx, targetRev)
		if err != nil {
			if err := scm.Fetch(ctx, "origin"); err != nil {
				return fmt.Errorf("failed to fetch for %s: %v", wp.Name, err)
			}
			resolvedTargetRev, err = scm.CurrentRevisionForRef(ctx, targetRev)
			if err != nil {
				return fmt.Errorf("failed to resolve %s after fetch for %s: %v", targetRev, wp.Name, err)
			}
		}

		if currentRev == resolvedTargetRev {
			return nil
		}

		if isJJWorkspace(wp.Path) {
			if err := checkoutJJWorkspace(ctx, wp.Path, resolvedTargetRev); err != nil {
				return fmt.Errorf("failed to check out %s to %s: %v", wp.Name, resolvedTargetRev, err)
			}
			return nil
		}
		if err := scm.Checkout(ctx, resolvedTargetRev, gitutil.DetachOpt(true)); err != nil {
			return fmt.Errorf("failed to checkout %s to %s: %v", wp.Name, resolvedTargetRev, err)
		}
		return nil
	})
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
	if err := PackageGC(ctx); err != nil {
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

func PackageGC(ctx context.Context) error {
	checkout := jiri.CheckoutFromContext(ctx)
	mainRoot := checkout.Root
	if checkout.WorktreeParentRoot != "" {
		mainRoot = checkout.WorktreeParentRoot
	}
	worktrees, err := WorktreeList(ctx)
	if err != nil {
		return err
	}
	cleanObsoletePrebuiltsForWorkspace(ctx, mainRoot)
	for _, wt := range worktrees {
		cleanObsoletePrebuiltsForWorkspace(ctx, wt)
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
func cleanObsoletePrebuiltsForWorkspace(ctx context.Context, wsRoot string) {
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
	localManifestProjects, _ := getDefaultLocalManifestProjects(jiri.WithCheckout(ctx, wsCheckout))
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

// relocateMovedWorktreeProjects detects projects whose paths changed in the parent
// workspace (for example, after a manifest update) and prepares them before local
// project scanning.
//
// In a Jiri worktree, each project has a .git file pointing to the parent repository's
// .git/worktrees/<wt_name> directory. If the parent repository moves a project directory,
// that gitdir pointer becomes broken. As a result, git operations in the worktree fail
// and LocalProjects() will skip or misidentify the project.
//
// This function compares the worktree's latest snapshot against the parent's current
// local projects, repairs the bidirectional gitlinks, and renames the worktree directory
// to match the parent's new layout.
//
// ctx carries the worktree's Checkout. The parent's is passed separately
// because this function needs both.
func relocateMovedWorktreeProjects(ctx context.Context, parentCheckout *jiri.Checkout, parentLocalProjects Projects) error {
	checkout := jiri.CheckoutFromContext(ctx)
	wtLatestSnapshot := checkout.UpdateHistoryLatestLink()
	ok, err := isFile(wtLatestSnapshot)
	if err != nil {
		return fmt.Errorf("checking worktree snapshot %s: %w", wtLatestSnapshot, err)
	}
	if !ok {
		return nil
	}

	wtSnapshotProjects, _, _, err := LoadSnapshotFile(ctx, wtLatestSnapshot)
	if err != nil {
		return fmt.Errorf("loading worktree snapshot %s: %w", wtLatestSnapshot, err)
	}

	for key, prevProj := range wtSnapshotProjects {
		parentProj, ok := parentLocalProjects[key]
		if !ok {
			// Project in snapshot is not in parent workspace (removed or filtered).
			continue
		}

		relPrevPath, err := filepath.Rel(checkout.Root, prevProj.Path)
		if err != nil {
			return fmt.Errorf("calculating relative path for previous project %s (%s) relative to %s: %w", prevProj.Name, prevProj.Path, checkout.Root, err)
		}
		relParentPath, err := filepath.Rel(parentCheckout.Root, parentProj.Path)
		if err != nil {
			return fmt.Errorf("calculating relative path for parent project %s (%s) relative to %s: %w", parentProj.Name, parentProj.Path, parentCheckout.Root, err)
		}
		if relPrevPath == relParentPath {
			continue
		}

		// Verify whether the project exists at the previous path in the worktree.
		if _, err := os.Stat(prevProj.Path); err != nil {
			if os.IsNotExist(err) {
				// Project does not exist at previous path (may have already been moved or not checked out).
				continue
			}
			return fmt.Errorf("checking worktree project path %s: %w", prevProj.Path, err)
		}

		// Edge case: the manifest may move a project into a subdirectory of its
		// old path (e.g. third_party/foo -> third_party/foo/foo) or up into its
		// parent, so the destination may exist and contain (or be inside) the
		// project. Validate and move like `jiri update` does in the parent: via a
		// swap directory, since a directory can't be renamed into itself.
		newWtProjPath := filepath.Join(checkout.Root, relParentPath)
		if err := checkMoveDestination(prevProj.Path, newWtProjPath); err != nil {
			return fmt.Errorf("cannot move worktree project %s from %s to %s: %w", prevProj.Name, prevProj.Path, newWtProjPath, err)
		}
		if err := renameDir(ctx, prevProj.Path, newWtProjPath); err != nil {
			return fmt.Errorf("renaming worktree project %s directory from %s to %s: %w", prevProj.Name, prevProj.Path, newWtProjPath, err)
		}

		// Repair bidirectional gitlinks between worktree and parent. Do this only
		// after the move succeeds, so a failed move leaves consistent links.
		if err := repairWorktreeGitLink(newWtProjPath, parentProj.Path); err != nil {
			return fmt.Errorf("repairing gitlink for project %s (%s -> %s): %w", prevProj.Name, prevProj.Path, newWtProjPath, err)
		}
		if isJJWorkspace(newWtProjPath) {
			if err := repairJJRepoPointer(newWtProjPath, parentProj.Path); err != nil {
				return fmt.Errorf("repairing jj repo pointer for project %s (%s -> %s): %w", prevProj.Name, prevProj.Path, newWtProjPath, err)
			}
		}

		log.Debugf(ctx, "Moved worktree project %s from %s to %s and repaired gitlink", prevProj.Name, prevProj.Path, newWtProjPath)
	}
	return nil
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
