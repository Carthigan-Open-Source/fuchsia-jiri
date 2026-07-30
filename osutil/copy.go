// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package osutil

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// copyFileWithMode copies a single file from src to dst with the specified mode.
func copyFileWithMode(src, dst string, mode os.FileMode) error {
	sf, err := os.Open(src)
	if err != nil {
		return err
	}
	defer sf.Close()

	df, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}

	_, err = io.Copy(df, sf)
	if err != nil {
		df.Close()
		return err
	}
	return df.Close()
}

// CopyFile copies a single file from src to dst, preserving permissions and mtime.
// If src is a symlink, it copies the symlink itself.
func CopyFile(src, dst string) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	dfi, err := os.Lstat(dst)
	if err == nil {
		if os.SameFile(fi, dfi) {
			return fmt.Errorf("source and destination are the same file: %s", src)
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	if fi.Mode()&os.ModeSymlink != 0 {
		linkTarget, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(linkTarget, dst)
	}

	if err := copyFileWithMode(src, dst, fi.Mode()); err != nil {
		return err
	}
	return os.Chtimes(dst, fi.ModTime(), fi.ModTime())
}

// CopyPath recursively copies a file, directory, or symlink from src to dst.
// It preserves permissions, symlinks, and modification times (mtime).
func CopyPath(src, dst string) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	dfi, err := os.Lstat(dst)
	if err == nil {
		if os.SameFile(fi, dfi) {
			return fmt.Errorf("source and destination are the same file: %s", src)
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	var dirsToChtime []struct {
		path string
		time time.Time
	}
	err = filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			if err := os.MkdirAll(target, info.Mode()); err != nil {
				return err
			}
			dirsToChtime = append(dirsToChtime, struct {
				path string
				time time.Time
			}{target, info.ModTime()})
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(linkTarget, target)
		}
		// Regular file.
		if err := copyFileWithMode(path, target, info.Mode()); err != nil {
			return err
		}
		return os.Chtimes(target, info.ModTime(), info.ModTime())
	})
	if err != nil {
		return err
	}
	// Apply directory mtimes in reverse order (bottom-up).
	for i := len(dirsToChtime) - 1; i >= 0; i-- {
		d := dirsToChtime[i]
		if err := os.Chtimes(d.path, d.time, d.time); err != nil {
			return err
		}
	}
	return nil
}

// LinkPath recursively creates hard links from src to dst.
// If src is a directory, it creates the directory structure in dst.
// If src is a symlink, it creates a new symlink pointing to the same target.
// It preserves permissions and modification times for directories.
func LinkPath(src, dst string) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	dfi, err := os.Lstat(dst)
	if err == nil {
		if os.SameFile(fi, dfi) {
			return fmt.Errorf("source and destination are the same file: %s", src)
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	var dirsToChtime []struct {
		path string
		time time.Time
	}
	err = filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			if err := os.MkdirAll(target, info.Mode()); err != nil {
				return err
			}
			dirsToChtime = append(dirsToChtime, struct {
				path string
				time time.Time
			}{target, info.ModTime()})
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(linkTarget, target)
		}
		// Regular file, create hard link.
		if err := os.Link(path, target); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Apply directory mtimes in reverse order (bottom-up).
	for i := len(dirsToChtime) - 1; i >= 0; i-- {
		d := dirsToChtime[i]
		if err := os.Chtimes(d.path, d.time, d.time); err != nil {
			return err
		}
	}
	return nil
}
