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
func RunUnifiedPackageCachePipeline(jirix *jiri.X, activePkgs Packages, fetchTimeout uint) error {
	cache := NewPackageCache(jirix, jirix.PackageCacheDir())

	// Acquire exclusive lock on .cache.lock covering all migrations and pipeline stages.
	unlock, err := cache.Lock()
	if err != nil {
		return err
	}
	defer unlock()

	// If package cache is disabled in a standalone checkout, manage packages directly
	// while reusing any existing local files or cached instances without re-downloading.
	if !jirix.PackageCacheEnabled && !jirix.IsWorktree() {
		fetchPkgs, err := MigratePackageCacheToStandalone(jirix, activePkgs, cache)
		if err != nil {
			return err
		}
		return fetchPackagesWithoutPackageCache(jirix, fetchPkgs, activePkgs, fetchTimeout)
	}

	// Migrations & Adoption (cache_migration.go)
	if err := MigrateLegacyGroupCache(jirix, cache); err != nil {
		jirix.Logger.Warningf("Legacy group cache migration encountered error: %v", err)
	}
	if err := MigrateStandaloneToPackageCache(jirix, cache); err != nil {
		jirix.Logger.Warningf("Standalone CIPD migration encountered error: %v", err)
	}

	// Discover required packages and destinations across all active worktrees (worktree_package_index.go)
	index, err := LoadWorktreePackageIndex(jirix, activePkgs)
	if err != nil {
		return err
	}

	// Native CIPD Cache Synchronization & Pruning (package_cache.go)
	if len(index.Instances) > 0 {
		if err := cache.Sync(index.EnsureFile(), fetchTimeout); err != nil {
			return err
		}
	}

	// Workspace Hardlink Forest Construction (workspace_destination.go)
	for _, dest := range index.DestinationsFor(jirix.Root) {
		if err := dest.Link(jirix.Root, cache); err != nil {
			return fmt.Errorf("failed to link destination %s: %w", dest.RelPath, err)
		}
	}

	return nil
}

// fetchPackagesWithoutPackageCache fetches the given packages directly into the
// checkout root without using the shared package cache. It generates an ensure
// file (and version file if lockfile is enabled) and runs CIPD ensure directly
// against jirix.Root.
func fetchPackagesWithoutPackageCache(jirix *jiri.X, pkgs Packages, allPkgs Packages, fetchTimeout uint) error {
	if len(pkgs) == 0 {
		return nil
	}

	ensureFilePath, err := generateEnsureFile(jirix, pkgs, !jirix.LockfileEnabled || jirix.UsingSnapshot, "")
	if err != nil {
		return err
	}
	defer os.Remove(ensureFilePath)

	if jirix.LockfileEnabled && !jirix.UsingSnapshot {
		versionFilePath, err := generateVersionFile(jirix, ensureFilePath, pkgs)
		if err != nil {
			return err
		}
		defer os.Remove(versionFilePath)
	}

	return cipd.Ensure(jiri.WithX(context.TODO(), jirix), ensureFilePath, jirix.Root, fetchTimeout)
}

// garbageCollectObsoletePrebuilt walks the prebuilt directory and removes obsolete cached prebuilts or dangling symlinks.
func garbageCollectObsoletePrebuilt(jirix *jiri.X, pkgs Packages) error {
	neededRelPaths := make(map[string]bool)
	for _, p := range pkgs {
		relPath, err := p.ResolvePath()
		if err != nil {
			continue
		}
		neededRelPaths[filepath.Clean(relPath)] = true
	}

	prebuiltDir := filepath.Join(jirix.Root, "prebuilt")
	if fi, err := os.Stat(prebuiltDir); err != nil || !fi.IsDir() {
		return nil
	}

	cacheDir := jirix.PackageCacheDir()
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
			rel, err := filepath.Rel(jirix.Root, path)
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
				jirix.Logger.Infof("Removing obsolete cached prebuilt directory %s", path)
				if err := os.RemoveAll(path); err != nil {
					jirix.Logger.Warningf("Failed to remove obsolete prebuilt %s: %v", path, err)
				}
				return filepath.SkipDir
			}

			return nil
		}

		if d.Type()&os.ModeSymlink != 0 {
			return cleanObsoletePrebuiltSymlink(jirix, path, cachePrefix, neededRelPaths)
		}

		return nil
	})
}

// cleanObsoletePrebuiltSymlink removes obsolete or broken symlinks in the prebuilt directory.
func cleanObsoletePrebuiltSymlink(jirix *jiri.X, path, cachePrefix string, neededRelPaths map[string]bool) error {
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

	rel, err := filepath.Rel(jirix.Root, path)
	if err != nil {
		return nil
	}
	cleanRel := filepath.Clean(rel)
	if !neededRelPaths[cleanRel] {
		jirix.Logger.Infof("Removing obsolete prebuilt symlink %s", path)
		if err := os.Remove(path); err != nil {
			jirix.Logger.Warningf("Failed to remove obsolete symlink %s: %v", path, err)
		}
	}
	return nil
}
