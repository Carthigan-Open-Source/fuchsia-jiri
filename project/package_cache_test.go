// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project_test

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cipd"
	"go.fuchsia.dev/jiri/color"
	"go.fuchsia.dev/jiri/jiritest"
	"go.fuchsia.dev/jiri/jiritest/xtest"
	"go.fuchsia.dev/jiri/log"
	"go.fuchsia.dev/jiri/project"
)

const (
	gnPkgName = "gn/gn/${platform}"
	gnPkgPath = "prebuilt/third_party/gn"
	gnV1      = "git_revision:f9cea148d88f2a3570fc2f81a5931f96d20194f1"
)

// TestWorkspaceDestination_MultiInstanceOrder verifies that later instances overwrite earlier ones in multi-instance links.
func TestWorkspaceDestination_MultiInstanceOrder(t *testing.T) {
	t.Parallel()
	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	cacheDir := checkout.PackageCacheDir()
	cache := project.NewPackageCache(cacheDir)

	i1 := project.PackageCacheInstance{Name: "pkgA", Version: "v1", InstanceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	i2 := project.PackageCacheInstance{Name: "pkgB", Version: "v1", InstanceID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}

	d1 := cache.InstanceDir(i1)
	d2 := cache.InstanceDir(i2)
	os.MkdirAll(d1, 0755)
	os.MkdirAll(d2, 0755)

	os.WriteFile(filepath.Join(d1, "file.txt"), []byte("from A"), 0644)
	os.WriteFile(filepath.Join(d1, "onlyA.txt"), []byte("only A"), 0644)
	os.WriteFile(filepath.Join(d2, "file.txt"), []byte("from B"), 0644)

	dest := project.WorkspaceDestination{
		RelPath:   "out/dest",
		Instances: []project.PackageCacheInstance{i1, i2}, // i2 should overwrite i1
	}

	if err := dest.Link(ctx, checkout.Root, cache); err != nil {
		t.Fatal(err)
	}

	destDir := dest.AbsDir(checkout.Root)
	content, _ := os.ReadFile(filepath.Join(destDir, "file.txt"))
	if string(content) != "from B" {
		t.Errorf("Expected 'from B', got '%s'", string(content))
	}
	contentA, _ := os.ReadFile(filepath.Join(destDir, "onlyA.txt"))
	if string(contentA) != "only A" {
		t.Errorf("Expected 'only A', got '%s'", string(contentA))
	}
}

// TestWorkspaceDestination_MultiInstanceFallbackPreservesAllInstances verifies that if fallback occurs on a multi-instance destination, all instances are preserved in the final destination.
func TestWorkspaceDestination_MultiInstanceFallbackPreservesAllInstances(t *testing.T) {
	t.Parallel()
	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	cacheDir := checkout.PackageCacheDir()
	cache := project.NewPackageCache(cacheDir)

	i1 := project.PackageCacheInstance{Name: "pkgA", Version: "v1", InstanceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	i2 := project.PackageCacheInstance{Name: "pkgB", Version: "v1", InstanceID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}

	d1 := cache.InstanceDir(i1)
	d2 := cache.InstanceDir(i2)
	os.MkdirAll(d1, 0755)
	os.MkdirAll(d2, 0755)

	os.WriteFile(filepath.Join(d1, "fileA.txt"), []byte("from A"), 0644)
	os.WriteFile(filepath.Join(d2, "fileB.txt"), []byte("from B"), 0644)

	dest := project.WorkspaceDestination{
		RelPath:   "out/dest",
		Instances: []project.PackageCacheInstance{i1, i2},
	}
	destDir := dest.AbsDir(checkout.Root)

	// Pre-create a non-empty subdirectory at the path of fileB.txt in destDir.
	// This causes linkDirectoryTreeWithOverwrite for i2 to fail when attempting os.Remove on the conflicting path,
	// triggering the full fallback CopyPath branch for all instances.
	os.MkdirAll(filepath.Join(destDir, "fileB.txt", "sub"), 0755)

	if err := dest.Link(ctx, checkout.Root, cache); err != nil {
		t.Fatal("dest.Link failed during fallback:", err)
	}

	contentA, err := os.ReadFile(filepath.Join(destDir, "fileA.txt"))
	if err != nil || string(contentA) != "from A" {
		t.Errorf("fileA.txt missing or corrupted after fallback: content=%q, err=%v", string(contentA), err)
	}
	contentB, err := os.ReadFile(filepath.Join(destDir, "fileB.txt"))
	if err != nil || string(contentB) != "from B" {
		t.Errorf("fileB.txt missing or corrupted after fallback: content=%q, err=%v", string(contentB), err)
	}
}

// TestWorkspaceDestination_FallbackCopyCleansPartialHardlinks verifies that when hardlinking fails,
// the fallback copy deletes partial state without corrupting or truncating the source cache.
func TestWorkspaceDestination_FallbackCopyCleansPartialHardlinks(t *testing.T) {
	t.Parallel()
	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	cacheDir := checkout.PackageCacheDir()
	cache := project.NewPackageCache(cacheDir)

	i1 := project.PackageCacheInstance{Name: "pkgA", Version: "v1", InstanceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	d1 := cache.InstanceDir(i1)
	os.MkdirAll(d1, 0755)
	sourceFile := filepath.Join(d1, "file.txt")
	os.WriteFile(sourceFile, []byte("from A"), 0644)

	destDir := filepath.Join(checkout.Root, "out/dest")
	dest := project.WorkspaceDestination{
		RelPath:   "out/dest",
		Instances: []project.PackageCacheInstance{i1},
	}

	// Pre-create conflicting directory at file.txt in destDir to trigger linkDirectoryTreeWithOverwrite failure
	os.MkdirAll(filepath.Join(destDir, "file.txt", "sub"), 0755)

	if err := dest.Link(ctx, checkout.Root, cache); err != nil {
		t.Fatal("Link failed:", err)
	}

	// Verify source cache file was not truncated or corrupted
	sourceContent, err := os.ReadFile(sourceFile)
	if err != nil || string(sourceContent) != "from A" {
		t.Fatalf("Source cache file was corrupted or truncated: %q, err=%v", string(sourceContent), err)
	}

	// Verify destination file has correct content
	destContent, err := os.ReadFile(filepath.Join(destDir, "file.txt"))
	if err != nil || string(destContent) != "from A" {
		t.Fatalf("Destination file content incorrect: %q, err=%v", string(destContent), err)
	}

	hashFile := filepath.Join(destDir, ".jiri_cache_hash")
	if _, err := os.Stat(hashFile); err != nil {
		t.Errorf("Expected stamp file at %s but err was %v", hashFile, err)
	}
}

// TestCacheStamp_AtomicWriteAndCorruptJSON verifies atomic write via rename and read handling corrupt files.
func TestCacheStamp_AtomicWriteAndCorruptJSON(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stamp := project.NewCacheStamp(dir)
	os.WriteFile(stamp.Path(), []byte("{ corrupt json"), 0644)

	dest := project.WorkspaceDestination{
		RelPath:   "foo",
		Instances: []project.PackageCacheInstance{{Name: "a", Version: "v1", InstanceID: "a"}},
	}
	// MatchesDestination should return false instead of panicking on corrupt json
	if stamp.MatchesDestination(dest) {
		t.Fatal("MatchesDestination should return false on corrupt JSON")
	}

	// Should write successfully and cleanly
	if err := stamp.Write(dest); err != nil {
		t.Fatal(err)
	}

	if !stamp.MatchesDestination(dest) {
		t.Fatal("MatchesDestination should return true after write")
	}
}

// TestPackageCache_LockContention verifies AcquireCacheLock reacts properly to contention.
func TestPackageCache_LockContention(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	unlock1, err := project.AcquireCacheLock(dir)
	if err != nil {
		t.Fatal(err)
	}

	unlock2, err := project.AcquireCacheLock(dir)
	if err == nil {
		unlock2()
		t.Fatal("Expected AcquireCacheLock to fail on second acquisition, but it succeeded")
	}

	unlock1()

	unlock3, err := project.AcquireCacheLock(dir)
	if err != nil {
		t.Fatal("Expected AcquireCacheLock to succeed after unlock, but it failed:", err)
	}
	unlock3()
}

// TestWorktreePackageIndex_MultiPlatformResolution verifies that LoadWorktreePackageIndex
// correctly selects the instance matching cipd.CurrentPlatform from a multi-platform pinned package.
func TestWorktreePackageIndex_MultiPlatformResolution(t *testing.T) {
	t.Parallel()
	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)

	candPath, err := cipd.ResolvePlatforms(gnPkgName, []cipd.Platform{cipd.CurrentPlatform})
	if err != nil || len(candPath) == 0 {
		t.Fatalf("failed to resolve platform for %s: %v", gnPkgName, err)
	}
	currentPlatPkgName := candPath[0]

	otherPlatPkgName := "gn/gn/other-arch"
	if currentPlatPkgName == "gn/gn/linux-amd64" {
		otherPlatPkgName = "gn/gn/mac-amd64"
	}

	pkg := project.Package{
		Name:    gnPkgName,
		Path:    gnPkgPath,
		Version: gnV1,
		Instances: []project.PackageInstance{
			{
				Name: otherPlatPkgName,
				ID:   "other_instance_id",
			},
			{
				Name: currentPlatPkgName,
				ID:   "target_instance_id",
			},
		},
	}
	manifest := &project.Manifest{
		Packages: []project.Package{pkg},
	}
	if err := manifest.ToFile(ctx, checkout.JiriManifestFile()); err != nil {
		t.Fatal(err)
	}
	pkgs := project.Packages{
		pkg.Key(): pkg,
	}

	index, err := project.LoadWorktreePackageIndex(ctx, pkgs)
	if err != nil {
		t.Fatalf("LoadWorktreePackageIndex failed: %v", err)
	}

	dests := index.DestinationsFor(checkout.Root)
	if len(dests) != 1 {
		t.Fatalf("expected 1 destination, got %d", len(dests))
	}
	if len(dests[0].Instances) != 1 {
		t.Fatalf("expected 1 instance in destination, got %d", len(dests[0].Instances))
	}

	selected := dests[0].Instances[0]
	if selected.Name != currentPlatPkgName {
		t.Errorf("expected instance name %q, got %q", currentPlatPkgName, selected.Name)
	}
	if selected.InstanceID != "target_instance_id" {
		t.Errorf("expected instance ID %q, got %q", "target_instance_id", selected.InstanceID)
	}
}

// TestWorktreePackageIndex_FiltersInaccessibleInternalPackages verifies that
// LoadWorktreePackageIndex filters out inaccessible internal="true" packages
// from sibling worktrees while keeping accessible packages, handles package
// names with trailing slashes, and reuses cached CIPD ACL check results across
// the main checkout and multiple worktrees so each unique package path is
// checked only once.
func TestWorktreePackageIndex_FiltersInaccessibleInternalPackages(t *testing.T) {
	t.Parallel()
	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	callCounts := jiritest.InstallFakeCIPDACL(t, checkout.CIPDPath())

	mainPublicIID := "GvbSt6gklhdVYRp9r7bot-rllr0smxfv9rAElX3K798C"
	wtPublicIID := "HwcTu7hlmieWZSq0s8cpu-smms1tnygw0sBFmY4L809D"
	allowedInternalIID := "JyeVw9jnokgYBUr2u0erw-uoou3vpziy2uDHoA6N021F"
	deniedInternalIID := "IxdUv8imnjfXATr1t9dqv-tnnt2uozhx1tCGnZ5M910E"
	allowedSlashIID := "KzfWx0koplhZCVs3v1fsx-vppv4wqajz3vEIpB7O132G"
	deniedSlashIID := "LagXy1lpqmiADWt4w2gty-wqqw5xrbka4wFJqC8P243H"
	wt2OnlyAllowedIID := "MbhYz2mqrnjBEXu5x3huz-xrrx6ysclb5xGKrD9Q354I"

	mainPublicPkg := project.Package{
		Name:    gnPkgName,
		Path:    gnPkgPath,
		Version: mainPublicIID,
	}
	allowedInternalPkg := project.Package{
		Name:     "allowed/internal",
		Path:     "prebuilt/internal/allowed",
		Version:  allowedInternalIID,
		Internal: true,
	}
	deniedInternalPkg := project.Package{
		Name:     "denied/internal",
		Path:     "prebuilt/internal/denied",
		Version:  deniedInternalIID,
		Internal: true,
	}
	allowedSlashPkg := project.Package{
		Name:     "allowed/slash/",
		Path:     "prebuilt/internal/allowed_slash",
		Version:  allowedSlashIID,
		Internal: true,
	}
	deniedSlashPkg := project.Package{
		Name:     "denied/slash/",
		Path:     "prebuilt/internal/denied_slash",
		Version:  deniedSlashIID,
		Internal: true,
	}

	mainManifest := &project.Manifest{
		Packages: []project.Package{
			mainPublicPkg,
			allowedInternalPkg,
			deniedInternalPkg,
			allowedSlashPkg,
			deniedSlashPkg,
		},
	}
	if err := mainManifest.ToFile(ctx, checkout.JiriManifestFile()); err != nil {
		t.Fatal(err)
	}

	writeWorktreeManifest := func(name string, pkgs ...project.Package) string {
		t.Helper()
		wtRoot := filepath.Join(checkout.Root, ".jiri_root", "worktrees", name)
		if err := os.MkdirAll(filepath.Join(wtRoot, jiri.RootMetaDir), 0o755); err != nil {
			t.Fatal(err)
		}
		m := &project.Manifest{Packages: pkgs}
		if err := m.ToFile(ctx, filepath.Join(wtRoot, jiri.JiriManifestFile)); err != nil {
			t.Fatal(err)
		}
		return wtRoot
	}

	// Register worktree wt1 with the same internal packages plus a public package.
	wt1PublicPkg := project.Package{
		Name:    gnPkgName,
		Path:    "prebuilt/third_party/gn_wt1",
		Version: wtPublicIID,
	}
	wt1Root := writeWorktreeManifest("wt1",
		wt1PublicPkg,
		allowedInternalPkg,
		deniedInternalPkg,
		allowedSlashPkg,
		deniedSlashPkg,
	)

	// Register worktree wt2 with the shared internal packages plus one wt2-only
	// internal package.
	wt2ExtraInternalPkg := project.Package{
		Name:     "allowed/wt2_only",
		Path:     "prebuilt/internal/wt2_only",
		Version:  wt2OnlyAllowedIID,
		Internal: true,
	}
	wt2Root := writeWorktreeManifest("wt2",
		allowedInternalPkg,
		deniedInternalPkg,
		allowedSlashPkg,
		deniedSlashPkg,
		wt2ExtraInternalPkg,
	)

	// Filter main checkout packages first, matching FetchPackages -> FilterACL ->
	// SyncWorktreePackages -> LoadWorktreePackageIndex.
	mainPkgs := project.Packages{
		mainPublicPkg.Key():      mainPublicPkg,
		allowedInternalPkg.Key(): allowedInternalPkg,
		deniedInternalPkg.Key():  deniedInternalPkg,
		allowedSlashPkg.Key():    allowedSlashPkg,
		deniedSlashPkg.Key():     deniedSlashPkg,
	}
	activePkgs, hasInternal, err := mainPkgs.FilterACL(ctx)
	if err != nil {
		t.Fatalf("mainPkgs.FilterACL failed: %v", err)
	}

	if !hasInternal {
		t.Errorf("mainPkgs.FilterACL hasInternal = false, want true")
	}
	if _, ok := activePkgs[deniedInternalPkg.Key()]; ok {
		t.Errorf("deniedInternalPkg should have been filtered out of activePkgs")
	}
	if _, ok := activePkgs[deniedSlashPkg.Key()]; ok {
		t.Errorf("deniedSlashPkg (with trailing slash) should have been filtered out of activePkgs")
	}
	if gotPkg, ok := activePkgs[allowedSlashPkg.Key()]; !ok {
		t.Errorf("allowedSlashPkg should be present in activePkgs")
	} else if gotPkg.Name != allowedSlashPkg.Name {
		t.Errorf("FilterACL mutated Package.Name: got %q, want %q", gotPkg.Name, allowedSlashPkg.Name)
	}

	index, err := project.LoadWorktreePackageIndex(ctx, activePkgs)
	if err != nil {
		t.Fatalf("LoadWorktreePackageIndex failed: %v", err)
	}

	for _, inst := range index.Instances {
		if inst.InstanceID == deniedInternalIID || inst.InstanceID == deniedSlashIID {
			t.Errorf("inaccessible internal package %+v should not be in index.Instances", inst)
		}
	}
	for _, inst := range index.EnsureFile().Instances() {
		if inst.InstanceID == deniedInternalIID || inst.InstanceID == deniedSlashIID {
			t.Errorf("inaccessible internal package %+v should not be in EnsureFile()", inst)
		}
	}

	for _, tc := range []struct {
		root      string
		wantPaths map[string]bool
	}{
		{
			root: checkout.Root,
			wantPaths: map[string]bool{
				mainPublicPkg.Path:      true,
				allowedInternalPkg.Path: true,
				allowedSlashPkg.Path:    true,
			},
		},
		{
			root: wt1Root,
			wantPaths: map[string]bool{
				wt1PublicPkg.Path:       true,
				allowedInternalPkg.Path: true,
				allowedSlashPkg.Path:    true,
			},
		},
		{
			root: wt2Root,
			wantPaths: map[string]bool{
				allowedInternalPkg.Path:  true,
				allowedSlashPkg.Path:     true,
				wt2ExtraInternalPkg.Path: true,
			},
		},
	} {
		dests := index.DestinationsFor(tc.root)
		gotPaths := make(map[string]bool, len(dests))
		for _, d := range dests {
			gotPaths[d.RelPath] = true
		}
		if !maps.Equal(gotPaths, tc.wantPaths) {
			t.Errorf("index.DestinationsFor(%q) paths = %v, want %v", tc.root, gotPaths, tc.wantPaths)
		}
	}

	// Verify each unique trimmed internal package path was checked by
	// cipd acl-check exactly once across mainPkgs.FilterACL and both
	// worktrees in LoadWorktreePackageIndex.
	wantCounts := map[string]int{
		"allowed/internal": 1,
		"denied/internal":  1,
		"allowed/slash":    1,
		"denied/slash":     1,
		"allowed/wt2_only": 1,
	}
	if got := callCounts(); !maps.Equal(got, wantCounts) {
		t.Errorf("cipd acl-check call counts = %v, want %v", got, wantCounts)
	}
}

// TestWorktreePackageIndex_ManyWorktrees verifies that LoadWorktreePackageIndex,
// which loads workspace manifests concurrently, collects the destinations of
// the main checkout and every worktree along with the union of their
// instances, skips worktrees that fail to load, and warns about manifest
// overrides only once. Run with -race to check the concurrent loading.
func TestWorktreePackageIndex_ManyWorktrees(t *testing.T) {
	t.Parallel()
	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	var logs bytes.Buffer
	ctx = log.WithLogger(ctx, log.NewLogger(log.WarningLevel, color.NewColor(color.ColorNever), false, 0, 100*time.Second, &logs, &logs))

	const numWorktrees = 8
	sharedPkg := project.Package{
		Name:    "shared/pkg",
		Path:    "prebuilt/shared",
		Version: fmt.Sprintf("%040x", 0),
	}
	uniquePkg := func(name string, i int) project.Package {
		return project.Package{
			Name:    "unique/" + name,
			Path:    "prebuilt/" + name,
			Version: fmt.Sprintf("%040x", i+1),
		}
	}
	writeManifest := func(root string, pkgs ...project.Package) {
		t.Helper()
		m := &project.Manifest{
			Packages: pkgs,
			// Every manifest has an override, but the user should only be
			// warned about it once.
			ProjectOverrides: []project.Project{{
				Name:     "overridden",
				Remote:   "https://example.com/overridden",
				Revision: "0123456789abcdef0123456789abcdef01234567",
			}},
		}
		if err := m.ToFile(ctx, filepath.Join(root, jiri.JiriManifestFile)); err != nil {
			t.Fatal(err)
		}
	}

	mainUniquePkg := uniquePkg("main", numWorktrees)
	writeManifest(checkout.Root, sharedPkg, mainUniquePkg)
	activePkgs := project.Packages{
		sharedPkg.Key():     sharedPkg,
		mainUniquePkg.Key(): mainUniquePkg,
	}
	wantPaths := map[string][]string{
		checkout.Root: {sharedPkg.Path, mainUniquePkg.Path},
	}
	wantIIDs := map[string]bool{
		sharedPkg.Version:     true,
		mainUniquePkg.Version: true,
	}
	for i := range numWorktrees {
		name := fmt.Sprintf("wt%d", i)
		wtRoot := filepath.Join(checkout.WorktreesDir(), name)
		if err := os.MkdirAll(filepath.Join(wtRoot, jiri.RootMetaDir), 0o755); err != nil {
			t.Fatal(err)
		}
		pkg := uniquePkg(name, i)
		writeManifest(wtRoot, sharedPkg, pkg)
		wantPaths[wtRoot] = []string{sharedPkg.Path, pkg.Path}
		wantIIDs[pkg.Version] = true
	}
	// A worktree without a manifest and one with an invalid manifest are
	// skipped with warnings.
	brokenRoot := filepath.Join(checkout.WorktreesDir(), "broken")
	if err := os.MkdirAll(filepath.Join(brokenRoot, jiri.RootMetaDir), 0o755); err != nil {
		t.Fatal(err)
	}
	invalidRoot := filepath.Join(checkout.WorktreesDir(), "invalid")
	if err := os.MkdirAll(filepath.Join(invalidRoot, jiri.RootMetaDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(invalidRoot, jiri.JiriManifestFile), []byte("<manifest>"), 0o644); err != nil {
		t.Fatal(err)
	}

	index, err := project.LoadWorktreePackageIndex(ctx, activePkgs)
	if err != nil {
		t.Fatalf("LoadWorktreePackageIndex failed: %v", err)
	}

	if len(index.DestinationsByWorkspace) != len(wantPaths) {
		t.Errorf("index.DestinationsByWorkspace has %d workspaces, want %d", len(index.DestinationsByWorkspace), len(wantPaths))
	}
	for root, want := range wantPaths {
		var got []string
		for _, d := range index.DestinationsFor(root) {
			got = append(got, d.RelPath)
		}
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("index.DestinationsFor(%q) paths = %v, want %v", root, got, want)
		}
	}
	gotIIDs := make(map[string]bool)
	for _, inst := range index.Instances {
		gotIIDs[inst.InstanceID] = true
	}
	if !maps.Equal(gotIIDs, wantIIDs) || len(index.Instances) != len(wantIIDs) {
		t.Errorf("index.Instances = %+v, want one instance for each of %v", index.Instances, slices.Sorted(maps.Keys(wantIIDs)))
	}

	out := logs.String()
	if got := strings.Count(out, "is pinned to revision"); got != 1 {
		t.Errorf("got %d override warnings, want 1; logs:\n%s", got, out)
	}
	// Load failures are warned about in workspace order: "broken" sorts
	// before "invalid".
	missingIdx := strings.Index(out, "Failed to access manifest file")
	invalidIdx := strings.Index(out, "Failed to load manifest")
	if strings.Count(out, "Failed to access manifest file") != 1 || strings.Count(out, "Failed to load manifest") != 1 || missingIdx > invalidIdx {
		t.Errorf("want one missing manifest warning followed by one invalid manifest warning; logs:\n%s", out)
	}
}

// TestWorktreePackageIndex_ReturnsFirstResolveError verifies that when
// several worktrees' packages can't be resolved, LoadWorktreePackageIndex
// returns the error for the first worktree in order, without warning about
// worktrees after it.
func TestWorktreePackageIndex_ReturnsFirstResolveError(t *testing.T) {
	t.Parallel()
	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	var logs bytes.Buffer
	ctx = log.WithLogger(ctx, log.NewLogger(log.WarningLevel, color.NewColor(color.ColorNever), false, 0, 100*time.Second, &logs, &logs))

	newWorktree := func(name string, pkgs ...project.Package) {
		t.Helper()
		wtRoot := filepath.Join(checkout.WorktreesDir(), name)
		if err := os.MkdirAll(filepath.Join(wtRoot, jiri.RootMetaDir), 0o755); err != nil {
			t.Fatal(err)
		}
		if len(pkgs) == 0 {
			return
		}
		m := &project.Manifest{Packages: pkgs}
		if err := m.ToFile(ctx, filepath.Join(wtRoot, jiri.JiriManifestFile)); err != nil {
			t.Fatal(err)
		}
	}
	// Package paths that aren't valid templates can't be resolved.
	badPkg := func(path string) project.Package {
		return project.Package{
			Name:    "bad/pkg",
			Path:    path,
			Version: fmt.Sprintf("%040x", 1),
		}
	}
	newWorktree("wt-a", badPkg("prebuilt/{{bad-a"))
	newWorktree("wt-b", badPkg("prebuilt/{{bad-b"))
	// Has no manifest, so would be warned about if it were reached.
	newWorktree("wt-c")

	_, err := project.LoadWorktreePackageIndex(ctx, nil)
	if err == nil || !strings.Contains(err.Error(), "bad-a") {
		t.Errorf("LoadWorktreePackageIndex() error = %v, want the error for wt-a", err)
	}
	if out := logs.String(); strings.Contains(out, "wt-c") {
		t.Errorf("got warnings about wt-c, which is after the failing worktree:\n%s", out)
	}
}

// TestCacheStamp_EmptyInstancesDoesNotMatch verifies that a cache stamp with zero
// instances never matches a destination (even if the destination also has zero instances).
func TestCacheStamp_EmptyInstancesDoesNotMatch(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stamp := project.NewCacheStamp(dir)

	emptyDest := project.WorkspaceDestination{
		RelPath:   "prebuilt/empty",
		Instances: nil,
	}
	if err := stamp.Write(emptyDest); err != nil {
		t.Fatal(err)
	}

	if stamp.MatchesDestination(emptyDest) {
		t.Fatal("MatchesDestination should return false when instances list is empty")
	}

	nonEmptyDest := project.WorkspaceDestination{
		RelPath: "prebuilt/empty",
		Instances: []project.PackageCacheInstance{
			{Name: "pkg", Version: "v1", InstanceID: "iid1"},
		},
	}
	if stamp.MatchesDestination(nonEmptyDest) {
		t.Fatal("MatchesDestination should return false when disk stamp has 0 instances and dest has 1 instance")
	}
}

// TestCacheStamp_PreservesDirectoryMtime verifies that writing a cache
// stamp preserves the destination directory's modification time (mtime), preventing
// downstream build systems from detecting false-positive directory invalidations.
func TestCacheStamp_PreservesDirectoryMtime(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	origTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(dir, origTime, origTime); err != nil {
		t.Fatal(err)
	}

	stamp := project.NewCacheStamp(dir)
	dest := project.WorkspaceDestination{
		RelPath: "prebuilt/foo",
		Instances: []project.PackageCacheInstance{
			{Name: "pkg", Version: "v1", InstanceID: "iid1"},
		},
	}

	// Verify Write preserves directory mtime
	if err := stamp.Write(dest); err != nil {
		t.Fatalf("stamp.Write failed: %v", err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().Equal(origTime) {
		t.Errorf("stamp.Write modified directory mtime: expected %v, got %v", origTime, fi.ModTime())
	}
}

// TestCacheStamp_MatchesDestination_OrderIndependent verifies that MatchesDestination
// returns true for multi-package destinations even if the instance slice order differs
// between the on-disk stamp and the memory destination.
func TestCacheStamp_MatchesDestination_OrderIndependent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stamp := project.NewCacheStamp(dir)

	dest1 := project.WorkspaceDestination{
		RelPath: "prebuilt/multi",
		Instances: []project.PackageCacheInstance{
			{Name: "pkgA", Version: "v1", InstanceID: "iidA"},
			{Name: "pkgB", Version: "v2", InstanceID: "iidB"},
		},
	}
	if err := stamp.Write(dest1); err != nil {
		t.Fatal(err)
	}

	// dest2 has reversed instances order: [pkgB, pkgA]
	dest2 := project.WorkspaceDestination{
		RelPath: "prebuilt/multi",
		Instances: []project.PackageCacheInstance{
			{Name: "pkgB", Version: "v2", InstanceID: "iidB"},
			{Name: "pkgA", Version: "v1", InstanceID: "iidA"},
		},
	}
	if !stamp.MatchesDestination(dest2) {
		t.Errorf("MatchesDestination failed for reversed instance ordering")
	}

	// destDisjoint has same length but different instance: [pkgA, pkgC]
	destDisjoint := project.WorkspaceDestination{
		RelPath: "prebuilt/multi",
		Instances: []project.PackageCacheInstance{
			{Name: "pkgA", Version: "v1", InstanceID: "iidA"},
			{Name: "pkgC", Version: "v3", InstanceID: "iidC"},
		},
	}
	if stamp.MatchesDestination(destDisjoint) {
		t.Errorf("MatchesDestination should return false for disjoint instance ID")
	}

	// destDuplicate has same length but duplicate instances: [pkgA, pkgA]
	destDuplicate := project.WorkspaceDestination{
		RelPath: "prebuilt/multi",
		Instances: []project.PackageCacheInstance{
			{Name: "pkgA", Version: "v1", InstanceID: "iidA"},
			{Name: "pkgA", Version: "v1", InstanceID: "iidA"},
		},
	}
	if stamp.MatchesDestination(destDuplicate) {
		t.Errorf("MatchesDestination should return false for duplicate instance IDs")
	}
}

// TestWorkspaceDestination_MultiInstanceCIPDSymlinks verifies that when a multi-package
// destination (such as prebuilt/.build-id) contains CIPD-style relative symlinks pointing
// into .jiri_root/packages/.cipd/pkgs/..., linking multiple instances does not repeatedly
// prepend .jiri_root/packages/ and corrupt symlinks into dangling links.
func TestWorkspaceDestination_MultiInstanceCIPDSymlinks(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	cache := project.NewPackageCache(checkout.PackageCacheDir())

	// Create underlying files in .jiri_root/packages/.cipd/pkgs/0/_current/
	cipdCurrentDir := filepath.Join(checkout.PackageCacheDir(), ".cipd", "pkgs", "0", "_current")
	for rel, content := range map[string]string{
		filepath.Join("04", "first.debug"):  "first-debug-elf",
		filepath.Join("24", "second.debug"): "second-debug-elf",
	} {
		fullPath := filepath.Join(cipdCurrentDir, rel)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// Instance 1: deployed by CIPD in symlink mode (../../../.cipd/pkgs/0/_current/<xx>/<file>.debug)
	inst1 := project.PackageCacheInstance{
		Name:       "test/debug-symbols-symlink",
		Version:    "v1",
		InstanceID: "iid-debug-symbols-symlink-0123456789abcdef",
	}
	instDir1 := cache.InstanceDir(inst1)
	// Include an alphabetically-first broken symlink (01/broken.debug) to verify that
	// fixSymlinksAfterRestoration does not abort WalkDir early before adjusting subsequent symlinks.
	for _, rel := range []string{
		filepath.Join("01", "broken.debug"),
		filepath.Join("04", "first.debug"),
		filepath.Join("24", "second.debug"),
	} {
		linkPath := filepath.Join(instDir1, rel)
		if err := os.MkdirAll(filepath.Dir(linkPath), 0755); err != nil {
			t.Fatal(err)
		}
		relTarget := filepath.Join("..", "..", "..", ".cipd", "pkgs", "0", "_current", rel)
		if err := os.Symlink(relTarget, linkPath); err != nil {
			t.Fatal(err)
		}
	}

	// Instances 2 and 3: additional packages sharing prebuilt/.build-id
	inst2 := project.PackageCacheInstance{
		Name:       "test/debug-symbols-copy-1",
		Version:    "v1",
		InstanceID: "iid-debug-symbols-copy-1-0123456789abcdef0",
	}
	instDir2 := cache.InstanceDir(inst2)
	if err := os.MkdirAll(filepath.Join(instDir2, "79"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instDir2, "79", "third.debug"), []byte("third-debug-elf"), 0644); err != nil {
		t.Fatal(err)
	}

	inst3 := project.PackageCacheInstance{
		Name:       "test/debug-symbols-copy-2",
		Version:    "v1",
		InstanceID: "iid-debug-symbols-copy-2-0123456789abcdef0",
	}
	instDir3 := cache.InstanceDir(inst3)
	if err := os.MkdirAll(filepath.Join(instDir3, "15"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instDir3, "15", "fourth.debug"), []byte("fourth-debug-elf"), 0644); err != nil {
		t.Fatal(err)
	}

	dest := project.WorkspaceDestination{
		RelPath:   filepath.Join("prebuilt", ".build-id"),
		Instances: []project.PackageCacheInstance{inst1, inst2, inst3},
	}

	if err := dest.Link(ctx, checkout.Root, cache); err != nil {
		t.Fatalf("dest.Link failed: %v", err)
	}

	destDir := dest.AbsDir(checkout.Root)
	for rel, wantContent := range map[string]string{
		filepath.Join("04", "first.debug"):  "first-debug-elf",
		filepath.Join("24", "second.debug"): "second-debug-elf",
		filepath.Join("79", "third.debug"):  "third-debug-elf",
		filepath.Join("15", "fourth.debug"): "fourth-debug-elf",
	} {
		p := filepath.Join(destDir, rel)
		got, err := os.ReadFile(p)
		if err != nil {
			target, _ := os.Readlink(p)
			t.Errorf("failed to read %s (symlink target=%q): %v", rel, target, err)
			continue
		}
		if string(got) != wantContent {
			t.Errorf("content mismatch for %s: got %q, want %q", rel, string(got), wantContent)
		}
	}

	// Re-linking after the stamp is removed must also succeed.
	stamp := project.NewCacheStamp(destDir)
	if err := os.Remove(stamp.Path()); err != nil {
		t.Fatalf("failed to remove stamp: %v", err)
	}
	if err := dest.Link(ctx, checkout.Root, cache); err != nil {
		t.Fatalf("second dest.Link failed: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(destDir, "04", "first.debug")); err != nil || string(got) != "first-debug-elf" {
		target, _ := os.Readlink(filepath.Join(destDir, "04", "first.debug"))
		t.Errorf("after relink, 04/first.debug failed (target=%q): %v", target, err)
	}
}

// TestWorkspaceDestination_LegacyDestinationsCleanlyReplaced verifies that un-stamped,
// legacy plain-text-stamped, and v1 JSON-stamped destination directories are not
// attached in-place, but instead cleanly wiped and replaced with hardlinked instances
// and a v2 JSON cache stamp.
func TestWorkspaceDestination_LegacyDestinationsCleanlyReplaced(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		stampContent string
		wantReadErr  bool
	}{
		{
			name:         "UnstampedStandalone",
			stampContent: "",
			wantReadErr:  true,
		},
		{
			name:         "LegacyPlainTextStamp",
			stampContent: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n",
			wantReadErr:  true,
		},
		{
			name:         "LegacyV1JSONStamp",
			stampContent: fmt.Sprintf("{\n  \"format_version\": 1,\n  \"target_path\": %q,\n  \"instances\": [\n    {\"package\": \"fuchsia/tools/foo\", \"version\": \"v1\", \"instance_id\": \"iid-foo-0123456789abcdef0123456789\"}\n  ]\n}\n", filepath.Join("prebuilt", "tools", "foo")),
			wantReadErr:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := xtest.NewContext(t)
			checkout := jiri.CheckoutFromContext(ctx)
			cache := project.NewPackageCache(checkout.PackageCacheDir())

			inst := project.PackageCacheInstance{
				Name:       "fuchsia/tools/foo",
				Version:    "v1",
				InstanceID: "iid-foo-0123456789abcdef0123456789",
			}
			instDir := cache.InstanceDir(inst)
			if err := os.MkdirAll(instDir, 0755); err != nil {
				t.Fatal(err)
			}
			cacheBin := filepath.Join(instDir, "tool")
			if err := os.WriteFile(cacheBin, []byte("clean-binary"), 0755); err != nil {
				t.Fatal(err)
			}

			destRel := filepath.Join("prebuilt", "tools", "foo")
			dest := project.WorkspaceDestination{
				RelPath:   destRel,
				Instances: []project.PackageCacheInstance{inst},
			}
			destDir := dest.AbsDir(checkout.Root)
			if err := os.MkdirAll(destDir, 0755); err != nil {
				t.Fatal(err)
			}

			// Create a standalone copy (different inode) and a stale file in destDir.
			destBin := filepath.Join(destDir, "tool")
			if err := os.WriteFile(destBin, []byte("standalone-binary"), 0755); err != nil {
				t.Fatal(err)
			}
			staleFile := filepath.Join(destDir, "stale.txt")
			if err := os.WriteFile(staleFile, []byte("stale"), 0644); err != nil {
				t.Fatal(err)
			}

			stamp := dest.Stamp(checkout.Root)
			if tc.stampContent != "" {
				if err := os.WriteFile(stamp.Path(), []byte(tc.stampContent), 0644); err != nil {
					t.Fatal(err)
				}
			}

			if _, err := stamp.ReadData(); (err != nil) != tc.wantReadErr {
				t.Fatalf("stamp.ReadData() err = %v, wantReadErr = %v", err, tc.wantReadErr)
			}
			if stamp.MatchesDestination(dest) {
				t.Fatal("expected legacy/missing stamp not to match destination")
			}
			if dest.IsUpToDate(checkout.Root, cache) {
				t.Fatal("expected destination not to be up to date before Link")
			}

			if err := dest.Link(ctx, checkout.Root, cache); err != nil {
				t.Fatalf("dest.Link failed: %v", err)
			}

			if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
				t.Errorf("expected stale file to be wiped, got err=%v", err)
			}

			cacheFi, err := os.Stat(cacheBin)
			if err != nil {
				t.Fatal(err)
			}
			destFi, err := os.Stat(destBin)
			if err != nil {
				t.Fatal(err)
			}
			if !os.SameFile(cacheFi, destFi) {
				t.Errorf("expected destination binary to be hardlinked to cached instance")
			}

			data, err := stamp.ReadData()
			if err != nil {
				t.Fatalf("stamp.ReadData() failed after Link: %v", err)
			}
			if data.FormatVersion != project.CurrentCacheStampFormatVersion {
				t.Errorf("stamp FormatVersion = %d, want %d", data.FormatVersion, project.CurrentCacheStampFormatVersion)
			}
			if !dest.IsUpToDate(checkout.Root, cache) {
				t.Errorf("expected destination to be up to date after Link")
			}
		})
	}
}

// TestRunUnifiedPackageCachePipeline_LegacyStateResetsCache verifies that RunUnifiedPackageCachePipeline
// preserves a valid v2 cache in steady state, and nukes the entire cache (writing the current
// format version) when any legacy checkout or cache state is detected.
func TestRunUnifiedPackageCachePipeline_LegacyStateResetsCache(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		setup     func(t *testing.T, wsRoot, cacheDir string)
		wantReset bool
	}{
		{
			name: "ValidV2CachePreserved",
			setup: func(t *testing.T, wsRoot, cacheDir string) {
				t.Helper()
				versionFile := filepath.Join(cacheDir, project.PackageCacheFormatVersionFileName)
				if err := os.WriteFile(versionFile, fmt.Appendf(nil, "%d\n", project.CurrentPackageCacheFormatVersion), 0644); err != nil {
					t.Fatal(err)
				}
			},
			wantReset: false,
		},
		{
			name: "MissingFormatVersionResetsCache",
			setup: func(t *testing.T, wsRoot, cacheDir string) {
				t.Helper()
			},
			wantReset: true,
		},
		{
			name: "OutdatedFormatVersionResetsCache",
			setup: func(t *testing.T, wsRoot, cacheDir string) {
				t.Helper()
				versionFile := filepath.Join(cacheDir, project.PackageCacheFormatVersionFileName)
				if err := os.WriteFile(versionFile, []byte("1\n"), 0644); err != nil {
					t.Fatal(err)
				}
			},
			wantReset: true,
		},
		{
			name: "StandaloneCipdResetsCache",
			setup: func(t *testing.T, wsRoot, cacheDir string) {
				t.Helper()
				versionFile := filepath.Join(cacheDir, project.PackageCacheFormatVersionFileName)
				if err := os.WriteFile(versionFile, fmt.Appendf(nil, "%d\n", project.CurrentPackageCacheFormatVersion), 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(wsRoot, ".cipd", "pkgs"), 0755); err != nil {
					t.Fatal(err)
				}
			},
			wantReset: true,
		},
		{
			name: "LegacyGroupCacheDirResetsCache",
			setup: func(t *testing.T, wsRoot, cacheDir string) {
				t.Helper()
				versionFile := filepath.Join(cacheDir, project.PackageCacheFormatVersionFileName)
				if err := os.WriteFile(versionFile, fmt.Appendf(nil, "%d\n", project.CurrentPackageCacheFormatVersion), 0644); err != nil {
					t.Fatal(err)
				}
				legacyDir := filepath.Join(cacheDir, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
				if err := os.MkdirAll(legacyDir, 0755); err != nil {
					t.Fatal(err)
				}
			},
			wantReset: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := xtest.NewContext(t)
			checkout := jiri.CheckoutFromContext(ctx)
			cacheDir := checkout.PackageCacheDir()

			manifest := &project.Manifest{}
			if err := manifest.ToFile(ctx, checkout.JiriManifestFile()); err != nil {
				t.Fatal(err)
			}

			cacheMarker := filepath.Join(cacheDir, "instances", "iid-marker", "file")
			if err := os.MkdirAll(filepath.Dir(cacheMarker), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cacheMarker, []byte("cached"), 0644); err != nil {
				t.Fatal(err)
			}

			tc.setup(t, checkout.Root, cacheDir)

			if err := project.RunUnifiedPackageCachePipeline(ctx, nil, 0); err != nil {
				t.Fatalf("RunUnifiedPackageCachePipeline failed: %v", err)
			}

			if _, err := os.Stat(filepath.Join(checkout.Root, ".cipd")); !os.IsNotExist(err) {
				t.Errorf("expected standalone <root>/.cipd to be removed, got err=%v", err)
			}

			_, err := os.Stat(cacheMarker)
			if tc.wantReset && !os.IsNotExist(err) {
				t.Errorf("expected cache marker to be wiped on reset, got err=%v", err)
			}
			if !tc.wantReset && err != nil {
				t.Errorf("expected cache marker to be preserved in valid v2 cache, got err=%v", err)
			}

			versionBytes, err := os.ReadFile(filepath.Join(cacheDir, project.PackageCacheFormatVersionFileName))
			if err != nil {
				t.Fatalf("expected format version file to exist: %v", err)
			}
			if string(versionBytes) != fmt.Sprintf("%d\n", project.CurrentPackageCacheFormatVersion) {
				t.Errorf("unexpected format version file content: %q", string(versionBytes))
			}
		})
	}
}

// TestRunUnifiedPackageCachePipeline_RespectsHeldCacheLock verifies that if another
// process holds .cache.lock, RunUnifiedPackageCachePipeline fails fast without
// wiping legacy state or modifying the package cache directory.
func TestRunUnifiedPackageCachePipeline_RespectsHeldCacheLock(t *testing.T) {
	t.Parallel()
	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	cacheDir := checkout.PackageCacheDir()

	cacheMarker := filepath.Join(cacheDir, "instances", "iid-marker", "file")
	if err := os.MkdirAll(filepath.Dir(cacheMarker), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cacheMarker, []byte("cached"), 0644); err != nil {
		t.Fatal(err)
	}

	unlock, err := project.AcquireCacheLock(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	if err := project.RunUnifiedPackageCachePipeline(ctx, nil, 0); err == nil {
		t.Fatal("expected RunUnifiedPackageCachePipeline to fail when .cache.lock is held")
	}

	if _, err := os.Stat(cacheMarker); err != nil {
		t.Errorf("expected cache contents to remain untouched when lock acquisition fails, got err=%v", err)
	}
}

// TestWorkspaceDestination_RejectsRootPath verifies that an invalid destination path (e.g. ".")
// is rejected by validatePath before RemoveAll.
func TestWorkspaceDestination_RejectsRootPath(t *testing.T) {
	t.Parallel()
	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	cache := project.NewPackageCache(checkout.PackageCacheDir())

	inst := project.PackageCacheInstance{
		Name:       "test/root/pkg",
		Version:    "v1",
		InstanceID: "GvbSt6gklhdVYRp9r7bot-rllr0smxfv9rAElX3K798C",
	}
	dest := project.WorkspaceDestination{
		RelPath:   ".",
		Instances: []project.PackageCacheInstance{inst},
	}
	if err := dest.Link(ctx, checkout.Root, cache); err == nil {
		t.Errorf("expected WorkspaceDestination.Link to reject root path '.'")
	}
}
