// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/jiritest/xtest"
)

func TestGroupProjectsByDepth(t *testing.T) {
	t.Parallel()
	rootPath := "/root"
	projects := []Project{
		{Name: "p1", Path: "/root/p1"},
		{Name: "p2", Path: "/root/p1/p2"},
		{Name: "p3", Path: "/root/p3"},
		{Name: "p4", Path: "/root/p3/p4/p5"},
	}

	groups, depths, err := groupProjectsByDepth(projects, rootPath)
	if err != nil {
		t.Fatalf("groupProjectsByDepth failed: %v", err)
	}

	expectedDepths := []int{1, 2, 3}
	if !reflect.DeepEqual(depths, expectedDepths) {
		t.Errorf("Expected depths %v, got %v", expectedDepths, depths)
	}

	expectedGroups := map[int][]Project{
		1: {
			{Name: "p1", Path: "/root/p1"},
			{Name: "p3", Path: "/root/p3"},
		},
		2: {
			{Name: "p2", Path: "/root/p1/p2"},
		},
		3: {
			{Name: "p4", Path: "/root/p3/p4/p5"},
		},
	}

	if len(groups) != len(expectedGroups) {
		t.Errorf("Expected %d groups, got %d", len(expectedGroups), len(groups))
	}

	for depth, expectedProjs := range expectedGroups {
		projs, ok := groups[depth]
		if !ok {
			t.Errorf("Expected group for depth %d, but none found", depth)
			continue
		}
		if len(projs) != len(expectedProjs) {
			t.Errorf("Expected %d projects for depth %d, got %d", len(expectedProjs), depth, len(projs))
			continue
		}
		for i, expectedProj := range expectedProjs {
			if projs[i].Name != expectedProj.Name || projs[i].Path != expectedProj.Path {
				t.Errorf("Expected project %v at index %d of depth %d, got %v", expectedProj, i, depth, projs[i])
			}
		}
	}
}

func TestRunProjectsParallel(t *testing.T) {
	t.Parallel()
	checkout := &jiri.Checkout{}
	checkout.Jobs = 2

	projects := []Project{
		{Name: "p1"},
		{Name: "p2"},
		{Name: "p3"},
	}

	// Test successful run
	var mu sync.Mutex
	var processed []string
	err := runProjectsParallel(jiri.WithCheckout(t.Context(), checkout), projects, func(p Project) error {
		mu.Lock()
		processed = append(processed, p.Name)
		mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatalf("runProjectsParallel failed: %v", err)
	}

	if len(processed) != 3 {
		t.Errorf("Expected 3 projects to be processed, got %v", processed)
	}

	// Test error collection
	err = runProjectsParallel(jiri.WithCheckout(t.Context(), checkout), projects, func(p Project) error {
		if p.Name == "p2" || p.Name == "p3" {
			return errors.New("error: " + p.Name)
		}
		return nil
	})
	if err == nil {
		t.Fatalf("Expected runProjectsParallel to fail, but it succeeded")
	}

	errMsg := err.Error()
	if errMsg != "error: p2\nerror: p3" && errMsg != "error: p3\nerror: p2" {
		t.Errorf("Unexpected error message: %q", errMsg)
	}
}

func TestRunProjectsParallelWithDepth(t *testing.T) {
	t.Parallel()
	checkout := &jiri.Checkout{}
	checkout.Jobs = 2

	rootPath := "/root"
	projects := []Project{
		{Name: "p1", Path: "/root/p1"},
		{Name: "p2", Path: "/root/p1/p2"},
		{Name: "p3", Path: "/root/p3"},
		{Name: "p4", Path: "/root/p3/p4/p5"},
	}

	// Test normal order (shallower to deeper)
	var mu sync.Mutex
	var processed []string
	err := runProjectsParallelWithDepth(jiri.WithCheckout(t.Context(), checkout), projects, rootPath, false /*reverse*/, func(p Project) error {
		mu.Lock()
		processed = append(processed, p.Name)
		mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatalf("runProjectsParallelWithDepth failed: %v", err)
	}

	// We expect p1 and p3 (depth 1) to be processed before p2 (depth 2), which is processed before p4 (depth 3).
	p1Index, p2Index, p3Index, p4Index := -1, -1, -1, -1
	for i, name := range processed {
		switch name {
		case "p1":
			p1Index = i
		case "p2":
			p2Index = i
		case "p3":
			p3Index = i
		case "p4":
			p4Index = i
		}
	}

	if p1Index > p2Index || p3Index > p2Index {
		t.Errorf("Expected p1/p3 to be processed before p2. Order: %v", processed)
	}
	if p2Index > p4Index {
		t.Errorf("Expected p2 to be processed before p4. Order: %v", processed)
	}

	// Test reverse order (deeper to shallower)
	processed = nil
	err = runProjectsParallelWithDepth(jiri.WithCheckout(t.Context(), checkout), projects, rootPath, true /*reverse*/, func(p Project) error {
		mu.Lock()
		processed = append(processed, p.Name)
		mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatalf("runProjectsParallelWithDepth failed: %v", err)
	}

	// We expect p4 (depth 3) to be processed before p2 (depth 2), which is processed before p1/p3 (depth 1).
	for i, name := range processed {
		switch name {
		case "p1":
			p1Index = i
		case "p2":
			p2Index = i
		case "p3":
			p3Index = i
		case "p4":
			p4Index = i
		}
	}

	if p4Index > p2Index {
		t.Errorf("Expected p4 to be processed before p2 (reverse). Order: %v", processed)
	}
	if p2Index > p1Index || p2Index > p3Index {
		t.Errorf("Expected p2 to be processed before p1/p3 (reverse). Order: %v", processed)
	}
}

// TestCollectWorkspaceDestinations_SortedPaths verifies that collectWorkspaceDestinations
// returns workspace destinations in deterministic lexicographically sorted order so parent
// directories always precede nested child directories.
func TestCollectWorkspaceDestinations_SortedPaths(t *testing.T) {
	t.Parallel()
	ctx := xtest.NewContext(t)

	pkg1 := Package{
		Name:      "pkg1",
		Path:      "prebuilt/foo/subtools",
		Version:   "v1",
		Instances: []PackageInstance{{Name: "pkg1", ID: "id1"}},
	}
	pkg2 := Package{
		Name:      "pkg2",
		Path:      "prebuilt/foo",
		Version:   "v1",
		Instances: []PackageInstance{{Name: "pkg2", ID: "id2"}},
	}
	pkg3 := Package{
		Name:      "pkg3",
		Path:      "prebuilt/bar",
		Version:   "v1",
		Instances: []PackageInstance{{Name: "pkg3", ID: "id3"}},
	}
	pkg4 := Package{
		Name:      "pkg4",
		Path:      "prebuilt/aaa",
		Version:   "v1",
		Instances: []PackageInstance{{Name: "pkg4", ID: "id4"}},
	}
	pkgs := Packages{
		pkg1.Key(): pkg1,
		pkg2.Key(): pkg2,
		pkg3.Key(): pkg3,
		pkg4.Key(): pkg4,
	}

	dests, err := collectWorkspaceDestinations(ctx, pkgs)
	if err != nil {
		t.Fatalf("collectWorkspaceDestinations failed: %v", err)
	}

	var paths []string
	for _, d := range dests {
		paths = append(paths, d.RelPath)
	}

	expected := []string{
		"prebuilt/aaa",
		"prebuilt/bar",
		"prebuilt/foo",
		"prebuilt/foo/subtools",
	}

	if !reflect.DeepEqual(paths, expected) {
		t.Errorf("expected sorted destinations %v, got %v", expected, paths)
	}
}

func TestRunProjectsParallelStopsWhenCanceled(t *testing.T) {
	t.Parallel()
	checkout := &jiri.Checkout{Jobs: 2}
	ctx, cancel := context.WithCancel(jiri.WithCheckout(t.Context(), checkout))
	cancel()

	var called atomic.Bool
	err := runProjectsParallel(ctx, []Project{{Name: "p1"}, {Name: "p2"}}, func(p Project) error {
		called.Store(true)
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("runProjectsParallel() = %v, want %s", err, context.Canceled)
	}
	if called.Load() {
		t.Errorf("runProjectsParallel() ran a task after ctx was canceled")
	}
}

func TestGetWorkspaceContext_InheritsParentPrebuiltConfig(t *testing.T) {
	t.Parallel()
	ctx := xtest.NewContext(t)
	parentRoot := t.TempDir()
	wtRoot := t.TempDir()

	if err := os.MkdirAll(filepath.Join(parentRoot, jiri.RootMetaDir), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wtRoot, jiri.RootMetaDir), 0755); err != nil {
		t.Fatal(err)
	}

	// Simulate a worktree created when parent was using "cipd", after which parent was reconfigured to "rbe-casfs".
	parentCfg := &jiri.Config{
		PrebuiltProvider:   "rbe-casfs",
		PrebuiltTTLRefresh: "48h",
		RBEInstance:        "projects/fuchsia/instances/default",
		RBEService:         "remotebuildexecution.googleapis.com:443",
		ABFSCacheDir:       "/var/cache/abfs",
	}
	if err := parentCfg.Write(filepath.Join(parentRoot, jiri.RootMetaDir, jiri.ConfigFile)); err != nil {
		t.Fatal(err)
	}
	wtCfg := &jiri.Config{
		WorktreeParentRoot: parentRoot,
		PrebuiltProvider:   "cipd",
	}
	if err := wtCfg.Write(filepath.Join(wtRoot, jiri.RootMetaDir, jiri.ConfigFile)); err != nil {
		t.Fatal(err)
	}

	wtCheckout, err := getWorkspaceContext(ctx, wtRoot)
	if err != nil {
		t.Fatalf("getWorkspaceContext failed: %v", err)
	}
	if wtCheckout.PrebuiltProvider != "rbe-casfs" {
		t.Errorf("wtCheckout.PrebuiltProvider = %q, want %q", wtCheckout.PrebuiltProvider, "rbe-casfs")
	}
	if wtCheckout.PrebuiltTTLRefresh != 48*time.Hour {
		t.Errorf("wtCheckout.PrebuiltTTLRefresh = %v, want 48h", wtCheckout.PrebuiltTTLRefresh)
	}
	if wtCheckout.RBEInstance != parentCfg.RBEInstance || wtCheckout.RBEService != parentCfg.RBEService || wtCheckout.ABFSCacheDir != parentCfg.ABFSCacheDir {
		t.Errorf("wtCheckout RBE/ABFS fields = (%q, %q, %q), want (%q, %q, %q)",
			wtCheckout.RBEInstance, wtCheckout.RBEService, wtCheckout.ABFSCacheDir,
			parentCfg.RBEInstance, parentCfg.RBEService, parentCfg.ABFSCacheDir)
	}
}

func TestProjectKeyStrictWeakOrdering(t *testing.T) {
	t.Parallel()

	a := ProjectKey{name: "proj2", remote: "remote1"}
	b := ProjectKey{name: "proj1", remote: "remote2"}
	if a.Less(b) && b.Less(a) {
		t.Errorf("Strict weak ordering asymmetry violated for %v and %v: both Less(a,b) and Less(b,a) are true", a, b)
	}
	if !b.Less(a) || a.Less(b) {
		t.Errorf("Expected %v < %v, got b.Less(a)=%v, a.Less(b)=%v", b, a, b.Less(a), a.Less(b))
	}

	keys := []ProjectKey{
		{name: "a", remote: "b"},
		{name: "b", remote: "a"},
		{name: "a", remote: "a"},
		{name: "b", remote: "b"},
		{name: "", remote: "a"},
		{name: "a", remote: ""},
	}

	for _, k1 := range keys {
		for _, k2 := range keys {
			if k1 == k2 {
				if k1.Less(k2) {
					t.Errorf("Reflexivity violated: %v Less %v", k1, k2)
				}
				continue
			}
			if k1.Less(k2) && k2.Less(k1) {
				t.Errorf("Asymmetry violated: %v Less %v AND %v Less %v", k1, k2, k2, k1)
			}
			for _, k3 := range keys {
				if k1.Less(k2) && k2.Less(k3) && !k1.Less(k3) {
					t.Errorf("Transitivity violated: %v Less %v AND %v Less %v BUT NOT %v Less %v", k1, k2, k2, k3, k1, k3)
				}
			}
		}
	}

	projs := make(Projects, len(keys))
	for _, k := range keys {
		projs[k] = Project{Name: k.name, Remote: k.remote, ComputedKey: k}
	}
	gotSorted := sortedProjectKeys(projs)
	wantSorted := []ProjectKey{
		{name: "", remote: "a"},
		{name: "a", remote: ""},
		{name: "a", remote: "a"},
		{name: "a", remote: "b"},
		{name: "b", remote: "a"},
		{name: "b", remote: "b"},
	}
	if !slices.Equal(gotSorted, wantSorted) {
		t.Errorf("sortedProjectKeys() = %v, want %v", gotSorted, wantSorted)
	}
}

func TestGetWorkspaceContext(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	srcCheckout := jiri.CheckoutFromContext(ctx)
	customPkgCache, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srcCheckout.WorktreeParentRoot = "/some/parent"
	srcCheckout.WorktreeCurrentUpdateID = "snap-1"
	if err := srcCheckout.ApplyConfig(&jiri.Config{
		KeepGitHooks:      true,
		RewriteSsoToHttps: true,
		FetchingAttrs:     "internal",
		ExcludeDirs:       []string{"custom_out"},
		PackageCachePath:  customPkgCache,
	}); err != nil {
		t.Fatal(err)
	}

	t.Run("resets config fields when target workspace has no config file", func(t *testing.T) {
		t.Parallel()
		otherRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(otherRoot, jiri.RootMetaDir), 0o755); err != nil {
			t.Fatal(err)
		}
		wsCheckout, err := getWorkspaceContext(ctx, otherRoot)
		if err != nil {
			t.Fatalf("getWorkspaceContext() failed: %v", err)
		}
		if wsCheckout.Root != otherRoot {
			t.Errorf("Root = %q, want %q", wsCheckout.Root, otherRoot)
		}
		if wsCheckout.WorktreeParentRoot != "" || wsCheckout.WorktreeCurrentUpdateID != "" {
			t.Errorf("worktree identity leaked: parent=%q, updateID=%q", wsCheckout.WorktreeParentRoot, wsCheckout.WorktreeCurrentUpdateID)
		}
		if wsCheckout.KeepGitHooks || wsCheckout.RewriteSsoToHttps || wsCheckout.FetchingAttrs != "" {
			t.Errorf("config fields leaked onto wsCheckout: %+v", wsCheckout)
		}
		if !slices.Equal(wsCheckout.ExcludeDirs, []string{"out", "prebuilt"}) {
			t.Errorf("ExcludeDirs = %v, want [out prebuilt]", wsCheckout.ExcludeDirs)
		}
		wantPkgCache := filepath.Join(otherRoot, jiri.RootMetaDir, "packages")
		if got := wsCheckout.PackageCacheDir(); got != wantPkgCache {
			t.Errorf("PackageCacheDir() = %q, want %q", got, wantPkgCache)
		}
	})

	t.Run("propagates non-ENOENT config read error", func(t *testing.T) {
		t.Parallel()
		badRoot := t.TempDir()
		cfgPath := filepath.Join(badRoot, jiri.RootMetaDir, jiri.ConfigFile)
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, []byte("<<<invalid xml"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := getWorkspaceContext(ctx, badRoot); err == nil {
			t.Fatal("expected error for malformed config XML, got nil")
		}
	})
}
