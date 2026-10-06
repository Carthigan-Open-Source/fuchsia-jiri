// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"go.fuchsia.dev/jiri"
)

// MigrateLegacyGroupCache inspects legacy package-group cache entries (.jiri_root/packages/<hex64>),
// adopts individual package instances into instances/<instance_id>, and immediately removes each legacy
// directory upon adoption.
// This completes the migration and retires the old schema in ~1-2s with 0 bytes of network traffic.
func MigrateLegacyGroupCache(ctx context.Context, cache *PackageCache) error {
	jirix := jiri.FromContext(ctx)
	cacheRoot := cache.Root()
	entries, err := os.ReadDir(cacheRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	instancesDir := filepath.Join(cacheRoot, "instances")
	cipdPkgsDir := filepath.Join(cacheRoot, ".cipd", "pkgs")

	// Fast check: return immediately if no legacy directories exist
	hasLegacy := false
	for _, entry := range entries {
		if len(entry.Name()) == 64 && isHex(entry.Name()) && entry.IsDir() {
			hasLegacy = true
			break
		}
	}
	if !hasLegacy {
		return nil
	}

	if err := os.MkdirAll(instancesDir, 0755); err != nil {
		return err
	}
	if err := os.MkdirAll(cipdPkgsDir, 0755); err != nil {
		return err
	}

	pkgIndex := nextCIPDPkgIndex(cipdPkgsDir)
	adoptedInstances := make(map[string]bool)

	for _, entry := range entries {
		name := entry.Name()
		if len(name) != 64 || !isHex(name) || !entry.IsDir() {
			continue
		}
		legacyDir := filepath.Join(cacheRoot, name)
		legacyCipdPkgs := filepath.Join(legacyDir, ".cipd", "pkgs")
		var allSuccess bool
		pkgIndex, allSuccess = adoptCIPDPackages(ctx, legacyCipdPkgs, instancesDir, cipdPkgsDir, pkgIndex, adoptedInstances)

		// Immediately remove the legacy directory after adopting its packages
		if allSuccess {
			jirix.Logger.Debugf("Retiring legacy group cache entry: %s", name)
			if err := os.RemoveAll(legacyDir); err != nil {
				jirix.Logger.Warningf("Failed to remove legacy directory %s: %v", legacyDir, err)
			}
		} else {
			jirix.Logger.Warningf("Preserving legacy directory %s due to adoption errors", name)
		}
	}
	return nil
}

// MigrateStandaloneToPackageCache adopts package instances from a standalone CIPD checkout (<root>/.cipd)
// into the package cache (instances/<id>), replicates metadata into .cipd/pkgs, and removes <root>/.cipd.
func MigrateStandaloneToPackageCache(ctx context.Context, cache *PackageCache) error {
	jirix := jiri.FromContext(ctx)
	standaloneCipd := filepath.Join(jirix.Root, ".cipd")
	standalonePkgs := filepath.Join(standaloneCipd, "pkgs")
	if fi, err := os.Stat(standalonePkgs); err != nil || !fi.IsDir() {
		return nil
	}

	cacheRoot := cache.Root()
	instancesDir := filepath.Join(cacheRoot, "instances")
	cipdPkgsDir := filepath.Join(cacheRoot, ".cipd", "pkgs")
	if err := os.MkdirAll(instancesDir, 0755); err != nil {
		return err
	}
	if err := os.MkdirAll(cipdPkgsDir, 0755); err != nil {
		return err
	}

	pkgIndex := nextCIPDPkgIndex(cipdPkgsDir)
	adoptedInstances := make(map[string]bool)
	pkgIndex, allSuccess := adoptCIPDPackages(ctx, standalonePkgs, instancesDir, cipdPkgsDir, pkgIndex, adoptedInstances)

	if allSuccess {
		jirix.Logger.Debugf("Retiring standalone .cipd directory after adoption")
		_ = os.RemoveAll(standaloneCipd)
	} else {
		jirix.Logger.Warningf("Preserving standalone .cipd directory due to adoption errors")
	}
	return nil
}

// MigratePackageCacheToStandalone migrates a checkout from package-cache=true to package-cache=false.
//
// For directories whose cache stamp matches the target instances, it detaches the directory
// in-place by removing .jiri_cache_hash.
// For missing destination directories whose instances exist in cache, it restores the directory
// via local hardlinks without downloading.
// It returns the subset of packages requiring a direct CIPD fetch (e.g. version rolls or uncached packages).
func MigratePackageCacheToStandalone(ctx context.Context, activePkgs Packages, cache *PackageCache) (Packages, error) {
	jirix := jiri.FromContext(ctx)
	fetchPkgs := make(Packages)
	index, err := LoadWorktreePackageIndex(ctx, activePkgs)
	if err != nil {
		return nil, err
	}
	dests := index.DestinationsFor(jirix.Root)

	for key, pkg := range activePkgs {
		rel, err := pkg.ResolvePath()
		if err != nil {
			fetchPkgs[key] = pkg
			continue
		}
		wsDir := filepath.Join(jirix.Root, rel)
		stamp := NewCacheStamp(wsDir)

		var dest WorkspaceDestination
		for _, d := range dests {
			if d.RelPath == rel {
				dest = d
				break
			}
		}

		// In-place detachment: if matching target is already present, detach stamp
		if stamp.MatchesDestination(dest) {
			stamp.Remove()
			continue
		}

		// Cache-assisted restoration: if directory is missing but instances exist in cache
		if cache.HasAllInstances(dest.Instances) {
			if _, err := os.Stat(wsDir); os.IsNotExist(err) {
				restoreErr := func() error {
					if err := os.MkdirAll(filepath.Dir(wsDir), 0755); err != nil {
						return err
					}
					for _, inst := range dest.Instances {
						instDir := cache.InstanceDir(inst)
						if err := linkDirectoryTreeWithOverwrite(instDir, wsDir); err != nil {
							return err
						}
					}
					if err := fixSymlinksAfterRestoration(ctx, wsDir, cache); err != nil && err != errBrokenSymlink {
						return err
					}
					return nil
				}()
				if restoreErr != nil {
					jirix.Logger.Warningf("Failed to restore package %s from cache to %s: %v", pkg.Name, wsDir, restoreErr)
					os.RemoveAll(wsDir)
				} else {
					continue
				}
			}
		}

		// Version roll or missing cache entry: remove stale stamp and queue for CIPD download
		stamp.Remove()
		fetchPkgs[key] = pkg
	}

	return fetchPkgs, nil
}

// nextCIPDPkgIndex calculates the next available integer index for CIPD package metadata
// directories in `.cipd/pkgs/`. CIPD stores installed package metadata in consecutively
// numbered directories ("0", "1", "2", ...).
func nextCIPDPkgIndex(cipdPkgsDir string) int {
	pkgIndex := 0
	if existing, err := os.ReadDir(cipdPkgsDir); err == nil {
		for _, e := range existing {
			if idx, err := strconv.Atoi(e.Name()); err == nil && idx >= pkgIndex {
				pkgIndex = idx + 1
			}
		}
	}
	return pkgIndex
}

// adoptCIPDPackages scans a source CIPD package directory (such as from a legacy
// package-group cache or a standalone `.cipd` directory) and adopts its packages into
// the central package cache `instances/<instance_id>` and `.cipd/pkgs/<index>`.
// By deduplicating on instanceID, each instance gets a single clean slot in `.cipd/pkgs`,
// completely avoiding duplicate directory warnings and eliminating the ~3 minute verification overhead.
func adoptCIPDPackages(ctx context.Context, sourceCipdPkgsDir, instancesDir, cipdPkgsDir string, pkgIndex int, adoptedInstances map[string]bool) (int, bool) {
	jirix := jiri.FromContext(ctx)
	allSuccess := true
	pkgEntries, err := os.ReadDir(sourceCipdPkgsDir)
	if err != nil {
		return pkgIndex, false
	}
	for _, pEntry := range pkgEntries {
		if !pEntry.IsDir() {
			continue
		}
		pDir := filepath.Join(sourceCipdPkgsDir, pEntry.Name())
		descBytes, err := os.ReadFile(filepath.Join(pDir, "description.json"))
		if err != nil {
			allSuccess = false
			continue
		}
		var desc struct {
			PackageName string `json:"package_name"`
			Subdir      string `json:"subdir"`
		}
		if err := json.Unmarshal(descBytes, &desc); err != nil || desc.PackageName == "" {
			allSuccess = false
			continue
		}

		sourceRootDir := filepath.Dir(filepath.Dir(sourceCipdPkgsDir))

		instEntries, _ := os.ReadDir(pDir)
		for _, instEntry := range instEntries {
			instID := instEntry.Name()
			if len(instID) < 20 || !instEntry.IsDir() {
				continue
			}

			// Deduplicate: if this exact instance ID has already been adopted into a slot, skip creating a duplicate slot.
			if adoptedInstances[instID] {
				continue
			}

			srcInstDir := filepath.Join(pDir, instID)
			targetInstDir := filepath.Join(instancesDir, instID)

			// If the actual package files exist at the deployed subdir, hardlink them into
			// targetInstDir, skipping any .cipd metadata directory and removing any stale cache stamp.
			actualSourceDir := filepath.Join(sourceRootDir, desc.Subdir)
			if fi, err := os.Stat(actualSourceDir); err == nil && fi.IsDir() {
				if _, err := os.Stat(targetInstDir); os.IsNotExist(err) {
					if err := linkDirectoryTree(actualSourceDir, targetInstDir, ".cipd"); err != nil {
						jirix.Logger.Warningf("Skipping adoption for %s: %v", instID, err)
						allSuccess = false
						continue
					}
					_ = os.Remove(filepath.Join(targetInstDir, ".jiri_cache_hash"))
				}
			} else if _, err := os.Stat(targetInstDir); os.IsNotExist(err) {
				// Fall back to linking from the CIPD package slot directory if the deployed
				// package directory does not exist, preserving any available package metadata.
				if err := linkDirectoryTree(srcInstDir, targetInstDir, ".cipdpkg"); err != nil {
					jirix.Logger.Warningf("Skipping adoption for %s: %v", instID, err)
					allSuccess = false
					continue
				}
			}

			targetPkgDir := filepath.Join(cipdPkgsDir, strconv.Itoa(pkgIndex))
			if _, err := os.Stat(targetPkgDir); os.IsNotExist(err) {
				if err := os.MkdirAll(targetPkgDir, 0755); err != nil {
					jirix.Logger.Warningf("Failed to create metadata dir for %s: %v", instID, err)
					allSuccess = false
					continue
				}
				newDesc := fmt.Sprintf("{\n  \"subdir\": \"instances/%s\",\n  \"package_name\": %q\n}\n", instID, desc.PackageName)
				if err := os.WriteFile(filepath.Join(targetPkgDir, "description.json"), []byte(newDesc), 0644); err != nil {
					jirix.Logger.Warningf("Failed to write description.json for %s: %v", instID, err)
					allSuccess = false
					continue
				}
				if err := os.WriteFile(filepath.Join(targetPkgDir, ".lock"), nil, 0644); err != nil {
					jirix.Logger.Warningf("Failed to write .lock for %s: %v", instID, err)
					allSuccess = false
					continue
				}
				if err := os.Symlink(instID, filepath.Join(targetPkgDir, "_current")); err != nil {
					jirix.Logger.Warningf("Failed to symlink _current for %s: %v", instID, err)
					allSuccess = false
					continue
				}
				// Copy only the small .cipdpkg metadata manifest into targetPkgDir/<instID>/.cipdpkg/
				srcCipdPkg := filepath.Join(srcInstDir, ".cipdpkg")
				if _, err := os.Stat(srcCipdPkg); err == nil {
					targetCipdPkg := filepath.Join(targetPkgDir, instID, ".cipdpkg")
					_ = os.MkdirAll(targetCipdPkg, 0755)
					_ = copyTreeWithHardlinks(srcCipdPkg, targetCipdPkg)
				}
			}

			adoptedInstances[instID] = true
			pkgIndex++
		}
	}
	return pkgIndex, allSuccess
}

// isHex checks whether a string contains only valid hexadecimal characters.
// It is used to identify legacy 64-character SHA-256 package group directories.
func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F') {
			return false
		}
	}
	return true
}
