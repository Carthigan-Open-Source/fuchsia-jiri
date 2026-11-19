// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/log"
)

// RunUnifiedPackageCachePipeline orchestrates package fetching for Jiri checkouts.
//
// All operations (synchronization, linking) are protected by an exclusive
// non-blocking lock on `.jiri_root/packages/.cache.lock`.
//
// Pipeline stages:
//   - CIPD Cache Synchronization & Pruning: Gathers required instances across the main tree
//     and all active worktrees into a single master ensure file, and invokes 'cipd ensure' to validate,
//     repair, download missing, and natively prune unreferenced instances.
//   - Workspace Hardlink Forest Construction: Projects clean hardlink forests from cached
//     instances into each workspace destination directory and writes .jiri_cache_hash as an atomic JSON stamp.
func RunUnifiedPackageCachePipeline(ctx context.Context, activePkgs Packages, fetchTimeout uint) error {
	checkout := jiri.CheckoutFromContext(ctx)
	var dests []WorkspaceDestination
	if checkout != nil && checkout.PrebuiltProvider == "rbe-casfs" {
		standaloneCipd := filepath.Join(checkout.Root, ".cipd")
		if _, err := os.Lstat(standaloneCipd); err == nil {
			if err := os.RemoveAll(standaloneCipd); err != nil {
				return fmt.Errorf("failed to remove legacy standalone .cipd directory: %w", err)
			}
		}
		var err error
		dests, err = collectWorkspaceDestinations(ctx, activePkgs.MaterializedInSource())
		if err != nil {
			return err
		}
	}
	provider, err := NewPrebuiltProvider(checkout, PrebuiltProviderOptions{
		FullCheckoutSync: true,
		FullSyncPackages: activePkgs,
	}, nil)
	if err != nil {
		return err
	}
	return provider.EnsureDestinations(ctx, checkout.Root, dests, fetchTimeout)
}

// cleanLegacyPackageState detects legacy unmigrated checkout or cache states
// (standalone <root>/.cipd, legacy symlink destinations, invalid cache stamps,
// legacy cache entries, or missing/outdated cache format version) and resets
// the package cache and workspace destination stamps. The caller must hold cache.Lock().
func cleanLegacyPackageState(wsRoot string, cache *PackageCache, index *WorktreePackageIndex) error {
	needsReset := !cache.isFormatVersionCurrent()

	workspaces := slices.Sorted(maps.Keys(index.DestinationsByWorkspace))
	if !slices.Contains(workspaces, wsRoot) {
		workspaces = append(workspaces, wsRoot)
	}

	for _, ws := range workspaces {
		standaloneCipd := filepath.Join(ws, ".cipd")
		if _, err := os.Lstat(standaloneCipd); err == nil {
			if err := os.RemoveAll(standaloneCipd); err != nil {
				return fmt.Errorf("failed to remove legacy standalone .cipd directory: %w", err)
			}
			needsReset = true
		}

		for _, dest := range index.DestinationsFor(ws) {
			destDir := dest.AbsDir(ws)
			if fi, err := os.Lstat(destDir); err == nil && fi.Mode()&os.ModeSymlink != 0 {
				if err := os.Remove(destDir); err != nil {
					return fmt.Errorf("failed to remove legacy symlink destination %s: %w", destDir, err)
				}
				needsReset = true
				continue
			}
			if stamp := dest.Stamp(ws); stamp.Exists() {
				if _, err := stamp.ReadData(); err != nil {
					needsReset = true
				}
			}
		}
	}

	if !needsReset {
		entries, err := os.ReadDir(cache.Root())
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, entry := range entries {
			switch entry.Name() {
			case ".cache.lock", ".cipd", "instances", PackageCacheFormatVersionFileName:
				continue
			default:
				needsReset = true
			}
		}
	}

	if !needsReset {
		return nil
	}

	// Invalidate all workspace destination stamps so Stage 2 reconstructs
	// hardlink forests against the freshly downloaded cache instances.
	for _, ws := range workspaces {
		for _, dest := range index.DestinationsFor(ws) {
			_ = os.Remove(dest.Stamp(ws).Path())
		}
	}

	return cache.reset()
}

// garbageCollectObsoletePrebuilt walks the prebuilt directory and removes obsolete cached prebuilts or dangling symlinks.
func garbageCollectObsoletePrebuilt(ctx context.Context, pkgs Packages) error {
	checkout := jiri.CheckoutFromContext(ctx)
	neededRelPaths := make(map[string]bool)
	for _, p := range pkgs {
		if !p.ShouldMaterializeInSource() {
			continue
		}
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

	var removedDirs []string
	walkErr := filepath.WalkDir(prebuiltDir, func(path string, d os.DirEntry, err error) error {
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

			// If this directory is an active package destination, keep it and continue
			// into subdirectories so any nested obsolete child destination with a
			// .jiri_cache_hash stamp is still visited and cleaned up.
			if neededRelPaths[cleanRel] {
				return nil
			}

			// If this directory is not an active package destination and has a cache
			// stamp (including packages newly marked materialize-in-source="false"),
			// it is an obsolete prebuilt directory and can be cleaned up.
			if NewCacheStamp(path).Exists() {
				log.Debugf(ctx, "Removing obsolete cached prebuilt directory %s", path)
				parentDir := filepath.Dir(path)
				var restoreParentPerm os.FileMode
				if parentFi, parentErr := os.Stat(parentDir); parentErr == nil && parentFi.Mode().Perm()&0200 == 0 {
					restoreParentPerm = parentFi.Mode().Perm()
					_ = os.Chmod(parentDir, restoreParentPerm|0200)
					defer func() { _ = os.Chmod(parentDir, restoreParentPerm) }()
				}
				if hasActiveDescendant(cleanRel, neededRelPaths) {
					if err := cleanDestinationPreservingNestedDestinations(path); err != nil {
						log.Warningf(ctx, "Failed to clean obsolete parent prebuilt %s: %v", path, err)
					}
					return nil
				}
				makeDirectoriesWritable(path)
				if err := os.RemoveAll(path); err != nil {
					log.Warningf(ctx, "Failed to remove obsolete prebuilt %s: %v", path, err)
				} else {
					removedDirs = append(removedDirs, path)
				}
				return filepath.SkipDir
			}

			return nil
		}

		if d.Type()&os.ModeSymlink != 0 {
			rel, err := filepath.Rel(checkout.Root, path)
			if err == nil && hasActiveAncestor(filepath.Clean(rel), neededRelPaths) {
				return nil
			}
			return cleanObsoletePrebuiltSymlink(ctx, path, cachePrefix, neededRelPaths)
		}

		return nil
	})
	if walkErr != nil {
		return walkErr
	}

	sep := string(filepath.Separator)
	for _, removed := range removedDirs {
		for dir := filepath.Dir(removed); dir != prebuiltDir && strings.HasPrefix(dir, prebuiltDir+sep); dir = filepath.Dir(dir) {
			rel, err := filepath.Rel(checkout.Root, dir)
			if err != nil {
				break
			}
			cleanRel := filepath.Clean(rel)
			if neededRelPaths[cleanRel] || hasActiveAncestor(cleanRel, neededRelPaths) {
				break
			}
			if err := os.Remove(dir); err != nil {
				break
			}
		}
	}
	return nil
}

func hasActiveAncestor(cleanRel string, neededRelPaths map[string]bool) bool {
	for dir := filepath.Dir(cleanRel); dir != "." && dir != "" && dir != string(filepath.Separator); dir = filepath.Dir(dir) {
		if neededRelPaths[dir] {
			return true
		}
	}
	return false
}

func hasActiveDescendant(cleanRel string, neededRelPaths map[string]bool) bool {
	prefix := cleanRel + string(filepath.Separator)
	for needed := range neededRelPaths {
		if strings.HasPrefix(needed, prefix) {
			return true
		}
	}
	return false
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
		log.Debugf(ctx, "Removing obsolete prebuilt symlink %s", path)
		if err := os.Remove(path); err != nil {
			log.Warningf(ctx, "Failed to remove obsolete symlink %s: %v", path, err)
		}
	}
	return nil
}
