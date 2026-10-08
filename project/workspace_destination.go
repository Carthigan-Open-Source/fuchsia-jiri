// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.fuchsia.dev/jiri"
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
// It first checks whether the directory is already up-to-date or matches in-place.
// If the destination directory is already an exact match for target instances, it attaches
// in-place by writing the verification stamp without modifying the directory.
// Otherwise, it replaces the destination directory with a hardlink forest created from
// each package instance. Overwriting files in manifest order preserves CIPD package overlay
// semantics. Finally, an atomic JSON verification stamp (.jiri_cache_hash) is recorded.
func (d WorkspaceDestination) Link(ctx context.Context, wsRoot string, cache *PackageCache) error {
	checkout := jiri.CheckoutFromContext(ctx)
	destDir := d.AbsDir(wsRoot)
	stamp := d.Stamp(wsRoot)

	// Leave standalone installations untouched if cache is disabled for this checkout
	if !checkout.PackageCacheEnabled && !checkout.IsWorktree() {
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

	if err := d.validatePath(wsRoot); err != nil {
		return err
	}

	// If the existing destination directory is already an exact match for the target
	// instances, attach it in-place by writing the verification stamp without removing
	// the directory. This preserves filesystem timestamps and inodes, preventing build
	// tools (like Ninja or Bazel) from triggering redundant rebuilds.
	if d.canAttachInPlace(wsRoot, cache) {
		return stamp.Write(d)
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
	return nil
}

var errMismatch = errors.New("destination does not match instance")

// canAttachInPlace checks whether the existing destination directory already contains
// an exact match of all target instances without any missing or extraneous files.
// For multi-instance destinations where later instances overwrite files from earlier
// instances, instances are evaluated in reverse order to match the final layered tree.
func (d WorkspaceDestination) canAttachInPlace(wsRoot string, cache *PackageCache) bool {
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

	// Maps of relative file paths and directories present in target instances.
	instFiles := make(map[string]bool)
	instDirs := make(map[string]bool)
	expectedCount := 0

	// Verify all entries in target instances and index them.
	// Since later instances overwrite earlier instances during Link, we iterate in
	// reverse order. If a relative path is present in multiple instances, destDir
	// will match the last instance that wrote it.
	for i := len(d.Instances) - 1; i >= 0; i-- {
		inst := d.Instances[i]
		instDir := cache.InstanceDir(inst)
		err := filepath.WalkDir(instDir, func(path string, dEntry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(instDir, path)
			if err != nil {
				return errMismatch
			}
			if dEntry.IsDir() {
				instDirs[rel] = true
				return nil
			}
			if dEntry.Name() == CacheStampFileName {
				return nil
			}
			if instFiles[rel] {
				// Already verified against a later instance that overwrote this path.
				return nil
			}
			instFiles[rel] = true
			expectedCount++

			destFile := filepath.Join(destDir, rel)
			fiDest, err := os.Lstat(destFile)
			if err != nil {
				return errMismatch
			}
			if dEntry.Type()&os.ModeSymlink != 0 {
				if fiDest.Mode()&os.ModeSymlink == 0 {
					return errMismatch
				}
				targetDest, err1 := os.Readlink(destFile)
				targetInst, err2 := os.Readlink(path)
				if err1 != nil || err2 != nil {
					return errMismatch
				}
				if targetDest != targetInst {
					// If either target is absolute or root-rooted, relative resolution relative
					// to tree roots is invalid because filepath.Join strips leading slashes.
					isAbsDest := filepath.IsAbs(targetDest) || strings.HasPrefix(targetDest, "/") || strings.HasPrefix(targetDest, "\\")
					isAbsInst := filepath.IsAbs(targetInst) || strings.HasPrefix(targetInst, "/") || strings.HasPrefix(targetInst, "\\")
					if isAbsDest || isAbsInst {
						if isAbsDest != isAbsInst || filepath.Clean(targetDest) != filepath.Clean(targetInst) {
							return errMismatch
						}
						return nil
					}

					// CIPD packages often contain relative symlinks (e.g. clang++ -> clang or
					// ../lib/foo.so). If raw link text differs syntactically (e.g. "./clang" vs "clang"),
					// evaluate both targets relative to their respective tree roots (destDir and instDir)
					// to verify whether they resolve to the equivalent relative location within the package.
					relTargetDest, errDest := filepath.Rel(destDir, filepath.Join(filepath.Dir(destFile), targetDest))
					relTargetInst, errInst := filepath.Rel(instDir, filepath.Join(filepath.Dir(path), targetInst))
					if errDest != nil || errInst != nil || relTargetDest != relTargetInst {
						return errMismatch
					}
				}
				return nil
			}
			fiInst, err := dEntry.Info()
			if err != nil {
				return errMismatch
			}
			if !os.SameFile(fiDest, fiInst) {
				// Python runtimes frequently recompile or overwrite bytecode (.pyc) files
				// in-place during build tool execution. Tolerate .pyc inode changes if
				// the file remains a regular file.
				if strings.HasSuffix(dEntry.Name(), ".pyc") && fiDest.Mode().IsRegular() {
					return nil
				}
				return errMismatch
			}
			return nil
		})
		if err != nil {
			return false
		}
	}

	// Count actual entries in destDir. Tolerate runtime artifacts (__pycache__, unbundled .pyc, install_base.lock).
	actualCount := 0
	err = filepath.WalkDir(destDir, func(path string, dEntry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if dEntry.IsDir() {
			if path != destDir && NewCacheStamp(path).Exists() {
				return filepath.SkipDir
			}
			// Skip __pycache__ unless the instance package itself tracks files inside it.
			if dEntry.Name() == "__pycache__" {
				rel, _ := filepath.Rel(destDir, path)
				if !instDirs[rel] {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if dEntry.Name() == CacheStampFileName {
			return nil
		}
		rel, err := filepath.Rel(destDir, path)
		if err != nil {
			return err
		}
		// If this is an extraneous file in destDir not present in instDir:
		if !instFiles[rel] {
			// Tolerate runtime bytecode and known build lockfiles.
			if strings.HasSuffix(dEntry.Name(), ".pyc") || dEntry.Name() == "install_base.lock" {
				return nil
			}
			return errMismatch
		}
		actualCount++
		return nil
	})
	if err != nil || actualCount != expectedCount {
		return false
	}

	return true
}
