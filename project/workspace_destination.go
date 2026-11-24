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
)

// WorkspaceDestination represents a specific destination directory inside a workspace
// checkout that receives one or more package instances.
//
// In Jiri, packages declared in manifests specify a destination relative to the
// workspace root (e.g. "prebuilt/third_party/gn" or "prebuilt/third_party/clang").
// Multiple packages may share the exact same destination path, layering their files
// in manifest order.
//
// WorkspaceDestination encapsulates the destination directory, the set of package
// instances that populate it, and the projection logic (hardlink forest construction
// and stamp verification).
type WorkspaceDestination struct {
	// RelPath is the workspace-relative path where packages are linked.
	RelPath string
	// Instances contains the ordered list of package instances installed into this destination.
	Instances []PackageCacheInstance
	// RequiredRelPaths lists optional workspace-relative paths under RelPath that must
	// exist on disk for this destination to be considered up-to-date.
	RequiredRelPaths []string
}

func (d WorkspaceDestination) hasRequiredPaths(wsRoot string) bool {
	for _, relPath := range d.RequiredRelPaths {
		if _, err := os.Stat(filepath.Join(wsRoot, relPath)); err != nil {
			return false
		}
	}
	return true
}

// AbsDir returns the absolute path to this destination directory within the given workspace root.
func (d WorkspaceDestination) AbsDir(wsRoot string) string {
	return filepath.Join(wsRoot, d.RelPath)
}

// Stamp returns the CacheStamp object for this destination inside the specified workspace.
func (d WorkspaceDestination) Stamp(wsRoot string) CacheStamp {
	return NewCacheStamp(d.AbsDir(wsRoot))
}

// IsUpToDate checks whether the workspace directory exists on disk, all required
// instances exist in cache, and the verification stamp matches the expected instances.
// Destinations with zero instances are never considered up-to-date.
func (d WorkspaceDestination) IsUpToDate(wsRoot string, cache *PackageCache) bool {
	if len(d.Instances) == 0 {
		return false
	}
	destDir := d.AbsDir(wsRoot)
	fi, err := os.Lstat(destDir)
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return false
	}
	if !d.hasRequiredPaths(wsRoot) {
		return false
	}
	for _, inst := range d.Instances {
		if !cache.InstanceExists(inst) {
			return false
		}
	}
	return d.Stamp(wsRoot).MatchesDestination(d)
}

// Link projects the cached package instances into the workspace destination directory.
//
// It first checks whether the directory is already up-to-date. Otherwise, it replaces
// the destination directory with a hardlink forest created from each package instance.
// Overwriting files in manifest order preserves CIPD package overlay semantics.
// Finally, an atomic JSON verification stamp (.jiri_cache_hash) is recorded.
func (d WorkspaceDestination) Link(ctx context.Context, wsRoot string, cache *PackageCache) error {
	return d.linkWith(ctx, wsRoot, cache, linkDirectoryTreeWithOverwrite)
}

func (d WorkspaceDestination) linkWith(ctx context.Context, wsRoot string, cache *PackageCache, linkTree func(src, dst string) error) error {
	destDir := d.AbsDir(wsRoot)
	stamp := d.Stamp(wsRoot)

	if len(d.Instances) == 0 {
		return nil
	}

	if err := d.validatePath(wsRoot); err != nil {
		return err
	}

	// Verification stamp matches and all cache instances present
	if d.IsUpToDate(wsRoot, cache) {
		return nil
	}

	if err := cleanDestinationPreservingNestedDestinations(destDir); err != nil {
		return err
	}

	fallbackErr := error(nil)
	for _, inst := range d.Instances {
		instDir := cache.InstanceDir(inst)
		if err := linkTree(instDir, destDir); err != nil {
			fallbackErr = err
			break
		}
	}

	if fallbackErr != nil {
		if cleanErr := cleanDestinationPreservingNestedDestinations(destDir); cleanErr != nil {
			return fmt.Errorf("failed to link (%w) and clean destination for fallback copy (%v)", fallbackErr, cleanErr)
		}
		for _, inst := range d.Instances {
			instDir := cache.InstanceDir(inst)
			if copyErr := copyDirectoryTreeWithOverwrite(instDir, destDir); copyErr != nil {
				return fmt.Errorf("failed to link (%w) and fallback copy (%v)", fallbackErr, copyErr)
			}
		}
	}

	if err := fixSymlinksAfterRestoration(ctx, destDir, cache); err != nil && err != errBrokenSymlink {
		return err
	}

	// Record atomic completion stamp
	return stamp.Write(d)
}

// validatePath ensures that d.RelPath does not attempt path traversal or resolve to the
// workspace root itself, preventing accidental deletion of the entire repository or escaping wsRoot.
func (d WorkspaceDestination) validatePath(wsRoot string) error {
	relClean := filepath.Clean(d.RelPath)
	if relClean == "" || relClean == "." || filepath.IsAbs(d.RelPath) || strings.HasPrefix(relClean, ".."+string(filepath.Separator)) || relClean == ".." {
		return fmt.Errorf("invalid destination relative path: %q", d.RelPath)
	}
	destDir := d.AbsDir(wsRoot)
	cleanWsRoot := filepath.Clean(wsRoot)
	cleanDestDir := filepath.Clean(destDir)
	relToWs, err := filepath.Rel(cleanWsRoot, cleanDestDir)
	if err != nil || relToWs == "." || relToWs == ".." || strings.HasPrefix(relToWs, ".."+string(filepath.Separator)) {
		return fmt.Errorf("destination directory %q is outside workspace root %q", destDir, wsRoot)
	}
	for _, reqPath := range d.RequiredRelPaths {
		reqClean := filepath.Clean(reqPath)
		if filepath.IsAbs(reqPath) || reqClean == "." || reqClean == ".." || strings.HasPrefix(reqClean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("invalid required relative path: %q", reqPath)
		}
		if !strings.HasPrefix(reqClean, relClean+string(filepath.Separator)) && reqClean != relClean {
			return fmt.Errorf("required path %q is not under destination %q", reqPath, d.RelPath)
		}
	}
	return nil
}
