// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cipd"
	"go.fuchsia.dev/jiri/log"
)

// RunUnifiedPackageCachePipeline orchestrates package fetching for Jiri checkouts.
//
// All operations (migrations, synchronization, linking) are protected by an exclusive
// non-blocking lock on `.jiri_root/packages/.cache.lock`.
//
// Pipeline stages:
//   - Migrations & Adoption: Adopts legacy package groups (.jiri_root/packages/<hex64>)
//     and standalone CIPD installations (<root>/.cipd) into the package cache with zero downloads,
//     or migrates from package cache to standalone mode when package-cache is disabled.
//   - CIPD Cache Synchronization & Pruning: Gathers required instances across the main tree
//     and all active worktrees into a single master ensure file, and invokes 'cipd ensure' to validate,
//     repair, download missing, and natively prune unreferenced instances.
//   - Workspace Hardlink Forest Construction: Projects clean hardlink forests from cached
//     instances into each workspace destination directory and writes .jiri_cache_hash as an atomic JSON stamp.
func RunUnifiedPackageCachePipeline(ctx context.Context, activePkgs Packages, fetchTimeout uint) error {
	checkout := jiri.CheckoutFromContext(ctx)
	cache := NewPackageCache(checkout.PackageCacheDir())

	// Acquire exclusive lock on .cache.lock covering all migrations and pipeline stages.
	unlock, err := cache.Lock()
	if err != nil {
		return err
	}
	defer unlock()

	// If package cache is disabled in a standalone checkout, manage packages directly
	// while reusing any existing local files or cached instances without re-downloading.
	if !checkout.PackageCacheEnabled && !checkout.IsWorktree() {
		fetchPkgs, err := MigratePackageCacheToStandalone(ctx, activePkgs, cache)
		if err != nil {
			return err
		}
		return fetchPackagesWithoutPackageCache(ctx, fetchPkgs, activePkgs, fetchTimeout)
	}

	// Migrations & Adoption (cache_migration.go)
	if err := MigrateLegacyGroupCache(ctx, cache); err != nil {
		log.Warningf(ctx, "Legacy group cache migration encountered error: %v", err)
	}
	if err := MigrateStandaloneToPackageCache(ctx, cache); err != nil {
		log.Warningf(ctx, "Standalone CIPD migration encountered error: %v", err)
	}

	// Discover required packages and destinations across all active worktrees (worktree_package_index.go)
	index, err := LoadWorktreePackageIndex(ctx, activePkgs)
	if err != nil {
		return err
	}

	// Native CIPD Cache Synchronization & Pruning (package_cache.go)
	if len(index.Instances) > 0 {
		if err := cache.Sync(ctx, index.EnsureFile(), fetchTimeout); err != nil {
			return err
		}
	}

	// Workspace Hardlink Forest Construction (workspace_destination.go)
	for _, dest := range index.DestinationsFor(checkout.Root) {
		if err := dest.Link(ctx, checkout.Root, cache); err != nil {
			return fmt.Errorf("failed to link destination %s: %w", dest.RelPath, err)
		}
	}

	return nil
}

// fetchPackagesWithoutPackageCache fetches the given packages directly into the
// checkout root without using the shared package cache. It generates an ensure
// file (and version file if lockfile is enabled) and runs CIPD ensure directly
// against checkout.Root.
func fetchPackagesWithoutPackageCache(ctx context.Context, pkgs Packages, allPkgs Packages, fetchTimeout uint) error {
	checkout := jiri.CheckoutFromContext(ctx)
	if len(pkgs) == 0 {
		return nil
	}

	ensureFilePath, err := generateEnsureFile(ctx, pkgs, !checkout.LockfileEnabled || checkout.UsingSnapshot, "")
	if err != nil {
		return err
	}
	defer os.Remove(ensureFilePath)

	if checkout.LockfileEnabled && !checkout.UsingSnapshot {
		versionFilePath, err := generateVersionFile(ctx, ensureFilePath, pkgs)
		if err != nil {
			return err
		}
		defer os.Remove(versionFilePath)
	}

	return cipd.Ensure(ctx, ensureFilePath, checkout.Root, fetchTimeout)
}

// garbageCollectObsoletePrebuilt walks the prebuilt directory and removes obsolete cached prebuilts or dangling symlinks.
func garbageCollectObsoletePrebuilt(ctx context.Context, pkgs Packages) error {
	checkout := jiri.CheckoutFromContext(ctx)
	neededRelPaths := make(map[string]bool)
	for _, p := range pkgs {
		relPath, err := p.ResolvePath()
		if err != nil {
			continue
		}
		neededRelPaths[filepath.Clean(relPath)] = true
	}

	prebuiltDir := filepath.Join(checkout.Root, "prebuilt")
	if fi, err := os.Stat(prebuiltDir); err != nil || !fi.IsDir() {
		return nil
	}

	cacheDir := checkout.PackageCacheDir()
	cachePrefix := ""
	if cacheDir != "" {
		cachePrefix = filepath.Clean(cacheDir) + string(filepath.Separator)
	}

	return filepath.WalkDir(prebuiltDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}

		if d.IsDir() {
			if path == prebuiltDir {
				return nil
			}
			rel, err := filepath.Rel(checkout.Root, path)
			if err != nil {
				return filepath.SkipDir
			}
			cleanRel := filepath.Clean(rel)

			// If this directory is an active package destination, keep it and do not descend
			// into its files (which preserves files and internal symlinks).
			if neededRelPaths[cleanRel] {
				return filepath.SkipDir
			}

			// If this directory is not an active package destination but has a cache stamp,
			// it is an obsolete cached package directory and can be cleaned up.
			if NewCacheStamp(path).Exists() {
				log.Infof(ctx, "Removing obsolete cached prebuilt directory %s", path)
				if err := os.RemoveAll(path); err != nil {
					log.Warningf(ctx, "Failed to remove obsolete prebuilt %s: %v", path, err)
				}
				return filepath.SkipDir
			}

			return nil
		}

		if d.Type()&os.ModeSymlink != 0 {
			return cleanObsoletePrebuiltSymlink(ctx, path, cachePrefix, neededRelPaths)
		}

		return nil
	})
}

// cleanObsoletePrebuiltSymlink removes obsolete or broken symlinks in the prebuilt directory.
func cleanObsoletePrebuiltSymlink(ctx context.Context, path, cachePrefix string, neededRelPaths map[string]bool) error {
	checkout := jiri.CheckoutFromContext(ctx)
	target, err := os.Readlink(path)
	if err != nil {
		return nil
	}
	absTarget := target
	if !filepath.IsAbs(target) {
		absTarget = filepath.Clean(filepath.Join(filepath.Dir(path), target))
	}
	isCacheTarget := cachePrefix != "" && strings.HasPrefix(absTarget, cachePrefix)
	_, statErr := os.Stat(path)
	isBroken := statErr != nil

	if !isCacheTarget && !isBroken {
		return nil
	}

	rel, err := filepath.Rel(checkout.Root, path)
	if err != nil {
		return nil
	}
	cleanRel := filepath.Clean(rel)
	if !neededRelPaths[cleanRel] {
		log.Infof(ctx, "Removing obsolete prebuilt symlink %s", path)
		if err := os.Remove(path); err != nil {
			log.Warningf(ctx, "Failed to remove obsolete symlink %s: %v", path, err)
		}
	}
	return nil
}
