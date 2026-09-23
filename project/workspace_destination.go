// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.fuchsia.dev/jiri/osutil"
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
}

// AbsDir returns the absolute path to this destination directory within the given workspace root.
func (d WorkspaceDestination) AbsDir(wsRoot string) string {
	return filepath.Join(wsRoot, d.RelPath)
}

// TargetHash computes the verification hash stored in legacy stamps or multi-instance stamps.
func (d WorkspaceDestination) TargetHash() string {
	if len(d.Instances) == 1 {
		return d.Instances[0].InstanceID
	}
	ids := make([]string, len(d.Instances))
	for i, inst := range d.Instances {
		ids[i] = inst.InstanceID
	}
	slices.Sort(ids)
	hash := sha256.Sum256([]byte(strings.Join(ids, ",")))
	return hex.EncodeToString(hash[:])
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
	for _, inst := range d.Instances {
		if !cache.InstanceExists(inst) {
			return false
		}
	}
	return d.Stamp(wsRoot).MatchesDestination(d)
}

// Link projects the cached package instances into the workspace destination directory.
//
// It first checks whether the directory is already up-to-date. If not, it replaces
// the destination directory with a hardlink forest created from each package instance.
// Overwriting files in manifest order preserves CIPD package overlay semantics.
// Finally, an atomic JSON verification stamp (.jiri_cache_hash) is recorded.
func (d WorkspaceDestination) Link(wsRoot string, cache *PackageCache) error {
	destDir := d.AbsDir(wsRoot)
	stamp := d.Stamp(wsRoot)

	// Leave standalone installations untouched if cache is disabled for this checkout
	if !cache.jirix.PackageCacheEnabled && !cache.jirix.IsWorktree() {
		stamp.Remove()
		return nil
	}

	if len(d.Instances) == 0 {
		return nil
	}

	// Verification stamp matches and all cache instances present
	if d.IsUpToDate(wsRoot, cache) {
		return nil
	}

	// Validate destination relative path before wiping the directory.
	// Because destDir is removed unconditionally when not up-to-date, ensure that
	// d.RelPath does not attempt path traversal or resolve to the workspace root itself,
	// preventing accidental deletion of the entire repository or escaping wsRoot.
	relClean := filepath.Clean(d.RelPath)
	if relClean == "" || relClean == "." || filepath.IsAbs(d.RelPath) || strings.HasPrefix(relClean, ".."+string(filepath.Separator)) || relClean == ".." {
		return fmt.Errorf("invalid destination relative path: %q", d.RelPath)
	}
	cleanWsRoot := filepath.Clean(wsRoot)
	cleanDestDir := filepath.Clean(destDir)
	relToWs, err := filepath.Rel(cleanWsRoot, cleanDestDir)
	if err != nil || relToWs == "." || relToWs == ".." || strings.HasPrefix(relToWs, ".."+string(filepath.Separator)) {
		return fmt.Errorf("destination directory %q is outside workspace root %q", destDir, wsRoot)
	}

	if err := os.RemoveAll(destDir); err != nil {
		return err
	}
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return err
	}

	fallbackErr := error(nil)
	for _, inst := range d.Instances {
		instDir := cache.InstanceDir(inst)
		if err := linkDirectoryTreeWithOverwrite(instDir, destDir); err != nil {
			fallbackErr = err
			break
		}
	}

	if fallbackErr != nil {
		os.RemoveAll(destDir)
		os.MkdirAll(destDir, 0755)
		for _, inst := range d.Instances {
			instDir := cache.InstanceDir(inst)
			if copyErr := osutil.CopyPath(instDir, destDir); copyErr != nil {
				return fmt.Errorf("failed to link (%w) and fallback copy (%v)", fallbackErr, copyErr)
			}
		}
	}

	for _, inst := range d.Instances {
		instDir := cache.InstanceDir(inst)
		if err := fixSymlinksAfterRestoration(cache.jirix, destDir, instDir); err != nil && err != errBrokenSymlink {
			return err
		}
	}

	// Record atomic completion stamp
	return stamp.Write(d)
}
