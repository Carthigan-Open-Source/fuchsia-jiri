// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cipd"
	"go.fuchsia.dev/jiri/log"
)

// WorktreePackageIndex represents the aggregated package requirements across the
// main checkout and all active worktrees.
//
// In multi-worktree checkouts, each worktree may be on a different branch or commit,
// requiring different packages or versions. To prevent cross-worktree pruning races
// and enable efficient shared caching, WorktreePackageIndex discovers all active
// worktrees and computes:
//   - The union of all PackageCacheInstance objects across all workspaces.
//   - The list of WorkspaceDestination objects partitioned by workspace root.
type WorktreePackageIndex struct {
	// Instances contains the unique union of all package instances across all worktrees.
	Instances []PackageCacheInstance
	// DestinationsByWorkspace maps each workspace root directory to its list of WorkspaceDestinations.
	DestinationsByWorkspace map[string][]WorkspaceDestination
}

// LoadWorktreePackageIndex inspects the main repository and all active worktrees,
// resolving packages from local manifests and unpinned versions. Workspaces
// whose manifests can't be loaded or whose package ACLs can't be checked are
// skipped with a warning; failing to resolve a workspace's packages is an
// error.
func LoadWorktreePackageIndex(ctx context.Context, activePkgs Packages) (*WorktreePackageIndex, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	destinations := make(map[string][]WorkspaceDestination)

	mainRoot := checkout.Root
	if checkout.WorktreeParentRoot != "" {
		mainRoot = checkout.WorktreeParentRoot
	}

	worktrees, err := WorktreeList(ctx)
	if err != nil {
		return nil, err
	}

	roots := []string{mainRoot}
	roots = append(roots, worktrees...)
	found := false
	for _, r := range roots {
		if r == checkout.Root {
			found = true
		}
	}
	if !found {
		roots = append(roots, checkout.Root)
	}

	workspaces, loadErrs := loadWorkspacePackages(ctx, roots, activePkgs)
	instanceMap := make(map[string]PackageCacheInstance)

	var (
		cache             *PackageCache
		cachedIDs         map[string]bool
		installedPkgNames map[string]bool
	)
	if checkout != nil && checkout.PackageCacheDir() != "" {
		cache = NewPackageCache(checkout.PackageCacheDir())
		if entries, err := os.ReadDir(filepath.Join(cache.Root(), "instances")); err == nil && len(entries) > 0 {
			cachedIDs = make(map[string]bool, len(entries))
			for _, e := range entries {
				if e.IsDir() {
					cachedIDs[e.Name()] = true
				}
			}
		}
	}

	// Report load failures, filter ACLs and collect destinations serially,
	// in roots order, so that warnings are logged in a deterministic order,
	// each package's ACL is checked at most once (see jiri.CIPDReadAccess),
	// the first error by root order is returned, and instanceMap is merged
	// deterministically.
	for i, rt := range roots {
		if err := loadErrs[i]; err != nil {
			log.Warningf(ctx, "%v", err)
			continue
		}
		ws := workspaces[i]
		if ws == nil {
			continue
		}

		var pkgsToUse Packages
		if ws.active {
			pkgsToUse = ws.pkgs
		} else {
			pkgsToUse, _, err = ws.pkgs.FilterACL(ctx)
			if err != nil {
				log.Warningf(ctx, "Failed to filter package ACLs for worktree %s: %v", rt, err)
				continue
			}
		}

		materializedPkgs := pkgsToUse.MaterializedInSource()
		wsDests, err := collectWorkspaceDestinations(jiri.WithCheckout(ctx, ws.checkout), materializedPkgs)
		if err != nil {
			return nil, err
		}
		destinations[rt] = wsDests

		for _, wd := range wsDests {
			for _, inst := range wd.Instances {
				instanceMap[inst.InstanceID] = inst
			}
		}

		// Retain any already-cached instances for build-only (materialize-in-source="false")
		// packages so jiri update does not prune instances that were previously fetched
		// on demand via jiri fetch-package while their version remains current.
		if len(cachedIDs) > 0 {
			unmaterializedPkgs := make(Packages)
			for k, pkg := range pkgsToUse {
				if pkg.ShouldMaterializeInSource() {
					continue
				}
				if len(pkg.Instances) > 0 {
					for _, inst := range pkg.Instances {
						if cachedIDs[inst.ID] {
							unmaterializedPkgs[k] = pkg
							break
						}
					}
				} else if cipd.IsInstanceID(pkg.Version) {
					if cachedIDs[pkg.Version] {
						unmaterializedPkgs[k] = pkg
					}
				} else {
					if installedPkgNames == nil {
						installed := cache.InstalledInstances()
						installedPkgNames = make(map[string]bool, len(installed))
						for _, inst := range installed {
							installedPkgNames[inst.Name] = true
						}
					}
					if len(installedPkgNames) == 0 {
						continue
					}
					expandedNames, err := cipd.ResolvePlatforms(pkg.Name, []cipd.Platform{cipd.CurrentPlatform})
					if err != nil {
						return nil, err
					}
					for _, name := range expandedNames {
						if installedPkgNames[name] {
							unmaterializedPkgs[k] = pkg
							break
						}
					}
				}
			}
			if len(unmaterializedPkgs) > 0 {
				unmaterializedDests, err := collectWorkspaceDestinations(jiri.WithCheckout(ctx, ws.checkout), unmaterializedPkgs)
				if err != nil {
					return nil, err
				}
				for _, wd := range unmaterializedDests {
					for _, inst := range wd.Instances {
						if cachedIDs[inst.InstanceID] {
							instanceMap[inst.InstanceID] = inst
						}
					}
				}
			}
		}
	}

	instances := make([]PackageCacheInstance, 0, len(instanceMap))
	for _, inst := range instanceMap {
		instances = append(instances, inst)
	}
	slices.SortFunc(instances, func(a, b PackageCacheInstance) int {
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.InstanceID, b.InstanceID)
	})

	return &WorktreePackageIndex{
		Instances:               instances,
		DestinationsByWorkspace: destinations,
	}, nil
}

// maxConcurrentWorkspaceLoads bounds how many workspaces loadWorkspacePackages
// loads at once (if Jobs is lower, Jobs bounds it instead). Each load scans
// local projects with up to Jobs concurrent git commands, so without this
// bound syncing with many worktrees could run up to Jobs*Jobs git processes
// at once.
const maxConcurrentWorkspaceLoads = 16

// workspacePackages holds the packages declared by a workspace's manifest.
type workspacePackages struct {
	checkout *jiri.Checkout
	pkgs     Packages
	// active is set for the checkout that the command runs in, whose
	// packages were already loaded and filtered by the caller.
	active bool
}

// loadWorkspacePackages loads the packages declared by each workspace in
// roots, except for the active checkout, whose packages the caller already
// loaded and filtered as activePkgs. Workspaces are loaded concurrently, since
// scanning local projects and loading manifests dominate the time to build a
// WorktreePackageIndex in checkouts with many worktrees. The results are
// indexed like roots; see loadWorkspacePackagesAt.
func loadWorkspacePackages(ctx context.Context, roots []string, activePkgs Packages) ([]*workspacePackages, []error) {
	checkout := jiri.CheckoutFromContext(ctx)
	jiri.TimerPush(ctx, "load worktree manifests")
	defer jiri.TimerPop(ctx)
	ctx = jiri.WithoutTimer(ctx)

	workspaces := make([]*workspacePackages, len(roots))
	errs := make([]error, len(roots))
	limit := make(chan struct{}, min(checkout.Jobs, maxConcurrentWorkspaceLoads))
	var wg sync.WaitGroup
	for i, rt := range roots {
		if rt == checkout.Root {
			if len(activePkgs) > 0 {
				workspaces[i] = &workspacePackages{checkout: checkout, pkgs: activePkgs, active: true}
			}
			continue
		}
		wg.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()
			workspaces[i], errs[i] = loadWorkspacePackagesAt(ctx, rt)
		})
	}
	wg.Wait()
	return workspaces, errs
}

// loadWorkspacePackagesAt loads the packages declared by the workspace at
// root, with optional packages filtered by the workspace's fetching
// attributes. It returns nil packages if the workspace declares none, and an
// error describing the failure, to be logged as a warning, if the workspace
// can't be loaded.
func loadWorkspacePackagesAt(ctx context.Context, root string) (*workspacePackages, error) {
	wsCheckout, err := getWorkspaceContext(ctx, root)
	if err != nil {
		return nil, fmt.Errorf("Failed to get workspace context for worktree %s: %w", root, err)
	}
	ctx = jiri.WithCheckout(ctx, wsCheckout)

	manifestFile := filepath.Join(root, jiri.JiriManifestFile)
	if _, err := os.Stat(manifestFile); err != nil {
		return nil, fmt.Errorf("Failed to access manifest file %s for worktree %s: %w", manifestFile, root, err)
	}

	projects, err := LocalProjects(ctx, FastScan)
	if err != nil {
		return nil, fmt.Errorf("Failed to scan local projects for worktree %s: %w", root, err)
	}
	localManifestProjects, _ := getDefaultLocalManifestProjects(ctx)
	manifestProjects, _, pkgs, err := LoadManifestFile(ctx, manifestFile, projects, localManifestProjects)
	if err != nil {
		return nil, fmt.Errorf("Failed to load manifest %s for worktree %s: %w", manifestFile, root, err)
	}
	if len(pkgs) == 0 {
		return nil, nil
	}
	_ = FilterOptionalProjectsPackages(ctx, wsCheckout.FetchingAttrs, manifestProjects, pkgs)
	return &workspacePackages{checkout: wsCheckout, pkgs: pkgs}, nil
}

// EnsureFile constructs the master CIPDEnsureFile containing all instances across all worktrees.
func (idx *WorktreePackageIndex) EnsureFile() *CIPDEnsureFile {
	file := NewCIPDEnsureFile()
	for _, inst := range idx.Instances {
		file.AddInstance(inst)
	}
	return file
}

// DestinationsFor returns the slice of workspace destinations for the given workspace root.
func (idx *WorktreePackageIndex) DestinationsFor(wsRoot string) []WorkspaceDestination {
	return idx.DestinationsByWorkspace[wsRoot]
}

// collectWorkspaceDestinations groups a workspace's packages by their relative destination
// path and converts them into WorkspaceDestination objects. If any package version is
// unpinned (floating tag or ref without a resolved instance ID), it resolves the concrete
// instance ID via CIPD before constructing the destination.
func collectWorkspaceDestinations(ctx context.Context, pkgs Packages) ([]WorkspaceDestination, error) {
	unpinnedPkgs := make(Packages)
	for _, pkg := range pkgs {
		if len(pkg.Instances) == 0 && !cipd.IsInstanceID(pkg.Version) {
			unpinnedPkgs[pkg.Key()] = pkg
		}
	}

	resolvedUnpinned := make(map[string][]PackageCacheInstance)
	if len(unpinnedPkgs) > 0 {
		ensureFilePath, err := generateEnsureFile(ctx, unpinnedPkgs, false, "")
		if err != nil {
			return nil, err
		}
		resolved, err := cipd.ResolveEnsureFile(ctx, ensureFilePath)
		os.Remove(ensureFilePath)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve unpinned packages: %w", err)
		}
		for _, resInst := range resolved {
			resolvedUnpinned[resInst.PackageName] = append(resolvedUnpinned[resInst.PackageName], PackageCacheInstance{
				Name:       resInst.PackageName,
				Version:    resInst.VersionTag,
				InstanceID: resInst.InstanceID,
			})
		}
	}

	groups := make(map[string][]Package)
	for _, pkg := range pkgs {
		resolvedPath, err := pkg.ResolvePath()
		if err != nil {
			return nil, err
		}
		groups[resolvedPath] = append(groups[resolvedPath], pkg)
	}

	destinations := make([]WorkspaceDestination, 0, len(groups))
	// Sort destination paths deterministically. Map iteration in Go is non-deterministic;
	// lexicographical sorting guarantees that parent destination directories are always
	// evaluated and linked before any nested child destinations (e.g. "foo" before "foo/bar"),
	// preventing operations on parent directories from invalidating or clobbering children.
	paths := make([]string, 0, len(groups))
	for relPath := range groups {
		paths = append(paths, relPath)
	}
	slices.Sort(paths)

	for _, relPath := range paths {
		groupPkgs := groups[relPath]
		slices.SortFunc(groupPkgs, func(a, b Package) int {
			return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Version, b.Version))
		})
		var cacheInstances []PackageCacheInstance
		for _, pkg := range groupPkgs {
			if len(pkg.Instances) > 0 {
				// Case 1: Package has resolved instances recorded in jiri.lock (e.g. pinned by
				// jiri edit / lockfile). Find the instance that matches the host platform.
				candPath, err := cipd.ResolvePlatforms(pkg.Name, []cipd.Platform{cipd.CurrentPlatform})
				if err != nil {
					return nil, err
				}
				if len(candPath) > 0 {
					matched := false
					for _, inst := range pkg.Instances {
						if inst.Name == candPath[0] {
							cacheInstances = append(cacheInstances, PackageCacheInstance{
								Name:       inst.Name,
								Version:    pkg.Version,
								InstanceID: inst.ID,
							})
							matched = true
							break
						}
					}
					if !matched {
						cacheInstances = append(cacheInstances, PackageCacheInstance{
							Name:       pkg.Name,
							Version:    pkg.Version,
							InstanceID: pkg.Instances[0].ID,
						})
					}
				} else {
					cacheInstances = append(cacheInstances, PackageCacheInstance{
						Name:       pkg.Name,
						Version:    pkg.Version,
						InstanceID: pkg.Instances[0].ID,
					})
				}
			} else if cipd.IsInstanceID(pkg.Version) {
				// Case 2: Package manifest specifies a raw CIPD instance ID directly in its Version
				// attribute (len(pkg.Instances) == 0 because it was not tracked in jiri.lock).
				// We bypass 'cipd ensure-file-resolve' (which would omit already-resolved instance IDs)
				// and populate the cache instance directly with Version as InstanceID.
				expandedNames, err := cipd.ResolvePlatforms(pkg.Name, []cipd.Platform{cipd.CurrentPlatform})
				if err != nil {
					return nil, err
				}
				for _, expName := range expandedNames {
					cacheInstances = append(cacheInstances, PackageCacheInstance{
						Name:       expName,
						Version:    pkg.Version,
						InstanceID: pkg.Version,
					})
				}
			} else {
				// Case 3: Package version is a floating tag or ref that was not in jiri.lock.
				// Look up the instance ID resolved earlier via 'cipd ensure-file-resolve'.
				expandedNames, err := cipd.ResolvePlatforms(pkg.Name, []cipd.Platform{cipd.CurrentPlatform})
				if err != nil {
					return nil, err
				}
				found := false
				for _, expName := range expandedNames {
					if insts, ok := resolvedUnpinned[expName]; ok {
						cacheInstances = append(cacheInstances, insts...)
						found = true
					}
				}
				if !found {
					if insts, ok := resolvedUnpinned[pkg.Name]; ok {
						cacheInstances = append(cacheInstances, insts...)
					}
				}
			}
		}

		if len(cacheInstances) == 0 {
			continue
		}

		destinations = append(destinations, WorkspaceDestination{
			RelPath:   relPath,
			Instances: cacheInstances,
		})
	}
	return destinations, nil
}
