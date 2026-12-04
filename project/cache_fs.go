// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.fuchsia.dev/jiri/log"
)

var errBrokenSymlink = fmt.Errorf("broken symlink found")

// linkDirectoryTreeWithOverwrite hard-links files from src into dst, overwriting
// any colliding files at dst. This enables multi-package destination layering.
func linkDirectoryTreeWithOverwrite(src, dst string) error {
	return projectDirectoryTreeWithOverwrite(src, dst, os.Link)
}

// copyDirectoryTreeWithOverwrite copies files from src into dst, overwriting
// any colliding files at dst while creating writable directories and preserving
// nested cache-stamped child destinations.
func copyDirectoryTreeWithOverwrite(src, dst string) error {
	return projectDirectoryTreeWithOverwrite(src, dst, copyRegularFile)
}

func projectDirectoryTreeWithOverwrite(src, dst string, transferFile func(srcPath, dstPath string) error) error {
	if err := os.MkdirAll(dst, 0755); err != nil {
		return err
	}
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		targetPath := filepath.Join(dst, rel)
		if info.IsDir() {
			if rel != "." {
				if fi, lErr := os.Lstat(targetPath); lErr == nil {
					if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
						if err := os.Remove(targetPath); err != nil {
							return err
						}
					} else if NewCacheStamp(targetPath).Exists() {
						return filepath.SkipDir
					}
				} else if !os.IsNotExist(lErr) {
					return lErr
				}
			}
			return os.MkdirAll(targetPath, 0755)
		}
		if info.Mode()&os.ModeSymlink == 0 && !info.Mode().IsRegular() {
			return fmt.Errorf("cannot copy non-regular file %s (mode %s)", path, info.Mode().Type())
		}
		if fi, err := os.Lstat(targetPath); err == nil && fi.IsDir() {
			if containsNestedCacheStamp(targetPath) {
				return nil
			}
			makeDirectoriesWritable(targetPath)
			if err := os.RemoveAll(targetPath); err != nil {
				return err
			}
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if err := os.Remove(targetPath); err != nil && !os.IsNotExist(err) {
				return err
			}
			return os.Symlink(target, targetPath)
		}
		if err := os.Remove(targetPath); err != nil && !os.IsNotExist(err) {
			return err
		}
		return transferFile(path, targetPath)
	})
}

func copyRegularFile(srcPath, dstPath string) error {
	linfo, err := os.Lstat(srcPath)
	if err != nil {
		return err
	}
	if !linfo.Mode().IsRegular() {
		return fmt.Errorf("cannot copy non-regular file %s (mode %s)", srcPath, linfo.Mode().Type())
	}

	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()

	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("cannot copy non-regular file %s (mode %s)", srcPath, info.Mode().Type())
	}

	perm := info.Mode().Perm()
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, perm|0200)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dstPath)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dstPath)
		return err
	}
	mtime := info.ModTime()
	if err := os.Chtimes(dstPath, mtime, mtime); err != nil {
		_ = os.Remove(dstPath)
		return err
	}
	if perm&0200 == 0 {
		if err := os.Chmod(dstPath, perm); err != nil {
			_ = os.Remove(dstPath)
			return err
		}
	}
	return nil
}

// fixSymlinksAfterRestoration inspects symlinks in a restored or hard-linked workspace
// directory and rewrites any relative symlinks whose targets resolved within the source
// package instance to point to the corresponding paths in the destination directory.
//
// Symlinks targeting CIPD's internal .cipd/pkgs store, which CIPD's symlink
// install mode creates, are materialized into standalone files or directories
// inside destDir, so that tools resolving symlinks under destDir never end up
// in the package cache. Intra-package and package-authored external or
// escaping symlinks are preserved verbatim, as a copy-mode install would have
// them.
//
// If strictCacheSymlinks is true (used for -output-dir extractions outside the
// source tree), a symlink into .cipd/pkgs whose target is missing is an error.
// Otherwise it keeps pointing at the missing cache entry and is reported as
// broken, since packages may intentionally contain dangling symlinks.
func fixSymlinksAfterRestoration(ctx context.Context, destDir string, cache *PackageCache, strictCacheSymlinks bool) error {
	destDirClean := filepath.Clean(destDir)
	canonCIPDPkgs, isWithinCIPDPkgs := cipdPkgsMatcher(cache)
	// All cached instances reside at <cache.Root()>/instances/<instance_id> at the same
	// directory depth. Since cacheDirClean is only used to check whether a relative symlink
	// stays within the package root (isTargetInPkg) or escapes into the shared .cipd
	// directory—both of which depend only on directory depth—any placeholder instance
	// directory under instances/ yields the same relative resolution for all symlinks in destDir.
	cacheDirClean := filepath.Clean(cache.InstanceDir(PackageCacheInstance{InstanceID: "_"}))
	// Track broken symlinks and defer returning errBrokenSymlink until the walk completes.
	// Callers like WorkspaceDestination.Link ignore errBrokenSymlink to tolerate packages
	// that intentionally contain dangling symlinks, so we must finish adjusting all remaining
	// symlinks in destDir rather than aborting on the first broken one.
	hasBrokenSymlink := false

	err := filepath.WalkDir(destDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && path != destDir && NewCacheStamp(path).Exists() {
			return filepath.SkipDir
		}
		if d.Type()&os.ModeSymlink == 0 {
			return nil
		}
		target, err := os.Readlink(path)
		if err != nil {
			return err
		}

		relPath, err := filepath.Rel(destDir, path)
		if err != nil {
			return err
		}

		var finalRelativeTarget string
		var finalAbsoluteTarget string
		var needToRewriteSymlink bool
		if filepath.IsAbs(target) {
			finalAbsoluteTarget = filepath.Clean(target)
			if isWithinCIPDPkgs(finalAbsoluteTarget) && (strictCacheSymlinks || cacheEntryExists(finalAbsoluteTarget)) {
				broken, err := materializeCacheSymlink(path, relPath, finalAbsoluteTarget, canonCIPDPkgs)
				if err != nil {
					return err
				}
				if broken {
					hasBrokenSymlink = true
				}
				return nil
			}
		} else {
			cacheSymlinkPath := filepath.Join(cacheDirClean, relPath)
			cacheContainingDir := filepath.Dir(cacheSymlinkPath)
			resolvedTarget := filepath.Join(cacheContainingDir, target)
			destContainingDir := filepath.Dir(path)

			relTargetInPkg, err := filepath.Rel(cacheDirClean, resolvedTarget)
			isTargetInPkg := err == nil && relTargetInPkg != ".." && !strings.HasPrefix(relTargetInPkg, ".."+string(filepath.Separator))
			if isTargetInPkg {
				newResolvedTarget := filepath.Join(destDirClean, relTargetInPkg)
				finalRelativeTarget, err = filepath.Rel(destContainingDir, newResolvedTarget)
				if err != nil {
					return err
				}
				finalAbsoluteTarget = newResolvedTarget
				needToRewriteSymlink = (finalRelativeTarget != target)
				if !needToRewriteSymlink {
					log.Debugf(ctx, "Keeping internal relative symlink after restoration: %s -> %s", path, target)
				}
			} else if isWithinCIPDPkgs(resolvedTarget) && (strictCacheSymlinks || cacheEntryExists(resolvedTarget)) {
				broken, err := materializeCacheSymlink(path, relPath, resolvedTarget, canonCIPDPkgs)
				if err != nil {
					return err
				}
				if broken {
					hasBrokenSymlink = true
				}
				return nil
			} else if isWithinCIPDPkgs(resolvedTarget) {
				// A dangling symlink into .cipd/pkgs. Keep it pointing at the
				// missing cache entry, as the instance's symlink does.
				finalRelativeTarget, err = filepath.Rel(destContainingDir, resolvedTarget)
				if err != nil {
					return err
				}
				finalAbsoluteTarget = resolvedTarget
				needToRewriteSymlink = true
			} else {
				// Preserve package-authored escaping relative symlinks verbatim
				// instead of rewriting them to point into the package cache.
				if _, statErr := os.Stat(path); os.IsNotExist(statErr) {
					hasBrokenSymlink = true
				}
				return nil
			}
		}

		if needToRewriteSymlink {
			if err := os.Remove(path); err != nil {
				return err
			}
			if err := os.Symlink(finalRelativeTarget, path); err != nil {
				return err
			}
			log.Debugf(ctx, "Adjusted relative symlink after restoration: %s -> %s (was %s)", path, finalRelativeTarget, target)
		}

		if _, err := os.Stat(finalAbsoluteTarget); os.IsNotExist(err) {
			hasBrokenSymlink = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	if hasBrokenSymlink {
		return errBrokenSymlink
	}
	return nil
}

func isPathWithin(baseDir, candidate string) bool {
	rel, err := filepath.Rel(baseDir, candidate)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// materializeCacheSymlink replaces a symlink in destDir that points into CIPD's
// package store (.jiri_root/packages/.cipd/pkgs) with a standalone file, directory
// tree, or preserved package symlink so that destinations are self-contained
// and never dereference host files outside canonCIPDPkgs.
func materializeCacheSymlink(path, relPath, resolvedTarget, canonCIPDPkgs string) (broken bool, err error) {
	resolvedParent, evalErr := filepath.EvalSymlinks(filepath.Dir(resolvedTarget))
	if evalErr != nil {
		return false, fmt.Errorf("cached symlink parent %s for %s is inaccessible: %w", resolvedTarget, relPath, evalErr)
	}
	cleanParent := filepath.Clean(resolvedParent)
	if !isStrictAncestor(canonCIPDPkgs, cleanParent) {
		return false, fmt.Errorf("cached symlink parent %s for %s resolved outside CIPD package cache (%s)", resolvedTarget, relPath, cleanParent)
	}
	entryPath := filepath.Join(cleanParent, filepath.Base(resolvedTarget))

	lfi, err := os.Lstat(entryPath)
	if err != nil {
		return false, fmt.Errorf("cached symlink target %s for %s is inaccessible: %w", resolvedTarget, relPath, err)
	}

	if lfi.Mode()&os.ModeSymlink != 0 {
		innerTarget, err := os.Readlink(entryPath)
		if err != nil {
			return false, err
		}
		isCacheMeta := filepath.Base(entryPath) == "_current" && filepath.Dir(filepath.Dir(entryPath)) == canonCIPDPkgs
		if isCacheMeta {
			realTarget, evalErr := filepath.EvalSymlinks(entryPath)
			if evalErr != nil {
				return false, fmt.Errorf("cached metadata symlink %s failed to resolve: %w", entryPath, evalErr)
			}
			cleanReal := filepath.Clean(realTarget)
			if !isStrictAncestor(canonCIPDPkgs, cleanReal) {
				return false, fmt.Errorf("cached metadata symlink %s resolved outside CIPD package cache (%s)", entryPath, cleanReal)
			}
			entryPath = cleanReal
			lfi, err = os.Lstat(entryPath)
			if err != nil {
				return false, fmt.Errorf("cached symlink target %s for %s is inaccessible: %w", realTarget, relPath, err)
			}
		} else {
			// Preserve package-authored symlinks inside .cipd/pkgs/<slot>/<iid>/
			// verbatim (matching CIPD copy mode) instead of dereferencing host
			// files or copying internal .cipd/pkgs metadata/directories.
			if err := os.Remove(path); err != nil {
				return false, err
			}
			if err := os.Symlink(innerTarget, path); err != nil {
				return false, err
			}
			if !filepath.IsAbs(innerTarget) {
				relTarget := filepath.Join(filepath.Dir(relPath), innerTarget)
				if relTarget != ".." && !strings.HasPrefix(relTarget, ".."+string(filepath.Separator)) {
					// Stat entryPath inside the cache rather than path in destDir so
					// lexically later sibling entries do not trigger false broken-link
					// results mid-walk.
					if _, statErr := os.Stat(entryPath); os.IsNotExist(statErr) {
						return true, nil
					}
					return false, nil
				}
			}
			if _, statErr := os.Stat(path); os.IsNotExist(statErr) {
				return true, nil
			}
			return false, nil
		}
	}

	if err := os.Remove(path); err != nil {
		return false, err
	}
	if lfi.IsDir() {
		if err := linkDirectoryTreeWithOverwrite(entryPath, path); err != nil {
			if cleanErr := os.RemoveAll(path); cleanErr != nil {
				return false, fmt.Errorf("failed to link cached symlink dir (%w) and clean %s (%v)", err, path, cleanErr)
			}
			if copyErr := copyDirectoryTreeWithOverwrite(entryPath, path); copyErr != nil {
				return false, fmt.Errorf("failed to link (%w) and copy (%v) cached symlink dir %s", err, copyErr, entryPath)
			}
		}
		return false, nil
	}
	if !lfi.Mode().IsRegular() {
		return false, fmt.Errorf("unsupported cached file type %s at %s", lfi.Mode().Type(), entryPath)
	}
	if err := os.Link(entryPath, path); err != nil {
		if copyErr := copyRegularFile(entryPath, path); copyErr != nil {
			return false, fmt.Errorf("failed to link (%w) and copy (%v) cached symlink file %s", err, copyErr, entryPath)
		}
	}
	return false, nil
}

// cipdPkgsMatcher returns the canonical path of cache's .cipd/pkgs store and a
// function that reports whether a path is inside it.
func cipdPkgsMatcher(cache *PackageCache) (string, func(string) bool) {
	cipdPkgsClean := filepath.Join(filepath.Clean(cache.Root()), ".cipd", "pkgs")
	canonCIPDPkgs := canonicalizePath(cipdPkgsClean)
	return canonCIPDPkgs, func(candidate string) bool {
		clean := filepath.Clean(candidate)
		return isStrictAncestor(cipdPkgsClean, clean) || isStrictAncestor(canonCIPDPkgs, canonicalizePath(clean))
	}
}

// materializeLinkedCacheSymlinks materializes symlinks into .cipd/pkgs in a
// destination that was already linked, resolving each symlink relative to
// where it is in destDir (unlike fixSymlinksAfterRestoration, which resolves
// them relative to the cached instance they were copied from). Dangling
// symlinks are left alone.
func materializeLinkedCacheSymlinks(ctx context.Context, destDir string, cache *PackageCache) error {
	canonCIPDPkgs, isWithinCIPDPkgs := cipdPkgsMatcher(cache)
	materialized := 0
	err := filepath.WalkDir(destDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() && path != destDir && NewCacheStamp(path).Exists() {
			return filepath.SkipDir
		}
		if d.Type()&os.ModeSymlink == 0 {
			return nil
		}
		target, err := os.Readlink(path)
		if err != nil {
			return err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		if !isWithinCIPDPkgs(target) || !cacheEntryExists(target) {
			return nil
		}
		relPath, err := filepath.Rel(destDir, path)
		if err != nil {
			return err
		}
		if _, err := materializeCacheSymlink(path, relPath, target, canonCIPDPkgs); err != nil {
			return err
		}
		materialized++
		return nil
	})
	if err != nil {
		return err
	}
	log.Debugf(ctx, "Materialized %d package cache symlinks in place in %s", materialized, destDir)
	return nil
}

// cacheEntryExists reports whether the entry at path exists, following
// symlinks in its parent directories but not path itself (which may be a
// package-authored symlink that materializeCacheSymlink preserves).
func cacheEntryExists(path string) bool {
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return false
	}
	_, err = os.Lstat(filepath.Join(parent, filepath.Base(path)))
	return err == nil
}
