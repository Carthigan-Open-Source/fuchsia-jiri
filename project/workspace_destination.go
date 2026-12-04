// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/log"
)

// overrideInProgressFileName is written inside an OverrideAbsDir destination
// while Jiri is cleaning/populating it and removed once .jiri_cache_hash is
// written. If extraction fails or is killed mid-flight, its presence lets
// checkSafeToCleanOverrideDir distinguish a partial Jiri extraction from
// unrelated user files so retries recover cleanly.
const overrideInProgressFileName = ".jiri_cache_in_progress"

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
	// OverrideAbsDir, when non-empty, overrides the on-disk target directory where this
	// destination is materialized instead of filepath.Join(wsRoot, RelPath).
	OverrideAbsDir string
}

func (d WorkspaceDestination) hasRequiredPaths(wsRoot string) bool {
	destDir := d.AbsDir(wsRoot)
	cleanDestRel := filepath.Clean(d.RelPath)
	sep := string(filepath.Separator)
	for _, relPath := range d.RequiredRelPaths {
		if filepath.IsAbs(relPath) {
			return false
		}
		relSub, err := filepath.Rel(cleanDestRel, filepath.Clean(relPath))
		if err != nil || relSub == ".." || strings.HasPrefix(relSub, ".."+sep) {
			return false
		}
		if _, err := os.Stat(filepath.Join(destDir, relSub)); err != nil {
			return false
		}
	}
	return true
}

// AbsDir returns the absolute path to this destination directory within the given workspace root.
func (d WorkspaceDestination) AbsDir(wsRoot string) string {
	if d.OverrideAbsDir != "" {
		return filepath.Clean(d.OverrideAbsDir)
	}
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
	return d.isUpToDateExceptStamp(wsRoot, cache) && d.Stamp(wsRoot).MatchesDestination(d)
}

// isUpToDateExceptStamp runs all of IsUpToDate's checks except for the stamp.
func (d WorkspaceDestination) isUpToDateExceptStamp(wsRoot string, cache *PackageCache) bool {
	if len(d.Instances) == 0 {
		return false
	}
	if d.OverrideAbsDir != "" {
		var extraProtected []string
		if cache != nil && cache.Root() != "" {
			extraProtected = append(extraProtected, cache.Root())
		}
		if err := d.validatePath(wsRoot, extraProtected...); err != nil {
			return false
		}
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
	return true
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

	var extraProtected []string
	if cache != nil && cache.Root() != "" {
		extraProtected = append(extraProtected, cache.Root())
	}
	if err := d.validatePath(wsRoot, extraProtected...); err != nil {
		return err
	}

	// Verification stamp matches and all cache instances present
	if d.IsUpToDate(wsRoot, cache) {
		return nil
	}

	// Destinations linked by an older Jiri may still contain symlinks into
	// .cipd/pkgs but are otherwise up to date. Materializing just those
	// symlinks is much cheaper than relinking the whole destination, which
	// means deleting and recreating every file.
	if d.isUpToDateExceptStamp(wsRoot, cache) && stamp.matchesExceptDereferencedCacheSymlinks(d) {
		// Remove the stamp first so that an interrupted upgrade, which may
		// leave a symlink removed but not yet replaced, gets a full relink.
		if err := os.Remove(stamp.Path()); err != nil && !os.IsNotExist(err) {
			return err
		}
		err := materializeLinkedCacheSymlinks(ctx, destDir, cache)
		if err == nil {
			return stamp.Write(d)
		}
		if ctx.Err() != nil {
			return err
		}
		log.Warningf(ctx, "Failed to materialize package cache symlinks in %s, relinking it instead: %s", destDir, err)
	}

	if d.OverrideAbsDir != "" {
		if err := checkSafeToCleanOverrideDir(destDir, d.RelPath); err != nil {
			return err
		}
		// If destDir already exists as a directory, mark it in-progress before
		// cleaning so even a failure or signal during clean remains recoverable.
		if fi, err := os.Lstat(destDir); err == nil && fi.IsDir() {
			if err := markOverrideInProgress(destDir); err != nil {
				return err
			}
		}
	}

	if err := cleanDestinationPreservingNestedDestinations(destDir); err != nil {
		return err
	}
	if d.OverrideAbsDir != "" {
		if err := markOverrideInProgress(destDir); err != nil {
			return err
		}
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

	if err := fixSymlinksAfterRestoration(ctx, destDir, cache, d.OverrideAbsDir != ""); err != nil && err != errBrokenSymlink {
		return err
	}

	// Record atomic completion stamp before clearing the in-progress marker.
	if err := stamp.Write(d); err != nil {
		return err
	}
	if d.OverrideAbsDir != "" {
		_ = os.Remove(filepath.Join(destDir, overrideInProgressFileName))
	}
	return nil
}

// validatePath ensures that d.RelPath does not attempt path traversal or resolve to the
// workspace root itself, preventing accidental deletion of the entire repository or escaping wsRoot.
func (d WorkspaceDestination) validatePath(wsRoot string, extraProtectedDirs ...string) error {
	relClean := filepath.Clean(d.RelPath)
	if relClean == "" || relClean == "." || filepath.IsAbs(d.RelPath) || strings.HasPrefix(relClean, ".."+string(filepath.Separator)) || relClean == ".." {
		return fmt.Errorf("invalid destination relative path: %q", d.RelPath)
	}
	if d.OverrideAbsDir != "" {
		if err := validateOverrideOutputDir(wsRoot, d.OverrideAbsDir, extraProtectedDirs...); err != nil {
			return err
		}
	} else {
		destDir := d.AbsDir(wsRoot)
		cleanWsRoot := filepath.Clean(wsRoot)
		cleanDestDir := filepath.Clean(destDir)
		relToWs, err := filepath.Rel(cleanWsRoot, cleanDestDir)
		if err != nil || relToWs == "." || relToWs == ".." || strings.HasPrefix(relToWs, ".."+string(filepath.Separator)) {
			return fmt.Errorf("destination directory %q is outside workspace root %q", destDir, wsRoot)
		}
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

func markOverrideInProgress(destDir string) error {
	if fi, err := os.Lstat(destDir); err == nil && fi.IsDir() && fi.Mode().Perm()&0200 == 0 {
		_ = os.Chmod(destDir, fi.Mode().Perm()|0700)
	}
	markerPath := filepath.Join(destDir, overrideInProgressFileName)
	if mfi, err := os.Lstat(markerPath); err == nil {
		if mfi.Mode().IsRegular() {
			return nil
		}
		return fmt.Errorf("refusing to overwrite non-regular in-progress marker %q", markerPath)
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.WriteFile(markerPath, nil, 0644)
}

// canonicalizePath resolves symlinks along p—including dangling symlinks whose
// targets do not yet exist—and re-joins any non-existent trailing path components.
func canonicalizePath(p string) string {
	const maxSymlinkHops = 40
	cur := filepath.Clean(p)
	for range maxSymlinkHops {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Clean(resolved)
		}
		var suffix []string
		probe := cur
		advanced := false
		for {
			if fi, lErr := os.Lstat(probe); lErr == nil {
				if fi.Mode()&os.ModeSymlink != 0 {
					target, readErr := os.Readlink(probe)
					if readErr != nil {
						return cur
					}
					parent := filepath.Dir(probe)
					if resolvedParent, evalErr := filepath.EvalSymlinks(parent); evalErr == nil {
						parent = filepath.Clean(resolvedParent)
					}
					var next string
					if filepath.IsAbs(target) {
						next = filepath.Clean(target)
					} else {
						next = filepath.Join(parent, target)
					}
					if len(suffix) > 0 {
						parts := make([]string, 0, 1+len(suffix))
						parts = append(parts, next)
						for _, seg := range slices.Backward(suffix) {
							parts = append(parts, seg)
						}
						next = filepath.Join(parts...)
					}
					if next == cur {
						return cur
					}
					cur = next
					advanced = true
					break
				}
				resolved := probe
				if r, evalErr := filepath.EvalSymlinks(probe); evalErr == nil {
					resolved = filepath.Clean(r)
				}
				if len(suffix) == 0 {
					return resolved
				}
				parts := make([]string, 0, 1+len(suffix))
				parts = append(parts, resolved)
				for _, seg := range slices.Backward(suffix) {
					parts = append(parts, seg)
				}
				return filepath.Join(parts...)
			}
			parent := filepath.Dir(probe)
			if parent == probe {
				return cur
			}
			suffix = append(suffix, filepath.Base(probe))
			probe = parent
		}
		if !advanced {
			return cur
		}
	}
	return cur
}

func isStrictAncestor(ancestor, descendant string) bool {
	sep := string(filepath.Separator)
	if ancestor == sep {
		return descendant != sep && strings.HasPrefix(descendant, sep)
	}
	return strings.HasPrefix(descendant, ancestor+sep)
}

// validateOverrideOutputDir verifies that candidate is an absolute non-root path
// that does not resolve (even across symlinks) to wsRoot, an ancestor of wsRoot,
// or any protected checkout directory (.jiri_root, .git, prebuilt, or extraProtectedDirs).
func validateOverrideOutputDir(wsRoot, candidate string, extraProtectedDirs ...string) error {
	cleanOut := filepath.Clean(candidate)
	if !filepath.IsAbs(cleanOut) || filepath.Dir(cleanOut) == cleanOut {
		return fmt.Errorf("invalid output directory %q", candidate)
	}
	canonOut := canonicalizePath(cleanOut)
	if filepath.Dir(canonOut) == canonOut {
		return fmt.Errorf("invalid output directory %q", candidate)
	}

	outCandidates := []string{canonOut}
	if cleanOut != canonOut {
		outCandidates = append(outCandidates, cleanOut)
	}

	protected := make([]string, 0, 12+2*len(extraProtectedDirs))
	var wsRoots []string
	if wsRoot != "" {
		cleanWsRoot := filepath.Clean(wsRoot)
		canonWsRoot := canonicalizePath(cleanWsRoot)
		wsRoots = append(wsRoots, canonWsRoot)
		if cleanWsRoot != canonWsRoot {
			wsRoots = append(wsRoots, cleanWsRoot)
		}
		for _, out := range outCandidates {
			for _, root := range wsRoots {
				if out == root || isStrictAncestor(out, root) {
					return fmt.Errorf("invalid output directory %q: must not be checkout root %q or its ancestor", candidate, wsRoot)
				}
			}
		}
		for _, root := range wsRoots {
			for _, name := range []string{jiri.RootMetaDir, ".git", "prebuilt"} {
				lexProt := filepath.Join(root, name)
				canonProt := canonicalizePath(lexProt)
				protected = append(protected, lexProt)
				if canonProt != lexProt {
					protected = append(protected, canonProt)
				}
			}
		}
	}
	for _, extra := range extraProtectedDirs {
		if extra == "" {
			continue
		}
		cleanExtra := filepath.Clean(extra)
		canonExtra := canonicalizePath(cleanExtra)
		protected = append(protected, canonExtra)
		if cleanExtra != canonExtra {
			protected = append(protected, cleanExtra)
		}
	}
	isAllowedWorktreeAncestorProt := func(prot, out string) bool {
		// Default Jiri worktrees reside under <WorktreeParentRoot>/.jiri_root/worktrees/<name>.
		// When WorktreeParentRoot/.jiri_root is passed in extraProtectedDirs, it is a strict
		// ancestor of wsRoot itself; allow staging strictly inside wsRoot (e.g. <worktree>/out/...)
		// while still rejecting wsRoot's own protected dirs, parent .jiri_root siblings/cache,
		// and other worktrees.
		for _, root := range wsRoots {
			if isStrictAncestor(prot, root) && isStrictAncestor(root, out) {
				return true
			}
		}
		return false
	}
	for _, prot := range protected {
		for _, out := range outCandidates {
			if isAllowedWorktreeAncestorProt(prot, out) {
				continue
			}
			if out == prot || isStrictAncestor(prot, out) || isStrictAncestor(out, prot) {
				return fmt.Errorf("invalid output directory %q: must not overlap protected checkout directory %q", candidate, prot)
			}
		}
	}
	return nil
}

// checkSafeToCleanOverrideDir refuses to wipe a pre-existing non-empty directory
// (or non-directory path) at an override destination unless it is Jiri-managed:
// stamped with .jiri_cache_hash, marked in-progress from an interrupted Jiri
// extraction, inside a matching stamped parent destination (within relPath's
// depth), or containing exclusively preserved nested stamped destinations.
func checkSafeToCleanOverrideDir(destDir, relPath string) error {
	fi, err := os.Lstat(destDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if fi.IsDir() {
		if NewCacheStamp(destDir).Exists() {
			return nil
		}
		if mfi, err := os.Lstat(filepath.Join(destDir, overrideInProgressFileName)); err == nil && mfi.Mode().IsRegular() {
			return nil
		}
	}
	if hasMatchingStampedAncestor(destDir, relPath) {
		return nil
	}
	if !fi.IsDir() {
		return fmt.Errorf("output destination %q already exists and is not a directory", destDir)
	}
	unstamped, err := hasUnstampedEntries(destDir, true)
	if err != nil {
		return err
	}
	if unstamped {
		return fmt.Errorf("refusing to overwrite non-empty unstamped output directory %q", destDir)
	}
	return nil
}

func hasMatchingStampedAncestor(destDir, relPath string) bool {
	cleanRel := filepath.Clean(relPath)
	curDir := filepath.Dir(filepath.Clean(destDir))
	curRel := filepath.Dir(cleanRel)
	for curRel != "." && curRel != "" && curRel != string(filepath.Separator) && curDir != filepath.Dir(curDir) {
		fi, err := os.Lstat(curDir)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return false
		}
		if data, err := NewCacheStamp(curDir).ReadData(); err == nil && filepath.Clean(data.TargetPath) == curRel {
			return true
		}
		curDir = filepath.Dir(curDir)
		curRel = filepath.Dir(curRel)
	}
	return false
}

// hasUnstampedEntries reports whether dir contains any entry that
// cleanDestinationPreservingNestedDestinations would delete (any file/symlink
// outside a preserved nested stamped destination, or any unstamped directory
// lacking a nested stamp).
func hasUnstampedEntries(dir string, isRoot bool) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	if !isRoot && len(entries) == 0 {
		return true, nil
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			return true, nil
		}
		childPath := filepath.Join(dir, entry.Name())
		if NewCacheStamp(childPath).Exists() {
			continue
		}
		unstamped, err := hasUnstampedEntries(childPath, false)
		if err != nil || unstamped {
			return unstamped, err
		}
	}
	return false, nil
}
