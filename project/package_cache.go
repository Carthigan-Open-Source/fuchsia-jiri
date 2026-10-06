// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cipd"
)

// PackageCache manages the central package cache directory (`.jiri_root/packages`).
//
// In Jiri, the central package cache serves as the single source of truth for
// downloaded CIPD package payloads across all active workspaces and worktrees.
// It stores immutable package instances in content-addressed directories under
// `instances/<instance_id>`, manages the global non-blocking synchronization lock
// (`.cache.lock`), and coordinates CIPD ensure synchronization and pruning.
type PackageCache struct {
	jirix *jiri.X
	root  string
}

// NewPackageCache constructs a new PackageCache manager for the specified cache root.
// It initializes the cache struct with the provided Jiri environment.
func NewPackageCache(ctx context.Context, root string) *PackageCache {
	jirix := jiri.FromContext(ctx)
	return &PackageCache{
		jirix: jirix,
		root:  root,
	}
}

// Root returns the root directory of the package cache.
func (c *PackageCache) Root() string {
	return c.root
}

// InstanceDir returns the absolute directory path where a package instance is installed in cache.
func (c *PackageCache) InstanceDir(inst PackageCacheInstance) string {
	return filepath.Join(c.root, filepath.FromSlash(inst.Subdir()))
}

// InstanceExists checks if the instance directory exists in the cache.
func (c *PackageCache) InstanceExists(inst PackageCacheInstance) bool {
	fi, err := os.Stat(c.InstanceDir(inst))
	return err == nil && fi.IsDir()
}

// HasAllInstances reports whether all specified instances exist in the cache.
// It returns false if instances is empty or any instance is missing.
func (c *PackageCache) HasAllInstances(instances []PackageCacheInstance) bool {
	if len(instances) == 0 {
		return false
	}
	for _, inst := range instances {
		if !c.InstanceExists(inst) {
			return false
		}
	}
	return true
}

// Lock acquires an exclusive, non-blocking lock on `.cache.lock` within the cache root.
// This guarantees fail-fast concurrency control across concurrent Jiri processes
// or active worktrees running package synchronization.
// Returns an unlock function to release the lock, or an error if acquisition fails.
func (c *PackageCache) Lock() (unlock func(), err error) {
	return AcquireCacheLock(c.root)
}

// Sync runs CIPD cache synchronization using the provided CIPDEnsureFile.
// It writes the ensure specification to `instance_master.ensure` and invokes CIPD ensure,
// which validates, repairs, downloads, and natively prunes unreferenced instances
// under `instances/<instance_id>`. The caller must hold cache.Lock() before calling Sync.
func (c *PackageCache) Sync(ensureFile *CIPDEnsureFile, timeout uint) error {
	if err := os.MkdirAll(c.root, 0755); err != nil {
		return err
	}

	// In non-paranoid mode, CIPD assumes packages are intact if their metadata
	// slot in .cipd/pkgs exists and does not check the filesystem. If an instance
	// directory is missing or corrupted, clean up any corrupted file and remove the
	// corresponding .cipd/pkgs metadata slot so CIPD notices and redeploys it.
	for _, inst := range ensureFile.Instances() {
		instDir := c.InstanceDir(inst)
		fi, err := os.Lstat(instDir)
		if err != nil || !fi.IsDir() {
			if err == nil {
				_ = os.RemoveAll(instDir)
			}
			c.removeCIPDPkgForInstance(inst.InstanceID)
		}
	}

	masterEnsurePath := filepath.Join(c.root, "instance_master.ensure")
	if err := ensureFile.Write(masterEnsurePath, c.jirix.CipdParanoidMode); err != nil {
		return err
	}
	defer os.Remove(masterEnsurePath)

	c.jirix.TimerPush("cipd package cache sync")
	defer c.jirix.TimerPop()

	return cipd.Ensure(jiri.WithX(context.TODO(), c.jirix), masterEnsurePath, c.root, timeout)
}

// removeCIPDPkgForInstance removes the .cipd/pkgs metadata directory associated
// with instID. When an instance directory is missing on disk, cleaning up the
// corresponding CIPD package slot forces CIPD to re-deploy it during ensure.
func (c *PackageCache) removeCIPDPkgForInstance(instID string) {
	pkgsDir := filepath.Join(c.root, ".cipd", "pkgs")
	entries, err := os.ReadDir(pkgsDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pDir := filepath.Join(pkgsDir, entry.Name())
		descBytes, err := os.ReadFile(filepath.Join(pDir, "description.json"))
		if err == nil && strings.Contains(string(descBytes), instID) {
			_ = os.RemoveAll(pDir)
		}
	}
}
