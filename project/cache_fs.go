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
func fixSymlinksAfterRestoration(ctx context.Context, destDir string, cache *PackageCache) error {
	destDirClean := filepath.Clean(destDir)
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

		var finalRelativeTarget string
		var finalAbsoluteTarget string
		var needToRewriteSymlink bool
		if filepath.IsAbs(target) {
			finalAbsoluteTarget = target
		} else {
			relPath, err := filepath.Rel(destDir, path)
			if err != nil {
				return err
			}
			cacheSymlinkPath := filepath.Join(cacheDirClean, relPath)
			cacheContainingDir := filepath.Dir(cacheSymlinkPath)
			resolvedTarget := filepath.Clean(filepath.Join(cacheContainingDir, target))
			destContainingDir := filepath.Dir(path)

			relTargetInPkg, err := filepath.Rel(cacheDirClean, resolvedTarget)
			isTargetInPkg := err == nil && !strings.HasPrefix(relTargetInPkg, "..")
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
			} else {
				finalRelativeTarget, err = filepath.Rel(destContainingDir, resolvedTarget)
				if err != nil {
					return err
				}
				finalAbsoluteTarget = resolvedTarget
				needToRewriteSymlink = true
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
