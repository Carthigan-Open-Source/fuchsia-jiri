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
	"sync"
	"sync/atomic"
	"time"

	"go.fuchsia.dev/jiri"
)

const defaultRBEDestinationConcurrency = 16

// PrebuiltProviderOptions configures PrebuiltProvider construction and execution.
type PrebuiltProviderOptions struct {
	RBEClient        RBEClient
	InstanceFetcher  InstanceFetcher
	FetchTimeout     uint
	SetXattr         func(path, attr string, data []byte) error
	FullCheckoutSync bool
	FullSyncPackages Packages
	OutputDir        string
}

// PrebuiltProvider abstracts the backend strategy used to materialize prebuilt
// package destinations into a Jiri workspace (native CIPD cache + hardlink
// forest vs. RBE CAS + local casfs virtualization).
type PrebuiltProvider interface {
	// Name returns the canonical provider name ("cipd" or "rbe-casfs").
	Name() string

	// EnsureDestinations materializes dests into wsRoot.
	EnsureDestinations(ctx context.Context, wsRoot string, dests []WorkspaceDestination, fetchTimeout uint) error
}

// CIPDPrebuiltProvider materializes prebuilt destinations using the local CIPD
// package cache (.jiri_root/packages/instances) and workspace hardlink forests.
type CIPDPrebuiltProvider struct {
	cache            *PackageCache
	worktreeIndex    *WorktreePackageIndex
	fullCheckoutSync bool
	fullSyncPackages Packages
	instanceFetcher  InstanceFetcher
}

// Name returns "cipd".
func (p *CIPDPrebuiltProvider) Name() string {
	return "cipd"
}

// EnsureDestinations acquires .cache.lock on the local CIPD package cache,
// synchronizes required CIPD instances, and links dests into wsRoot. When
// worktreeIndex or fullCheckoutSync is set (full checkout sync), it cleans
// legacy state and prunes unreferenced instances across all worktrees;
// otherwise (subset destination sync), it downloads only missing instances
// needed by out-of-date destinations in dests.
func (p *CIPDPrebuiltProvider) EnsureDestinations(ctx context.Context, wsRoot string, dests []WorkspaceDestination, fetchTimeout uint) error {
	isSubsetSync := p.worktreeIndex == nil && !p.fullCheckoutSync
	if isSubsetSync {
		allUpToDate := true
		for _, dest := range dests {
			if !dest.IsUpToDate(wsRoot, p.cache) {
				allUpToDate = false
				break
			}
		}
		if allUpToDate {
			return nil
		}
	}

	var (
		unlock func()
		err    error
	)
	if isSubsetSync {
		lockCtx := ctx
		var cancel context.CancelFunc
		if _, hasDeadline := ctx.Deadline(); !hasDeadline && fetchTimeout > 0 {
			lockCtx, cancel = context.WithTimeout(ctx, time.Duration(fetchTimeout)*time.Minute)
			defer cancel()
		}
		unlock, err = p.cache.LockWithContext(lockCtx)
	} else {
		unlock, err = p.cache.Lock()
	}
	if err != nil {
		return err
	}
	defer unlock()

	worktreeIndex := p.worktreeIndex
	if worktreeIndex == nil && p.fullCheckoutSync {
		worktreeIndex, err = LoadWorktreePackageIndex(ctx, p.fullSyncPackages)
		if err != nil {
			return err
		}
		if len(dests) == 0 {
			dests = worktreeIndex.DestinationsFor(wsRoot)
		}
	}

	if worktreeIndex != nil {
		// If the checkout or cache contains legacy unmigrated state (standalone .cipd,
		// legacy symlink destinations, legacy group cache entries, or a missing/outdated
		// cache format version), purge the legacy state and reset the package cache so
		// CIPD downloads clean instances from scratch.
		if err := cleanLegacyPackageState(wsRoot, p.cache, worktreeIndex); err != nil {
			return err
		}

		// Native CIPD Cache Synchronization & Pruning (package_cache.go)
		if len(worktreeIndex.Instances) > 0 {
			if err := p.cache.Sync(ctx, worktreeIndex.EnsureFile(), fetchTimeout); err != nil {
				return err
			}
		} else if p.fullCheckoutSync && len(dests) == 0 && (len(p.fullSyncPackages) > 0 || len(p.cache.InstalledInstances()) > 0) && p.cache.hasCachedData() {
			// When no worktree requires any cached instances (e.g., all packages
			// are materialize-in-source="false" and previously cached instances
			// have rolled or been removed), prune stale cached instances while
			// preserving .cache.lock and the format version file.
			if err := p.cache.reset(); err != nil {
				return err
			}
		}
	} else {
		var validatedOutOfDateOverrideAncestors []string
		for _, wave := range PartitionDestinationsByAncestry(dests) {
			for _, dest := range wave {
				if err := dest.validatePath(wsRoot, p.cache.Root()); err != nil {
					return fmt.Errorf("failed to validate destination %s: %w", dest.RelPath, err)
				}
				if dest.OverrideAbsDir != "" && !dest.IsUpToDate(wsRoot, p.cache) {
					destDir := dest.AbsDir(wsRoot)
					underValidatedAncestor := false
					for _, anc := range validatedOutOfDateOverrideAncestors {
						if isStrictAncestor(anc, destDir) {
							underValidatedAncestor = true
							break
						}
					}
					if !underValidatedAncestor {
						if err := checkSafeToCleanOverrideDir(destDir, dest.RelPath); err != nil {
							return fmt.Errorf("failed to link destination %s: %w", dest.RelPath, err)
						}
					}
					validatedOutOfDateOverrideAncestors = append(validatedOutOfDateOverrideAncestors, destDir)
				}
			}
		}
		var missing []PackageCacheInstance
		seenMissing := make(map[string]bool)
		for _, dest := range dests {
			if dest.IsUpToDate(wsRoot, p.cache) {
				continue
			}
			for _, inst := range dest.Instances {
				if !p.cache.InstanceExists(inst) && !seenMissing[inst.InstanceID] {
					seenMissing[inst.InstanceID] = true
					missing = append(missing, inst)
				}
			}
		}
		if len(missing) > 0 {
			if err := p.cache.syncMissingInstances(ctx, missing, fetchTimeout, p.instanceFetcher); err != nil {
				return err
			}
		}
	}

	// Workspace Hardlink Forest Construction (workspace_destination.go)
	for _, wave := range PartitionDestinationsByAncestry(dests) {
		for _, dest := range wave {
			if err := dest.Link(ctx, wsRoot, p.cache); err != nil {
				return fmt.Errorf("failed to link destination %s: %w", dest.RelPath, err)
			}
		}
	}
	return nil
}

// ABFSRBEPrebuiltProvider materializes prebuilt destinations via abfs-maps and
// RBE CAS ("rbe-casfs"), creating zero-byte inodes with casfs.ari_size extended
// attributes and never touching .jiri_root/packages.
type ABFSRBEPrebuiltProvider struct {
	rbeClient       RBEClient
	instanceFetcher InstanceFetcher
	ttlRefresh      time.Duration
	setXattr        func(path, attr string, data []byte) error
}

// Name returns "rbe-casfs".
func (p *ABFSRBEPrebuiltProvider) Name() string {
	return "rbe-casfs"
}

// PartitionDestinationsByAncestry groups dests into ordered waves such that if
// destination A's path is an ancestor directory of destination B's path
// (e.g. "prebuilt/parent" and "prebuilt/parent/child"), A is placed in an
// earlier wave than B. Within each wave, no destination is an ancestor of
// another destination, so all destinations in a wave can be materialized
// concurrently without parent os.RemoveAll calls racing with child directories.
func PartitionDestinationsByAncestry(dests []WorkspaceDestination) [][]WorkspaceDestination {
	if len(dests) == 0 {
		return nil
	}
	sorted := slices.Clone(dests)
	slices.SortFunc(sorted, func(a, b WorkspaceDestination) int {
		ca := filepath.Clean(a.RelPath)
		cb := filepath.Clean(b.RelPath)
		if len(ca) != len(cb) {
			return cmp.Compare(len(ca), len(cb))
		}
		return cmp.Compare(ca, cb)
	})

	waveIdx := make([]int, len(sorted))
	maxWave := 0
	sep := string(filepath.Separator)
	for i := range sorted {
		ci := filepath.Clean(sorted[i].RelPath)
		w := 0
		for j := range i {
			cj := filepath.Clean(sorted[j].RelPath)
			if ci == cj || strings.HasPrefix(ci, cj+sep) {
				if waveIdx[j]+1 > w {
					w = waveIdx[j] + 1
				}
			}
		}
		waveIdx[i] = w
		if w > maxWave {
			maxWave = w
		}
	}

	waves := make([][]WorkspaceDestination, maxWave+1)
	for i, d := range sorted {
		waves[waveIdx[i]] = append(waves[waveIdx[i]], d)
	}
	return waves
}

// EnsureDestinations materializes dests into wsRoot via RBE CAS and casfs virtualization,
// executing independent destinations concurrently in ancestry-ordered waves.
func (p *ABFSRBEPrebuiltProvider) EnsureDestinations(ctx context.Context, wsRoot string, dests []WorkspaceDestination, fetchTimeout uint) error {
	abfsCacheDir := resolveABFSCacheDir(ctx, p.rbeClient)
	if abfsCacheDir != "" {
		sweepStaleRBECIPDTempDirs(abfsCacheDir, staleRBECIPDTempDirMaxAge)
		if err := ensureEmptyARIFile(abfsCacheDir); err != nil {
			return err
		}
	}
	for _, wave := range PartitionDestinationsByAncestry(dests) {
		if len(wave) == 1 {
			dest := wave[0]
			if _, _, err := EnsureDestinationViaRBE(ctx, wsRoot, dest, p.rbeClient, p.instanceFetcher, p.setXattr, fetchTimeout, p.ttlRefresh); err != nil {
				return fmt.Errorf("failed to ensure destination %s via rbe-casfs: %w", dest.RelPath, err)
			}
			continue
		}

		waveCtx, cancel := context.WithCancel(ctx)
		numWorkers := min(len(wave), defaultRBEDestinationConcurrency)
		var (
			nextIdx  atomic.Int64
			errOnce  sync.Once
			firstErr error
			wg       sync.WaitGroup
		)
		for range numWorkers {
			wg.Go(func() {
				for {
					idx := int(nextIdx.Add(1) - 1)
					if idx >= len(wave) || waveCtx.Err() != nil {
						return
					}
					dest := wave[idx]
					if _, _, err := EnsureDestinationViaRBE(waveCtx, wsRoot, dest, p.rbeClient, p.instanceFetcher, p.setXattr, fetchTimeout, p.ttlRefresh); err != nil {
						errOnce.Do(func() {
							firstErr = fmt.Errorf("failed to ensure destination %s via rbe-casfs: %w", dest.RelPath, err)
							cancel()
						})
						return
					}
				}
			})
		}
		wg.Wait()
		cancel()
		if firstErr != nil {
			return firstErr
		}
	}
	return nil
}

// NewPrebuiltProvider constructs the PrebuiltProvider configured by checkout and opts.
// Only "cipd" (default) and "rbe-casfs" are valid provider names.
func NewPrebuiltProvider(checkout *jiri.Checkout, opts PrebuiltProviderOptions, worktreeIndex *WorktreePackageIndex) (PrebuiltProvider, error) {
	providerName := "cipd"
	if checkout != nil && checkout.PrebuiltProvider != "" {
		providerName = checkout.PrebuiltProvider
	}
	if strings.TrimSpace(opts.OutputDir) != "" && providerName == "rbe-casfs" {
		// -output-dir extracts standalone physical files outside the checkout
		// source tree (e.g., into a Bazel or GN output directory on local disk
		// or tmpfs where casfs.ari_size virtual inodes are unsupported).
		providerName = "cipd"
	}

	switch providerName {
	case "cipd":
		var cacheDir string
		if checkout != nil {
			cacheDir = checkout.PackageCacheDir()
		}
		return &CIPDPrebuiltProvider{
			cache:            NewPackageCache(cacheDir),
			worktreeIndex:    worktreeIndex,
			fullCheckoutSync: opts.FullCheckoutSync,
			fullSyncPackages: opts.FullSyncPackages,
			instanceFetcher:  opts.InstanceFetcher,
		}, nil
	case "rbe-casfs":
		rbeClient := opts.RBEClient
		if rbeClient == nil {
			var err error
			rbeClient, err = NewRBEClientForCheckout(checkout)
			if err != nil {
				return nil, err
			}
		}
		ttlRefresh := jiri.DefaultPrebuiltTTLRefresh
		if checkout != nil && checkout.PrebuiltTTLRefresh > 0 {
			ttlRefresh = checkout.PrebuiltTTLRefresh
		}
		return &ABFSRBEPrebuiltProvider{
			rbeClient:       rbeClient,
			instanceFetcher: opts.InstanceFetcher,
			ttlRefresh:      ttlRefresh,
			setXattr:        opts.SetXattr,
		}, nil
	default:
		return nil, fmt.Errorf("'prebuilt-provider' should be one of cipd or rbe-casfs (got %q)", providerName)
	}
}

func isRBECasfsDestinationUpToDate(wsRoot string, ttlRefresh time.Duration, dest WorkspaceDestination) bool {
	if len(dest.Instances) == 0 {
		return false
	}
	destDir := dest.AbsDir(wsRoot)
	fi, err := os.Lstat(destDir)
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return false
	}
	if !dest.hasRequiredPaths(wsRoot) {
		return false
	}
	stamp := dest.Stamp(wsRoot)
	if !stamp.MatchesDestinationMode(dest, true) {
		return false
	}
	if ttlRefresh <= 0 {
		ttlRefresh = jiri.DefaultPrebuiltTTLRefresh
	}
	return !stamp.NeedsTTLRefresh(ttlRefresh, time.Now())
}

func areAllRBECasfsDestinationsUpToDate(wsRoot string, ttlRefresh time.Duration, dests []WorkspaceDestination) bool {
	if len(dests) == 0 {
		return false
	}
	if ttlRefresh <= 0 {
		ttlRefresh = jiri.DefaultPrebuiltTTLRefresh
	}
	for _, dest := range dests {
		if !isRBECasfsDestinationUpToDate(wsRoot, ttlRefresh, dest) {
			return false
		}
	}
	return true
}
