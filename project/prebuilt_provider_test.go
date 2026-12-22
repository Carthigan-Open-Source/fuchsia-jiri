// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/jiritest/xtest"
	"go.fuchsia.dev/jiri/project"
)

func TestPrebuiltProvider_InterfaceAndImplementors(t *testing.T) {
	mockEnv := startMockRBECasfsEnv(t)
	restoreEndpoint := project.SetPrebuiltTreeIndexEndpointForTest(mockEnv.gcsEndpoint)
	t.Cleanup(restoreEndpoint)

	inst := project.PackageCacheInstance{
		Name:       "fuchsia/third_party/jq/linux-amd64",
		Version:    "git_revision:jq1",
		InstanceID: "iid-jq-provider-000000000000000000000001",
	}
	dest := project.WorkspaceDestination{
		RelPath:   filepath.Join("prebuilt", "third_party", "jq", "linux-x64"),
		Instances: []project.PackageCacheInstance{inst},
	}
	jqPayload := []byte("#!/bin/sh\necho jq-provider-test\n")
	jqDigest := project.DigestBytes(jqPayload)
	mockEnv.addIndexEntry(inst.Name, inst.InstanceID, &project.RBETree{
		RBEInstance: "projects/test-rbe/instances/default",
		Root: project.RBEDirectory{
			Directories: []project.RBEDirectory{{
				Name: "bin",
				Files: []project.RBEFileNode{{
					Name:         "jq",
					Digest:       jqDigest,
					IsExecutable: true,
				}},
			}},
		},
	})

	t.Run("unset prebuilt_tree_index selects plain CIPD without erroring", func(t *testing.T) {
		ctx := xtest.NewContext(t)
		checkout := jiri.CheckoutFromContext(ctx)
		provider, err := project.NewPrebuiltProvider(checkout, project.PrebuiltProviderOptions{}, nil)
		if err != nil {
			t.Fatalf("NewPrebuiltProvider(unset prebuilt_tree_index) failed: %v", err)
		}
		if provider.Name() != "cipd" {
			t.Errorf("provider.Name() = %q, want %q", provider.Name(), "cipd")
		}
	})

	t.Run("CIPDPrebuiltProvider subset destination sync and full-tree sync", func(t *testing.T) {
		ctx := xtest.NewContext(t)
		checkout := jiri.CheckoutFromContext(ctx)
		cache := project.NewPackageCache(checkout.PackageCacheDir())

		instDir := cache.InstanceDir(inst)
		if err := os.MkdirAll(filepath.Join(instDir, "bin"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(instDir, "bin", "jq"), jqPayload, 0755); err != nil {
			t.Fatal(err)
		}

		// 1. Subset destination sync (worktreeIndex == nil).
		providerSubset, err := project.NewPrebuiltProvider(checkout, project.PrebuiltProviderOptions{}, nil)
		if err != nil {
			t.Fatalf("NewPrebuiltProvider(cipd, nil) failed: %v", err)
		}
		if providerSubset.Name() != "cipd" {
			t.Errorf("providerSubset.Name() = %q, want %q", providerSubset.Name(), "cipd")
		}
		if err := providerSubset.EnsureDestinations(ctx, checkout.Root, []project.WorkspaceDestination{dest}, 5); err != nil {
			t.Fatalf("CIPDPrebuiltProvider(subset).EnsureDestinations failed: %v", err)
		}

		got, err := os.ReadFile(filepath.Join(dest.AbsDir(checkout.Root), "bin", "jq"))
		if err != nil || string(got) != string(jqPayload) {
			t.Errorf("CIPDPrebuiltProvider(subset) bin/jq = %q (err=%v), want %q", string(got), err, string(jqPayload))
		}

		// 2. Full-tree sync (worktreeIndex != nil with empty Instances to avoid spawning real cipd ensure).
		if err := os.RemoveAll(dest.AbsDir(checkout.Root)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cache.Root(), project.PackageCacheFormatVersionFileName), []byte("2\n"), 0644); err != nil {
			t.Fatal(err)
		}
		wtIndex := &project.WorktreePackageIndex{
			DestinationsByWorkspace: map[string][]project.WorkspaceDestination{
				checkout.Root: {dest},
			},
		}
		providerFull, err := project.NewPrebuiltProvider(checkout, project.PrebuiltProviderOptions{}, wtIndex)
		if err != nil {
			t.Fatalf("NewPrebuiltProvider(cipd, wtIndex) failed: %v", err)
		}
		if err := providerFull.EnsureDestinations(ctx, checkout.Root, []project.WorkspaceDestination{dest}, 5); err != nil {
			t.Fatalf("CIPDPrebuiltProvider(full).EnsureDestinations failed: %v", err)
		}
		gotFull, err := os.ReadFile(filepath.Join(dest.AbsDir(checkout.Root), "bin", "jq"))
		if err != nil || string(gotFull) != string(jqPayload) {
			t.Errorf("CIPDPrebuiltProvider(full) bin/jq = %q (err=%v), want %q", string(gotFull), err, string(jqPayload))
		}

		// 3. Parent-child ordering safety in CIPDPrebuiltProvider: child destination listed BEFORE parent destination.
		parentInst := project.PackageCacheInstance{
			Name:       "fuchsia/tools/cipd_parent/linux-amd64",
			Version:    "v1",
			InstanceID: "iid-cipd-parent-000000000000000000000001",
		}
		childInst := project.PackageCacheInstance{
			Name:       "fuchsia/tools/cipd_child/linux-amd64",
			Version:    "v1",
			InstanceID: "iid-cipd-child-0000000000000000000000001",
		}
		for _, pair := range []struct {
			inst project.PackageCacheInstance
			file string
		}{
			{parentInst, "parent.txt"},
			{childInst, "child.txt"},
		} {
			d := cache.InstanceDir(pair.inst)
			if err := os.MkdirAll(d, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, pair.file), []byte(pair.file), 0644); err != nil {
				t.Fatal(err)
			}
		}
		parentDest := project.WorkspaceDestination{
			RelPath:   filepath.Join("prebuilt", "cipd_parent"),
			Instances: []project.PackageCacheInstance{parentInst},
		}
		childDest := project.WorkspaceDestination{
			RelPath:   filepath.Join("prebuilt", "cipd_parent", "child"),
			Instances: []project.PackageCacheInstance{childInst},
		}
		if err := providerSubset.EnsureDestinations(ctx, checkout.Root, []project.WorkspaceDestination{childDest, parentDest}, 5); err != nil {
			t.Fatalf("CIPDPrebuiltProvider child-before-parent EnsureDestinations failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(childDest.AbsDir(checkout.Root), "child.txt")); err != nil {
			t.Errorf("expected child destination file child.txt to survive when child precedes parent in CIPDPrebuiltProvider, got: %v", err)
		}

		// 4. RequiredRelPaths detects a missing file or dangling symlink inside a stamped destination,
		// and re-linking the parent preserves nested stamped child destinations without overwriting them.
		parentChildCollisionDir := filepath.Join(cache.InstanceDir(parentInst), "child")
		if err := os.MkdirAll(parentChildCollisionDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(parentChildCollisionDir, "child.txt"), []byte("parent-clobber"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("parent.txt", filepath.Join(cache.InstanceDir(parentInst), "parent_link.txt")); err != nil {
			t.Fatal(err)
		}
		parentTxtRel := filepath.Join(parentDest.RelPath, "parent.txt")
		parentLinkRel := filepath.Join(parentDest.RelPath, "parent_link.txt")
		if err := os.Remove(filepath.Join(checkout.Root, parentTxtRel)); err != nil {
			t.Fatal(err)
		}
		parentWithReq := parentDest
		parentWithReq.RequiredRelPaths = []string{parentTxtRel, parentLinkRel}
		if parentWithReq.IsUpToDate(checkout.Root, cache) {
			t.Fatalf("expected IsUpToDate to return false when RequiredRelPaths entry %s is missing", parentTxtRel)
		}
		if err := parentWithReq.Link(ctx, checkout.Root, cache); err != nil {
			t.Fatalf("parentWithReq.Link failed: %v", err)
		}
		if !parentWithReq.IsUpToDate(checkout.Root, cache) {
			t.Errorf("expected IsUpToDate to return true after re-linking parentWithReq")
		}
		if err := os.Remove(filepath.Join(checkout.Root, parentTxtRel)); err != nil {
			t.Fatal(err)
		}
		parentOnlyLinkReq := parentDest
		parentOnlyLinkReq.RequiredRelPaths = []string{parentLinkRel}
		if parentOnlyLinkReq.IsUpToDate(checkout.Root, cache) {
			t.Fatalf("expected IsUpToDate to return false when RequiredRelPaths entry %s is a dangling symlink", parentLinkRel)
		}
		if err := parentOnlyLinkReq.Link(ctx, checkout.Root, cache); err != nil {
			t.Fatalf("parentOnlyLinkReq.Link failed: %v", err)
		}
		gotChildBytes, err := os.ReadFile(filepath.Join(childDest.AbsDir(checkout.Root), "child.txt"))
		if err != nil || string(gotChildBytes) != "child.txt" {
			t.Errorf("expected nested child destination file child.txt to be preserved without parent overwrite, got %q (err=%v)", string(gotChildBytes), err)
		}
		existingOutsideRel := filepath.Join(dest.RelPath, "bin", "jq")
		parentBadReq := parentDest
		parentBadReq.RequiredRelPaths = []string{existingOutsideRel}
		if err := parentBadReq.Link(ctx, checkout.Root, cache); err == nil || !strings.Contains(err.Error(), "is not under destination") {
			t.Errorf("expected error for RequiredRelPaths outside destination even when up-to-date, got: %v", err)
		}

		// 5. AcquireCacheLockWithContext waits for lock release across concurrent callers,
		// and distinguishes between context.DeadlineExceeded and context.Canceled.
		unlock, err := project.AcquireCacheLock(cache.Root())
		if err != nil {
			t.Fatal(err)
		}
		expiredCtx, cancel := context.WithTimeout(ctx, 15*time.Millisecond)
		_, timeoutErr := project.AcquireCacheLockWithContext(expiredCtx, cache.Root())
		cancel()
		if !errors.Is(timeoutErr, context.DeadlineExceeded) || !strings.Contains(timeoutErr.Error(), "timed out waiting for package cache lock") {
			t.Fatalf("expected wrapped context.DeadlineExceeded when lock is held, got: %v", timeoutErr)
		}
		canceledCtx, cancelNow := context.WithCancel(ctx)
		cancelNow()
		if _, cancelErr := project.AcquireCacheLockWithContext(canceledCtx, cache.Root()); !errors.Is(cancelErr, context.Canceled) || !strings.Contains(cancelErr.Error(), "canceled while waiting for package cache lock") {
			t.Fatalf("expected wrapped context.Canceled when context is canceled, got: %v", cancelErr)
		}
		released := make(chan struct{})
		go func() {
			time.Sleep(30 * time.Millisecond)
			unlock()
			unlock()
			close(released)
		}()
		unlockWait, err := project.AcquireCacheLockWithContext(ctx, cache.Root())
		<-released
		if err != nil {
			t.Fatalf("AcquireCacheLockWithContext failed: %v", err)
		}
		unlockWait()

		// 6. PackageCache.InstalledInstances and BuildSubsetEnsureFile.
		desc0Dir := filepath.Join(cache.Root(), ".cipd", "pkgs", "0")
		desc1Dir := filepath.Join(cache.Root(), ".cipd", "pkgs", "1")
		desc2Dir := filepath.Join(cache.Root(), ".cipd", "pkgs", "2")
		for _, d := range []string{desc0Dir, desc1Dir, desc2Dir} {
			if err := os.MkdirAll(d, 0755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(desc0Dir, "description.json"), []byte(fmt.Sprintf(`{"subdir":"instances/%s","package_name":%q}`, inst.InstanceID, inst.Name)), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(desc1Dir, "description.json"), []byte(`{"subdir":"instances/missing-instance-id","package_name":"fuchsia/tools/missing"}`), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(desc2Dir, "description.json"), []byte(`{"subdir":"instances/nested/bad","package_name":"fuchsia/tools/bad"}`), 0644); err != nil {
			t.Fatal(err)
		}
		installed := cache.InstalledInstances()
		if len(installed) != 1 || installed[0].InstanceID != inst.InstanceID || installed[0].Name != inst.Name {
			t.Errorf("InstalledInstances() = %+v, want [%+v]", installed, inst)
		}
		subsetEnsure := cache.BuildSubsetEnsureFile([]project.PackageCacheInstance{inst, parentInst})
		if gotInstances := subsetEnsure.Instances(); len(gotInstances) != 2 {
			t.Errorf("BuildSubsetEnsureFile Instances() len = %d, want 2 (got %+v)", len(gotInstances), gotInstances)
		}
		if err := cache.SyncSubset(ctx, nil, 5); err != nil {
			t.Errorf("SyncSubset(nil) failed: %v", err)
		}

		// 7. Subset sync with InstanceFetcher writes format version only when cache was initially empty.
		unmigratedCtx := xtest.NewContext(t)
		unmigratedCheckout := jiri.CheckoutFromContext(unmigratedCtx)
		unmigratedCache := project.NewPackageCache(unmigratedCheckout.PackageCacheDir())
		if err := os.MkdirAll(filepath.Join(unmigratedCache.Root(), "legacy_entry"), 0755); err != nil {
			t.Fatal(err)
		}
		unmigratedProvider, err := project.NewPrebuiltProvider(unmigratedCheckout, project.PrebuiltProviderOptions{
			InstanceFetcher: func(_ context.Context, _ project.PackageCacheInstance, destDir string, _ uint) error {
				if err := os.MkdirAll(filepath.Join(destDir, "bin"), 0755); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(destDir, "bin", "jq"), jqPayload, 0755)
			},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := unmigratedProvider.EnsureDestinations(unmigratedCtx, unmigratedCheckout.Root, []project.WorkspaceDestination{dest}, 5); err != nil {
			t.Fatalf("unmigratedProvider.EnsureDestinations failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(unmigratedCache.Root(), project.PackageCacheFormatVersionFileName)); !os.IsNotExist(err) {
			t.Errorf("expected unmigrated cache not to be stamped with format version during subset sync, got err=%v", err)
		}
	})

	t.Run("ABFSRBEPrebuiltProvider index hit virtualizes without PackageCache and misses fall back to CIPD", func(t *testing.T) {
		ctx := xtest.NewContext(t)
		checkout := jiri.CheckoutFromContext(ctx)
		checkout.PrebuiltTreeIndex = mockEnv.indexURL
		checkout.ABFSCacheDir = mockEnv.abfsCacheDir

		// 1. Index hit: auto-discovers RBEInstance/RBERemote from /read-config, never calls InstanceFetcher,
		// never creates .jiri_root/packages, writes 0-byte virtual stubs.
		casfsProvider, err := project.NewPrebuiltProvider(checkout, project.PrebuiltProviderOptions{
			InstanceFetcher: func(_ context.Context, _ project.PackageCacheInstance, _ string, _ uint) error {
				return fmt.Errorf("InstanceFetcher must not be called on prebuilt tree index hit")
			},
		}, nil)
		if err != nil {
			t.Fatalf("NewPrebuiltProvider(prebuilt_tree_index) failed: %v", err)
		}
		if casfsProvider.Name() != "rbe-casfs" {
			t.Errorf("casfsProvider.Name() = %q, want %q", casfsProvider.Name(), "rbe-casfs")
		}
		if err := casfsProvider.EnsureDestinations(ctx, checkout.Root, []project.WorkspaceDestination{dest}, 5); err != nil {
			t.Fatalf("casfsProvider.EnsureDestinations failed: %v", err)
		}
		if _, err := os.Stat(checkout.PackageCacheDir()); !os.IsNotExist(err) {
			t.Errorf("expected .jiri_root/packages (%s) not to be created on index hit, got err=%v", checkout.PackageCacheDir(), err)
		}
		fi, err := os.Lstat(filepath.Join(dest.AbsDir(checkout.Root), "bin", "jq"))
		if err != nil {
			t.Fatalf("bin/jq missing: %v", err)
		}
		if fi.Size() != 0 {
			t.Errorf("bin/jq physical size = %d, want 0", fi.Size())
		}
		stamp, err := dest.Stamp(checkout.Root).ReadData()
		if err != nil {
			t.Fatalf("ReadData failed: %v", err)
		}
		wantARI := fmt.Sprintf("rbe:%s:%d:%d", jqDigest.Hash, jqDigest.SizeBytes, jqDigest.SizeBytes)
		if gotARI := stamp.CasfsARIs[filepath.Join("bin", "jq")]; gotARI != wantARI {
			t.Errorf("CasfsARIs[bin/jq] = %q, want %q", gotARI, wantARI)
		}

		// 2. RequiredRelPaths recovery: deleting bin/jq inside a stamped virtual destination
		// re-materializes it from the index without invoking InstanceFetcher.
		jqRelPath := filepath.Join(dest.RelPath, "bin", "jq")
		if err := os.Remove(filepath.Join(checkout.Root, jqRelPath)); err != nil {
			t.Fatal(err)
		}
		destWithReq := dest
		destWithReq.RequiredRelPaths = []string{jqRelPath}
		if err := casfsProvider.EnsureDestinations(ctx, checkout.Root, []project.WorkspaceDestination{destWithReq}, 5); err != nil {
			t.Fatalf("casfsProvider.EnsureDestinations(RequiredRelPaths) failed: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(checkout.Root, jqRelPath)); err != nil {
			t.Errorf("expected RequiredRelPaths entry %s to be re-materialized on index hit, got: %v", jqRelPath, err)
		}

		// 3. Index miss falls back to plain physical CIPD materialization (Virtualized=false).
		missInst := project.PackageCacheInstance{
			Name:       "fuchsia/third_party/unindexed/linux-amd64",
			Version:    "v1",
			InstanceID: "iid-unindexed-000000000000000000000000001",
		}
		missDest := project.WorkspaceDestination{
			RelPath:   filepath.Join("prebuilt", "third_party", "unindexed"),
			Instances: []project.PackageCacheInstance{missInst},
		}
		var missFetches atomic.Int32
		missProvider, err := project.NewPrebuiltProvider(checkout, project.PrebuiltProviderOptions{
			InstanceFetcher: func(_ context.Context, _ project.PackageCacheInstance, destDir string, _ uint) error {
				missFetches.Add(1)
				return os.WriteFile(filepath.Join(destDir, "tool"), []byte("physical-tool"), 0755)
			},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := missProvider.EnsureDestinations(ctx, checkout.Root, []project.WorkspaceDestination{missDest}, 5); err != nil {
			t.Fatalf("missProvider.EnsureDestinations failed: %v", err)
		}
		if got := missFetches.Load(); got != 1 {
			t.Errorf("expected 1 CIPD fallback fetch on index miss, got %d", got)
		}
		gotBytes, err := os.ReadFile(filepath.Join(missDest.AbsDir(checkout.Root), "tool"))
		if err != nil || string(gotBytes) != "physical-tool" {
			t.Errorf("unindexed tool = %q (err=%v), want physical-tool", string(gotBytes), err)
		}
		if !missDest.Stamp(checkout.Root).MatchesDestinationMode(missDest, false) {
			t.Errorf("expected Virtualized=false stamp for index-miss destination")
		}
	})

	t.Run("ABFSRBEPrebuiltProvider concurrent waves and parent-child safety", func(t *testing.T) {
		ctx := xtest.NewContext(t)
		checkout := jiri.CheckoutFromContext(ctx)
		checkout.PrebuiltTreeIndex = mockEnv.indexURL
		checkout.ABFSCacheDir = mockEnv.abfsCacheDir

		dests := []project.WorkspaceDestination{
			{
				RelPath: filepath.Join("prebuilt", "parent", "child"),
				Instances: []project.PackageCacheInstance{{
					Name:       "fuchsia/tools/child/linux-amd64",
					InstanceID: "iid-child-000000000000000000000000000001",
				}},
			},
			{
				RelPath: filepath.Join("prebuilt", "parent"),
				Instances: []project.PackageCacheInstance{{
					Name:       "fuchsia/tools/parent/linux-amd64",
					InstanceID: "iid-parent-00000000000000000000000000001",
				}},
			},
			{
				RelPath: filepath.Join("prebuilt", "par1"),
				Instances: []project.PackageCacheInstance{{
					Name:       "fuchsia/tools/par1/linux-amd64",
					InstanceID: "iid-par1-0000000000000000000000000000001",
				}},
			},
			{
				RelPath: filepath.Join("prebuilt", "par2"),
				Instances: []project.PackageCacheInstance{{
					Name:       "fuchsia/tools/par2/linux-amd64",
					InstanceID: "iid-par2-0000000000000000000000000000001",
				}},
			},
			{
				RelPath: filepath.Join("prebuilt", "par3"),
				Instances: []project.PackageCacheInstance{{
					Name:       "fuchsia/tools/par3/linux-amd64",
					InstanceID: "iid-par3-0000000000000000000000000000001",
				}},
			},
		}

		waves := project.PartitionDestinationsByAncestry(dests)
		if len(waves) != 2 {
			t.Fatalf("PartitionDestinationsByAncestry len(waves) = %d, want 2", len(waves))
		}
		if len(waves[0]) != 4 || len(waves[1]) != 1 {
			t.Fatalf("waves sizes = [%d, %d], want [4, 1]", len(waves[0]), len(waves[1]))
		}
		if filepath.Clean(waves[1][0].RelPath) != filepath.Join("prebuilt", "parent", "child") {
			t.Errorf("waves[1][0].RelPath = %q, want prebuilt/parent/child", waves[1][0].RelPath)
		}

		var inFlight, maxInFlight atomic.Int32
		delayedClient := &concurrentTestRBEClient{
			RBEClient: mockEnv.client,
			onResolve: func(_ context.Context, gotInst project.PackageCacheInstance) (*project.RBETree, error) {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(40 * time.Millisecond)
				inFlight.Add(-1)
				fileName := filepath.Base(filepath.Dir(gotInst.Name))
				d := project.DigestBytes([]byte("#!/bin/sh\necho " + gotInst.InstanceID + "\n"))
				mockEnv.addCASDigest(d)
				return &project.RBETree{
					Root: project.RBEDirectory{
						Files: []project.RBEFileNode{{
							Name:         fileName,
							Digest:       d,
							IsExecutable: true,
						}},
					},
				}, nil
			},
		}

		provider, err := project.NewPrebuiltProvider(checkout, project.PrebuiltProviderOptions{
			RBEClient: delayedClient,
		}, nil)
		if err != nil {
			t.Fatalf("NewPrebuiltProvider failed: %v", err)
		}
		if err := provider.EnsureDestinations(ctx, checkout.Root, dests, 5); err != nil {
			t.Fatalf("EnsureDestinations failed: %v", err)
		}
		if maxInFlight.Load() < 2 {
			t.Errorf("expected concurrent execution across Wave 0 destinations (maxInFlight >= 2), got maxInFlight = %d", maxInFlight.Load())
		}

		for _, checkRel := range []string{
			filepath.Join("prebuilt", "parent", "parent"),
			filepath.Join("prebuilt", "parent", project.CacheStampFileName),
			filepath.Join("prebuilt", "parent", "child", "child"),
			filepath.Join("prebuilt", "parent", "child", project.CacheStampFileName),
		} {
			if _, err := os.Lstat(filepath.Join(checkout.Root, checkRel)); err != nil {
				t.Errorf("expected %s to exist after concurrent EnsureDestinations, got err: %v", checkRel, err)
			}
		}
	})
}

type concurrentTestRBEClient struct {
	project.RBEClient
	onResolve func(ctx context.Context, inst project.PackageCacheInstance) (*project.RBETree, error)
}

func (c *concurrentTestRBEClient) ResolvePrebuiltTree(ctx context.Context, inst project.PackageCacheInstance) (*project.RBETree, error) {
	return c.onResolve(ctx, inst)
}
