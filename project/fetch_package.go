// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cipd"
)

// FetchPackagePaths resolves one or more checkout-relative prebuilt paths
// (such as "prebuilt/third_party/jq/linux-x64/bin/jq" or
// "prebuilt/third_party/qemu/linux-x64") against the checkout's manifest and
// materializes the corresponding WorkspaceDestinations on demand.
//
// When opts.OutputDir is non-empty, opts.OutputDir acts as a checkout-mirror
// root and each matched destination is materialized at
// filepath.Join(opts.OutputDir, dest.RelPath) instead of inside checkout.Root.
func FetchPackagePaths(ctx context.Context, relPaths []string, fetchTimeout uint, opts PrebuiltProviderOptions) error {
	checkout := jiri.CheckoutFromContext(ctx)
	if checkout == nil || checkout.Root == "" {
		return fmt.Errorf("checkout root is required to fetch prebuilt packages")
	}
	if len(relPaths) == 0 {
		return fmt.Errorf("at least one prebuilt path is required")
	}
	if fetchTimeout == 0 {
		fetchTimeout = DefaultPackageTimeout
	}

	cleanedPaths := make([]string, 0, len(relPaths))
	seen := make(map[string]bool, len(relPaths))
	for _, p := range relPaths {
		cp := filepath.Clean(p)
		if !seen[cp] {
			seen[cp] = true
			cleanedPaths = append(cleanedPaths, cp)
		}
	}

	rawOutputDir := opts.OutputDir
	outputDir := strings.TrimSpace(rawOutputDir)
	if rawOutputDir != "" && outputDir == "" {
		return fmt.Errorf("invalid output directory %q: path must not be empty", rawOutputDir)
	}
	var extraProtected []string
	if outputDir != "" {
		if !filepath.IsAbs(outputDir) {
			absOut, err := filepath.Abs(outputDir)
			if err != nil {
				return fmt.Errorf("failed to resolve output directory %q: %w", outputDir, err)
			}
			outputDir = absOut
		}
		outputDir = filepath.Clean(outputDir)
		if cacheDir := checkout.PackageCacheDir(); cacheDir != "" {
			extraProtected = append(extraProtected, cacheDir)
		}
		if checkout.WorktreeParentRoot != "" {
			extraProtected = append(extraProtected,
				filepath.Join(checkout.WorktreeParentRoot, jiri.RootMetaDir),
				filepath.Join(checkout.WorktreeParentRoot, ".git"),
				filepath.Join(checkout.WorktreeParentRoot, "prebuilt"),
			)
		}
		if err := validateOverrideOutputDir(checkout.Root, outputDir, extraProtected...); err != nil {
			return err
		}
		if fi, err := os.Stat(outputDir); err == nil {
			if !fi.IsDir() {
				return fmt.Errorf("invalid output directory %q: path exists and is not a directory", rawOutputDir)
			}
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("invalid output directory %q: %w", rawOutputDir, err)
		} else if lfi, lErr := os.Lstat(outputDir); lErr == nil && lfi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("invalid output directory %q: dangling symlink", rawOutputDir)
		}
		opts.OutputDir = outputDir
	}

	targetRoot := checkout.Root
	if outputDir != "" {
		targetRoot = outputDir
	}

	matched, err := resolvePackagesForFetchPackage(ctx, checkout, targetRoot, cleanedPaths, outputDir == "")
	if err != nil {
		return err
	}
	subsetPkgs := matched.pkgs

	provider, err := NewPrebuiltProvider(checkout, opts, nil)
	if err != nil {
		return err
	}

	var isDestUpToDate func(WorkspaceDestination) bool
	if provider.Name() == "rbe-casfs" {
		isDestUpToDate = func(dest WorkspaceDestination) bool {
			return isRBECasfsDestinationUpToDate(checkout.Root, checkout.PrebuiltTTLRefresh, dest)
		}
	} else {
		cache := NewPackageCache(checkout.PackageCacheDir())
		isDestUpToDate = func(dest WorkspaceDestination) bool {
			return dest.IsUpToDate(checkout.Root, cache)
		}
	}
	areAllDestsUpToDate := func(dests []WorkspaceDestination) bool {
		if len(dests) == 0 {
			return false
		}
		for _, dest := range dests {
			if !isDestUpToDate(dest) {
				return false
			}
		}
		return true
	}

	hasInternal := false
	hasUnmaterialized := false
	for _, pkg := range subsetPkgs {
		if pkg.Internal {
			hasInternal = true
		}
		if !pkg.ShouldMaterializeInSource() {
			hasUnmaterialized = true
		}
	}
	needsACLFilter := false
	if hasInternal {
		cachedAccess, ok := readCachedInternalAccess(ctx)
		needsACLFilter = !ok || !cachedAccess
	}

	// Fast path: when an uncached CIPD ACL check would otherwise be required
	// and all matched packages have pinned instance IDs, check whether their
	// destinations are already materialized and up to date on disk so we can
	// skip the network RPC in FilterACL. Skip this fast path when an in-source
	// request includes materialize-in-source="false" packages so those are
	// always rejected (or ACL-filtered) rather than satisfied by stale files.
	if needsACLFilter && allPackagesPinned(subsetPkgs) && (outputDir != "" || !hasUnmaterialized) {
		candidateDests, destErr := collectDestsWithRequiredPaths(ctx, checkout.Root, subsetPkgs, cleanedPaths, outputDir, extraProtected)
		if destErr != nil && outputDir != "" {
			return destErr
		}
		if destErr == nil && areAllDestsUpToDate(candidateDests) {
			return finalizeUpToDateFetch(ctx, targetRoot, provider.Name(), opts.RBEClient, cleanedPaths, false, matched.skippedBuildOnlyByReq)
		}
	}

	filteredInternal := false
	if needsACLFilter {
		preCount := len(subsetPkgs)
		subsetPkgs, _, err = subsetPkgs.FilterACL(ctx)
		if err != nil {
			return err
		}
		filteredInternal = len(subsetPkgs) < preCount
	}
	if filteredInternal {
		for _, reqPath := range cleanedPaths {
			reqKeys := matched.keysByReq[reqPath]
			if len(reqKeys) == 0 {
				continue
			}
			anySurviving := false
			for _, k := range reqKeys {
				if _, ok := subsetPkgs[k]; ok {
					anySurviving = true
					break
				}
			}
			if !anySurviving {
				return fmt.Errorf("no prebuilt package destinations resolved for %q (internal package(s) were skipped due to lack of CIPD access; try running 'cipd auth-login')", reqPath)
			}
		}
	}

	if outputDir == "" {
		if unmatPkg, ok := firstUnmaterializedPackage(subsetPkgs); ok {
			relPath, err := unmatPkg.ResolvePath()
			if err != nil || relPath == "" {
				relPath = unmatPkg.Path
			}
			return fmt.Errorf("package %q at %q has materialize-in-source=\"false\"; use -output-dir to extract it outside the source tree", unmatPkg.Name, relPath)
		}
	}

	dests, err := collectDestsWithRequiredPaths(ctx, checkout.Root, subsetPkgs, cleanedPaths, outputDir, extraProtected)
	if err != nil {
		return err
	}
	if len(dests) == 0 {
		if filteredInternal {
			return fmt.Errorf("no prebuilt package destinations resolved for %v (internal package(s) were skipped due to lack of CIPD access; try running 'cipd auth-login')", cleanedPaths)
		}
		return fmt.Errorf("no prebuilt package destinations resolved for %v", cleanedPaths)
	}

	if areAllDestsUpToDate(dests) {
		return finalizeUpToDateFetch(ctx, targetRoot, provider.Name(), opts.RBEClient, cleanedPaths, filteredInternal, matched.skippedBuildOnlyByReq)
	}

	if err := provider.EnsureDestinations(ctx, checkout.Root, dests, fetchTimeout); err != nil {
		return err
	}

	return verifyRequiredPaths(targetRoot, cleanedPaths, true, filteredInternal, matched.skippedBuildOnlyByReq)
}

func finalizeUpToDateFetch(ctx context.Context, targetRoot, providerName string, rbeClient RBEClient, cleanedPaths []string, filteredInternal bool, skippedBuildOnly map[string]bool) error {
	if providerName == "rbe-casfs" {
		if abfsCacheDir := resolveABFSCacheDir(ctx, rbeClient); abfsCacheDir != "" {
			if err := ensureEmptyARIFile(abfsCacheDir); err != nil {
				return err
			}
		}
	}
	return verifyRequiredPaths(targetRoot, cleanedPaths, false, filteredInternal, skippedBuildOnly)
}

func verifyRequiredPaths(targetRoot string, cleanedPaths []string, afterFetch, filteredInternal bool, skippedBuildOnly map[string]bool) error {
	suffix := ""
	if afterFetch {
		suffix = " after fetching package(s)"
	}
	for _, reqPath := range cleanedPaths {
		if _, err := os.Stat(filepath.Join(targetRoot, reqPath)); err != nil {
			buildOnlySkipped := skippedBuildOnly[reqPath]
			switch {
			case filteredInternal && buildOnlySkipped:
				return fmt.Errorf("prebuilt path %q does not exist%s (internal package(s) were skipped due to lack of CIPD access, and a materialize-in-source=\"false\" package was skipped; try running 'cipd auth-login'): %w", reqPath, suffix, err)
			case filteredInternal:
				return fmt.Errorf("prebuilt path %q does not exist%s (internal package(s) were skipped due to lack of CIPD access; try running 'cipd auth-login'): %w", reqPath, suffix, err)
			case buildOnlySkipped:
				return fmt.Errorf("prebuilt path %q does not exist%s (a materialize-in-source=\"false\" package at this destination was skipped): %w", reqPath, suffix, err)
			default:
				return fmt.Errorf("prebuilt path %q does not exist%s: %w", reqPath, suffix, err)
			}
		}
	}
	return nil
}

func firstUnmaterializedPackage(pkgs Packages) (Package, bool) {
	var best Package
	found := false
	for _, pkg := range pkgs {
		if pkg.ShouldMaterializeInSource() {
			continue
		}
		if !found || cmp.Or(cmp.Compare(pkg.Path, best.Path), cmp.Compare(pkg.Name, best.Name)) < 0 {
			best = pkg
			found = true
		}
	}
	return best, found
}

func collectDestsWithRequiredPaths(ctx context.Context, wsRoot string, pkgs Packages, cleanedPaths []string, outputDir string, extraProtected []string) ([]WorkspaceDestination, error) {
	dests, err := collectWorkspaceDestinations(ctx, pkgs)
	if err != nil {
		return nil, err
	}
	sep := string(filepath.Separator)
	if outputDir != "" {
		for i := range dests {
			dests[i].OverrideAbsDir = filepath.Join(outputDir, filepath.Clean(dests[i].RelPath))
			if err := dests[i].validatePath(wsRoot, extraProtected...); err != nil {
				return nil, err
			}
		}
	}
	for _, reqPath := range cleanedPaths {
		bestIdx := -1
		bestLen := -1
		for i := range dests {
			cleanDest := filepath.Clean(dests[i].RelPath)
			if reqPath == cleanDest || strings.HasPrefix(reqPath, cleanDest+sep) {
				if len(cleanDest) > bestLen {
					bestLen = len(cleanDest)
					bestIdx = i
				}
			}
		}
		if bestIdx >= 0 {
			dests[bestIdx].RequiredRelPaths = append(dests[bestIdx].RequiredRelPaths, reqPath)
		}
	}
	return dests, nil
}

type fetchPackageMatch struct {
	pkgs                  Packages
	keysByReq             map[string][]PackageKey
	skippedBuildOnlyByReq map[string]bool
}

func resolvePackagesForFetchPackage(ctx context.Context, checkout *jiri.Checkout, targetRoot string, relPaths []string, inSourceMode bool) (fetchPackageMatch, error) {
	snapshotPath := checkout.UpdateHistoryLatestLink()
	if _, err := os.Stat(snapshotPath); err != nil && checkout.WorktreeParentRoot != "" {
		snapshotPath = filepath.Join(checkout.WorktreeParentRoot, jiri.RootMetaDir, "update_history", "latest")
	}
	manifestFile := checkout.JiriManifestFile()
	_, manifestStatErr := os.Stat(manifestFile)

	if _, err := os.Stat(snapshotPath); err == nil {
		m, err := ManifestFromFile(ctx, snapshotPath)
		if err != nil {
			return fetchPackageMatch{}, err
		}
		if m.Attributes == checkout.FetchingAttrs || manifestStatErr != nil {
			pkgs := make(Packages, len(m.Packages))
			for _, pkg := range m.Packages {
				pkg.ComputedAttributes = newAttributes(pkg.Attributes)
				pkg.Attributes = pkg.ComputedAttributes.String()
				pkgs[pkg.Key()] = pkg
			}
			if err := FilterOptionalProjectsPackages(ctx, checkout.FetchingAttrs, nil, pkgs); err != nil {
				return fetchPackageMatch{}, err
			}
			matched, matchErr := matchPackagesForPaths(targetRoot, pkgs, relPaths, inSourceMode)
			if matchErr == nil || manifestStatErr != nil {
				return matched, matchErr
			}
		}
	}

	if manifestStatErr != nil {
		return fetchPackageMatch{}, fmt.Errorf("cannot resolve prebuilt packages: neither %s nor %s exists", checkout.UpdateHistoryLatestLink(), manifestFile)
	}

	localProjects, err := LocalProjects(ctx, FastScan)
	if err != nil {
		return fetchPackageMatch{}, err
	}
	localManifestProjects, _ := getDefaultLocalManifestProjects(ctx)
	manifestProjects, _, pkgs, err := LoadManifestFile(ctx, manifestFile, localProjects, localManifestProjects)
	if err != nil {
		return fetchPackageMatch{}, err
	}
	if err := FilterOptionalProjectsPackages(ctx, checkout.FetchingAttrs, manifestProjects, pkgs); err != nil {
		return fetchPackageMatch{}, err
	}
	return matchPackagesForPaths(targetRoot, pkgs, relPaths, inSourceMode)
}

// matchPackagesForPaths matches each checkout-relative path in relPaths to one
// or more package destinations in pkgs. A package destination D matches a
// requested path P if:
//   - D is the most-specific (longest-path) destination enclosing P
//     (P == D or strings.HasPrefix(P, D+"/"))
//   - D is inside P (strings.HasPrefix(D, P+"/"), e.g. P is an umbrella
//     directory containing sub-package D)
//
// When inSourceMode is true and a matched request (umbrella descendants or a
// layered enclosing destination) includes both materialize-in-source="true"
// and materialize-in-source="false" packages, the materialize-in-source="false"
// packages are skipped. Requests that match only materialize-in-source="false"
// packages are preserved so FetchPackagePaths can run FilterACL and return
// either a CIPD auth error or the materialize-in-source="false" error.
//
// In addition, if any matched destination D has a nested child destination D'
// that is already materialized on disk under targetRoot, D' is included
// (excluding materialize-in-source="false" packages when inSourceMode is true)
// so that re-linking D in an earlier wave does not clobber D'.
func matchPackagesForPaths(targetRoot string, pkgs Packages, relPaths []string, inSourceMode bool) (fetchPackageMatch, error) {
	pkgsByDest := make(map[string][]Package)
	for _, pkg := range pkgs {
		plats, err := pkg.GetPlatforms()
		if err != nil {
			return fetchPackageMatch{}, err
		}
		if len(plats) > 0 && !slices.Contains(plats, cipd.CurrentPlatform) {
			continue
		}
		if strings.Contains(pkg.Name, "$") {
			expandedNames, err := cipd.ResolvePlatforms(pkg.Name, []cipd.Platform{cipd.CurrentPlatform})
			if err != nil {
				return fetchPackageMatch{}, err
			}
			if len(expandedNames) == 0 {
				continue
			}
		}
		resolvedPath, err := pkg.ResolvePath()
		if err != nil {
			return fetchPackageMatch{}, err
		}
		cleanDest := filepath.Clean(resolvedPath)
		pkgsByDest[cleanDest] = append(pkgsByDest[cleanDest], pkg)
	}

	sep := string(filepath.Separator)
	subset := make(Packages)
	keysByReq := make(map[string][]PackageKey, len(relPaths))
	skippedBuildOnlyByReq := make(map[string]bool)
	matchedDests := make(map[string]bool)
	for _, reqPath := range relPaths {
		cleanReq := filepath.Clean(reqPath)
		found := false
		bestEnclosing := ""
		var descendants []string
		for destRel := range pkgsByDest {
			if cleanReq == destRel || strings.HasPrefix(cleanReq, destRel+sep) {
				if len(destRel) > len(bestEnclosing) {
					bestEnclosing = destRel
				}
				found = true
			} else if strings.HasPrefix(destRel, cleanReq+sep) {
				descendants = append(descendants, destRel)
				found = true
			}
		}
		if !found {
			return fetchPackageMatch{}, fmt.Errorf("no prebuilt package found in manifest for path %q", reqPath)
		}

		candidateDests := descendants
		if bestEnclosing != "" {
			candidateDests = []string{bestEnclosing}
		}

		hasMaterialized := false
		if inSourceMode {
			for _, destRel := range candidateDests {
				for _, pkg := range pkgsByDest[destRel] {
					if pkg.ShouldMaterializeInSource() {
						hasMaterialized = true
						break
					}
				}
				if hasMaterialized {
					break
				}
			}
		}

		for _, destRel := range candidateDests {
			added := false
			for _, pkg := range pkgsByDest[destRel] {
				if inSourceMode && hasMaterialized && !pkg.ShouldMaterializeInSource() {
					skippedBuildOnlyByReq[cleanReq] = true
					continue
				}
				key := pkg.Key()
				subset[key] = pkg
				keysByReq[cleanReq] = append(keysByReq[cleanReq], key)
				added = true
			}
			if added && (!inSourceMode || hasMaterialized) {
				matchedDests[destRel] = true
			}
		}
	}

	// Include any nested child destination that already exists on disk under a
	// matched parent destination in targetRoot so wave-ordered linking preserves the child.
	for parentDest := range matchedDests {
		for candDest, candPkgs := range pkgsByDest {
			if !matchedDests[candDest] && strings.HasPrefix(candDest, parentDest+sep) {
				if !NewCacheStamp(filepath.Join(targetRoot, candDest)).Exists() {
					continue
				}
				for _, pkg := range candPkgs {
					if inSourceMode && !pkg.ShouldMaterializeInSource() {
						continue
					}
					subset[pkg.Key()] = pkg
				}
			}
		}
	}

	return fetchPackageMatch{
		pkgs:                  subset,
		keysByReq:             keysByReq,
		skippedBuildOnlyByReq: skippedBuildOnlyByReq,
	}, nil
}
