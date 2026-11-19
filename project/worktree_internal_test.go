// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cipd"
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

func TestResolveProjectGitDirs(t *testing.T) {
	t.Parallel()

	writeTestFile := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	testCases := []struct {
		name  string
		setup func(t *testing.T, baseDir string) (projPath, wantGitDir, wantCommonDir string)
		want  bool
	}{
		{
			name: "standalone git directory",
			setup: func(t *testing.T, baseDir string) (string, string, string) {
				t.Helper()
				projDir := filepath.Join(baseDir, "repo")
				gitDir := filepath.Join(projDir, ".git")
				writeTestFile(t, filepath.Join(gitDir, "HEAD"), "0123456789abcdef0123456789abcdef01234567\n")
				writeTestFile(t, filepath.Join(gitDir, jiri.ProjectMetaDir, jiri.ProjectMetaFile), "<project/>\n")
				return projDir, gitDir, gitDir
			},
			want: true,
		},
		{
			name: "worktree gitdir pointer with relative commondir",
			setup: func(t *testing.T, baseDir string) (string, string, string) {
				t.Helper()
				parentGit := filepath.Join(baseDir, "parent", ".git")
				wtGitDir := filepath.Join(parentGit, "worktrees", "wt1")
				wtProj := filepath.Join(baseDir, "wt", "repo")
				writeTestFile(t, filepath.Join(wtGitDir, "HEAD"), "0123456789abcdef0123456789abcdef01234567\n")
				writeTestFile(t, filepath.Join(wtGitDir, "commondir"), "../..\n")
				writeTestFile(t, filepath.Join(parentGit, jiri.ProjectMetaDir, jiri.ProjectMetaFile), "<project/>\n")
				writeTestFile(t, filepath.Join(wtProj, ".git"), fmt.Sprintf("gitdir: %s\n", wtGitDir))
				return wtProj, wtGitDir, parentGit
			},
			want: true,
		},
		{
			name: "worktree relative gitdir pointer with absolute commondir",
			setup: func(t *testing.T, baseDir string) (string, string, string) {
				t.Helper()
				parentGit := filepath.Join(baseDir, "parent", ".git")
				wtGitDir := filepath.Join(parentGit, "worktrees", "wt1")
				wtProj := filepath.Join(baseDir, "wt", "repo")
				writeTestFile(t, filepath.Join(wtGitDir, "HEAD"), "0123456789abcdef0123456789abcdef01234567\n")
				writeTestFile(t, filepath.Join(wtGitDir, "commondir"), parentGit+"\n")
				writeTestFile(t, filepath.Join(parentGit, jiri.ProjectMetaDir, jiri.ProjectMetaFile), "<project/>\n")
				relGitDir, err := filepath.Rel(wtProj, wtGitDir)
				if err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, filepath.Join(wtProj, ".git"), fmt.Sprintf("gitdir: %s\n", relGitDir))
				return wtProj, wtGitDir, parentGit
			},
			want: true,
		},
		{
			name: "missing HEAD returns false",
			setup: func(t *testing.T, baseDir string) (string, string, string) {
				t.Helper()
				projDir := filepath.Join(baseDir, "repo")
				writeTestFile(t, filepath.Join(projDir, ".git", jiri.ProjectMetaDir, jiri.ProjectMetaFile), "<project/>\n")
				return projDir, "", ""
			},
			want: false,
		},
		{
			name: "missing jiri metadata returns false",
			setup: func(t *testing.T, baseDir string) (string, string, string) {
				t.Helper()
				projDir := filepath.Join(baseDir, "repo")
				writeTestFile(t, filepath.Join(projDir, ".git", "HEAD"), "0123456789abcdef0123456789abcdef01234567\n")
				return projDir, "", ""
			},
			want: false,
		},
		{
			name: "invalid gitlink file returns false",
			setup: func(t *testing.T, baseDir string) (string, string, string) {
				t.Helper()
				projDir := filepath.Join(baseDir, "repo")
				writeTestFile(t, filepath.Join(projDir, ".git"), "not-a-gitdir\n")
				return projDir, "", ""
			},
			want: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			baseDir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			projPath, wantGitDir, wantCommonDir := tc.setup(t, baseDir)
			gotGitDir, gotCommonDir, gotOK := resolveProjectGitDirs(projPath)
			if gotOK != tc.want {
				t.Fatalf("resolveProjectGitDirs() ok = %v, want %v", gotOK, tc.want)
			}
			if tc.want {
				if gotGitDir != wantGitDir {
					t.Errorf("gitDir = %q, want %q", gotGitDir, wantGitDir)
				}
				if gotCommonDir != wantCommonDir {
					t.Errorf("commonGitDir = %q, want %q", gotCommonDir, wantCommonDir)
				}
			}
		})
	}
}

func TestReadLooseOrPackedRef(t *testing.T) {
	t.Parallel()

	const (
		shaA = "1111111111111111111111111111111111111111"
		shaB = "2222222222222222222222222222222222222222"
		shaC = "3333333333333333333333333333333333333333"
	)

	testCases := []struct {
		name       string
		ref        string
		hasLoose   bool
		looseValue string
		packedRefs string
		wantVal    string
		wantOK     bool
	}{
		{
			name:       "loose hex ref",
			ref:        "JIRI_HEAD",
			hasLoose:   true,
			looseValue: shaA + "\n",
			wantVal:    shaA,
			wantOK:     true,
		},
		{
			name:       "loose ref shadows packed-refs",
			ref:        "refs/remotes/jiri/head",
			hasLoose:   true,
			looseValue: shaA + "\n",
			packedRefs: shaB + " refs/remotes/jiri/head\n",
			wantVal:    shaA,
			wantOK:     true,
		},
		{
			name:       "symbolic loose ref does not fall through to packed-refs",
			ref:        "JIRI_HEAD",
			hasLoose:   true,
			looseValue: "ref: refs/remotes/jiri/head\n",
			packedRefs: shaB + " JIRI_HEAD\n",
			wantVal:    "",
			wantOK:     false,
		},
		{
			name:       "non-hex loose ref does not fall through to packed-refs",
			ref:        "refs/remotes/jiri/head",
			hasLoose:   true,
			looseValue: "not-a-sha\n",
			packedRefs: shaB + " refs/remotes/jiri/head\n",
			wantVal:    "",
			wantOK:     false,
		},
		{
			name: "packed-refs with comments and peeled tag lines",
			ref:  "refs/remotes/jiri/head",
			packedRefs: "# pack-refs with: peeled fully-peeled sorted\n" +
				shaC + " refs/tags/v1.0\n" +
				"^" + shaA + "\n" +
				shaC + " refs/remotes/other/jiri/head\n" +
				shaB + " refs/remotes/jiri/head\n",
			wantVal: shaB,
			wantOK:  true,
		},
		{
			name:       "ref absent in both loose and packed-refs",
			ref:        "refs/remotes/jiri/head",
			packedRefs: shaA + " refs/remotes/origin/main\n",
			wantVal:    "",
			wantOK:     false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			baseDir := t.TempDir()
			commonDir := t.TempDir()
			if tc.hasLoose {
				loosePath := filepath.Join(baseDir, filepath.FromSlash(tc.ref))
				if err := os.MkdirAll(filepath.Dir(loosePath), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(loosePath, []byte(tc.looseValue), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.packedRefs != "" {
				if err := os.WriteFile(filepath.Join(commonDir, "packed-refs"), []byte(tc.packedRefs), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			gotVal, gotOK := readLooseOrPackedRef(baseDir, commonDir, tc.ref)
			if gotOK != tc.wantOK || gotVal != tc.wantVal {
				t.Errorf("readLooseOrPackedRef() = (%q, %v), want (%q, %v)", gotVal, gotOK, tc.wantVal, tc.wantOK)
			}
		})
	}
}

func TestJiriRevisionFilesUpToDate(t *testing.T) {
	t.Parallel()

	const (
		rev1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		rev2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)

	testCases := []struct {
		name           string
		expectedRev    string
		jiriHead       string
		remoteJiriHead string
		packedRefs     string
		hasLastBase    bool
		want           bool
	}{
		{
			name:           "up to date loose refs",
			expectedRev:    rev1,
			jiriHead:       rev1,
			remoteJiriHead: rev1,
			want:           true,
		},
		{
			name:        "up to date with packed refs/remotes/jiri/head",
			expectedRev: rev1,
			jiriHead:    rev1,
			packedRefs:  rev1 + " refs/remotes/jiri/head\n",
			want:        true,
		},
		{
			name:           "JIRI_LAST_BASE present requires cleanup",
			expectedRev:    rev1,
			jiriHead:       rev1,
			remoteJiriHead: rev1,
			hasLastBase:    true,
			want:           false,
		},
		{
			name:           "stale JIRI_HEAD",
			expectedRev:    rev1,
			jiriHead:       rev2,
			remoteJiriHead: rev1,
			want:           false,
		},
		{
			name:           "stale refs/remotes/jiri/head",
			expectedRev:    rev1,
			jiriHead:       rev1,
			remoteJiriHead: rev2,
			want:           false,
		},
		{
			name:           "non-hex expectedRev",
			expectedRev:    "HEAD",
			jiriHead:       rev1,
			remoteJiriHead: rev1,
			want:           false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := xtest.NewContext(t)
			projPath := t.TempDir()
			gitDir := t.TempDir()
			commonDir := t.TempDir()

			if tc.jiriHead != "" {
				if err := os.WriteFile(filepath.Join(gitDir, "JIRI_HEAD"), []byte(tc.jiriHead+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.remoteJiriHead != "" {
				refPath := filepath.Join(commonDir, "refs", "remotes", "jiri", "head")
				if err := os.MkdirAll(filepath.Dir(refPath), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(refPath, []byte(tc.remoteJiriHead+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.packedRefs != "" {
				if err := os.WriteFile(filepath.Join(commonDir, "packed-refs"), []byte(tc.packedRefs), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.hasLastBase {
				if err := os.WriteFile(filepath.Join(gitDir, "JIRI_LAST_BASE"), []byte(rev2+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			got := jiriRevisionFilesUpToDate(ctx, projPath, gitDir, commonDir, tc.expectedRev)
			if got != tc.want {
				t.Errorf("jiriRevisionFilesUpToDate() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSyncWorktreeManifest(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		setup       func(t *testing.T, parentRoot, wtRoot string)
		wantChanged bool
		verify      func(t *testing.T, parentRoot, wtRoot string)
	}{
		{
			name: "replaces read-only 0444 manifest atomically",
			setup: func(t *testing.T, parentRoot, wtRoot string) {
				t.Helper()
				parentManifest := filepath.Join(parentRoot, jiri.JiriManifestFile)
				if err := os.WriteFile(parentManifest, []byte("<manifest>v2</manifest>\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(parentManifest, 0o444); err != nil {
					t.Fatal(err)
				}
				wtManifest := filepath.Join(wtRoot, jiri.JiriManifestFile)
				if err := os.WriteFile(wtManifest, []byte("<manifest>v1</manifest>\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(wtManifest, 0o444); err != nil {
					t.Fatal(err)
				}
			},
			wantChanged: true,
			verify: func(t *testing.T, parentRoot, wtRoot string) {
				t.Helper()
				wtManifest := filepath.Join(wtRoot, jiri.JiriManifestFile)
				data, err := os.ReadFile(wtManifest)
				if err != nil {
					t.Fatal(err)
				}
				if string(data) != "<manifest>v2</manifest>\n" {
					t.Errorf("got %q, want v2 manifest", string(data))
				}
				fi, err := os.Lstat(wtManifest)
				if err != nil {
					t.Fatal(err)
				}
				if fi.Mode().Perm() != 0o444 {
					t.Errorf("perm = %o, want 0444", fi.Mode().Perm())
				}
			},
		},
		{
			name: "skips rewrite when regular file content matches",
			setup: func(t *testing.T, parentRoot, wtRoot string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(parentRoot, jiri.JiriManifestFile), []byte("<manifest/>\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(wtRoot, jiri.JiriManifestFile), []byte("<manifest/>\n"), 0o444); err != nil {
					t.Fatal(err)
				}
			},
			wantChanged: false,
		},
		{
			name: "replaces symlink with regular file without modifying symlink target",
			setup: func(t *testing.T, parentRoot, wtRoot string) {
				t.Helper()
				external := filepath.Join(parentRoot, "external.xml")
				if err := os.WriteFile(external, []byte("<manifest>external</manifest>\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(external, filepath.Join(wtRoot, jiri.JiriManifestFile)); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(parentRoot, jiri.JiriManifestFile), []byte("<manifest>inline</manifest>\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantChanged: true,
			verify: func(t *testing.T, parentRoot, wtRoot string) {
				t.Helper()
				fi, err := os.Lstat(filepath.Join(wtRoot, jiri.JiriManifestFile))
				if err != nil {
					t.Fatal(err)
				}
				if !fi.Mode().IsRegular() {
					t.Errorf("expected regular file, got mode %v", fi.Mode())
				}
			},
		},
		{
			name: "preserves valid in-checkout relative symlink",
			setup: func(t *testing.T, parentRoot, wtRoot string) {
				t.Helper()
				relTarget := filepath.Join("integration", "fuchsia", "minimal")
				for _, item := range []struct {
					root    string
					content string
				}{
					{parentRoot, "<manifest>parent</manifest>\n"},
					{wtRoot, "<manifest>worktree</manifest>\n"},
				} {
					full := filepath.Join(item.root, relTarget)
					if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(full, []byte(item.content), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Symlink(relTarget, filepath.Join(parentRoot, jiri.JiriManifestFile)); err != nil {
					t.Fatal(err)
				}
			},
			wantChanged: true,
			verify: func(t *testing.T, parentRoot, wtRoot string) {
				t.Helper()
				wtManifest := filepath.Join(wtRoot, jiri.JiriManifestFile)
				wantRel := filepath.Join("integration", "fuchsia", "minimal")
				gotTarget, err := os.Readlink(wtManifest)
				if err != nil {
					t.Fatal(err)
				}
				if gotTarget != wantRel {
					t.Errorf("Readlink() = %q, want %q", gotTarget, wantRel)
				}
				data, err := os.ReadFile(wtManifest)
				if err != nil {
					t.Fatal(err)
				}
				if string(data) != "<manifest>worktree</manifest>\n" {
					t.Errorf("manifest content = %q, want worktree content", string(data))
				}
				if changed, err := syncWorktreeManifest(parentRoot, wtRoot); err != nil || changed {
					t.Errorf("second syncWorktreeManifest() = (%v, %v), want (false, nil)", changed, err)
				}
			},
		},
		{
			name: "rewrites parent-only relative symlink to parent target",
			setup: func(t *testing.T, parentRoot, wtRoot string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(parentRoot, "local_only.xml"), []byte("<manifest>parent-only</manifest>\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("local_only.xml", filepath.Join(parentRoot, jiri.JiriManifestFile)); err != nil {
					t.Fatal(err)
				}
			},
			wantChanged: true,
			verify: func(t *testing.T, parentRoot, wtRoot string) {
				t.Helper()
				wtManifest := filepath.Join(wtRoot, jiri.JiriManifestFile)
				wantTarget := filepath.Join(parentRoot, "local_only.xml")
				gotTarget, err := os.Readlink(wtManifest)
				if err != nil {
					t.Fatal(err)
				}
				if gotTarget != wantTarget {
					t.Errorf("Readlink() = %q, want %q", gotTarget, wantTarget)
				}
				data, err := os.ReadFile(wtManifest)
				if err != nil {
					t.Fatal(err)
				}
				if string(data) != "<manifest>parent-only</manifest>\n" {
					t.Errorf("manifest content = %q, want parent-only content", string(data))
				}
				if changed, err := syncWorktreeManifest(parentRoot, wtRoot); err != nil || changed {
					t.Errorf("second syncWorktreeManifest() = (%v, %v), want (false, nil)", changed, err)
				}
			},
		},
		{
			name: "rewrites external relative symlink to resolved path",
			setup: func(t *testing.T, parentRoot, wtRoot string) {
				t.Helper()
				extManifest := filepath.Join(filepath.Dir(parentRoot), "manifests", "v1.xml")
				if err := os.MkdirAll(filepath.Dir(extManifest), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(extManifest, []byte("<manifest>external-rel</manifest>\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				relLink := filepath.Join("..", "manifests", "v1.xml")
				if err := os.Symlink(relLink, filepath.Join(parentRoot, jiri.JiriManifestFile)); err != nil {
					t.Fatal(err)
				}
			},
			wantChanged: true,
			verify: func(t *testing.T, parentRoot, wtRoot string) {
				t.Helper()
				wtManifest := filepath.Join(wtRoot, jiri.JiriManifestFile)
				wantTarget := filepath.Join(filepath.Dir(parentRoot), "manifests", "v1.xml")
				gotTarget, err := os.Readlink(wtManifest)
				if err != nil {
					t.Fatal(err)
				}
				if gotTarget != wantTarget {
					t.Errorf("Readlink() = %q, want %q", gotTarget, wantTarget)
				}
				data, err := os.ReadFile(wtManifest)
				if err != nil {
					t.Fatal(err)
				}
				if string(data) != "<manifest>external-rel</manifest>\n" {
					t.Errorf("manifest content = %q, want external-rel content", string(data))
				}
				if changed, err := syncWorktreeManifest(parentRoot, wtRoot); err != nil || changed {
					t.Errorf("second syncWorktreeManifest() = (%v, %v), want (false, nil)", changed, err)
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			baseDir := t.TempDir()
			parentRoot := filepath.Join(baseDir, "parent")
			wtRoot := filepath.Join(parentRoot, jiri.RootMetaDir, "worktrees", "wt1")
			if err := os.MkdirAll(parentRoot, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(wtRoot, 0o755); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, parentRoot, wtRoot)
			changed, err := syncWorktreeManifest(parentRoot, wtRoot)
			if err != nil {
				t.Fatalf("syncWorktreeManifest() failed: %v", err)
			}
			if changed != tc.wantChanged {
				t.Errorf("changed = %v, want %v", changed, tc.wantChanged)
			}
			entries, err := os.ReadDir(wtRoot)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".jiri_manifest.tmp") {
					t.Errorf("unexpected leftover temp file in wtRoot: %s", e.Name())
				}
			}
			if tc.verify != nil {
				tc.verify(t, parentRoot, wtRoot)
			}
		})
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

func TestTryLinkPackagesFromParentCacheAttributesAndTrailingSlash(t *testing.T) {
	t.Parallel()

	const instID = "0123456789abcdef0123456789abcdef01234567"
	pkgName := fmt.Sprintf("fuchsia/tools/tool/%s/", cipd.CurrentPlatform)

	testCases := []struct {
		name               string
		parentAttrsJSON    string
		parentPrebuiltJSON string
		wtFetchingAttrs    string
		wtPrebuiltProvider string
		parentVirtualized  bool
		internalPkg        bool
		wantOK             bool
		wantLinked         bool
	}{
		{
			name:            "matching attribute set in different order and trailing slash in instance name",
			parentAttrsJSON: `["extra", "internal"]`,
			wtFetchingAttrs: "+internal,extra",
			wantOK:          true,
			wantLinked:      true,
		},
		{
			name:            "mismatched parent attributes falls back",
			parentAttrsJSON: `["internal"]`,
			wtFetchingAttrs: "internal,extra",
			wantOK:          false,
		},
		{
			name:            "null attributes.json falls back",
			parentAttrsJSON: `null`,
			wtFetchingAttrs: "",
			wantOK:          false,
		},
		{
			name:               "rbe-casfs prebuilt provider falls back without touching cipd cache",
			parentAttrsJSON:    `[]`,
			wtFetchingAttrs:    "",
			wtPrebuiltProvider: "rbe-casfs",
			wantOK:             false,
		},
		{
			name:              "virtualized parent stamp falls back",
			parentAttrsJSON:   `[]`,
			wtFetchingAttrs:   "",
			parentVirtualized: true,
			wantOK:            false,
		},
		{
			name:               "empty prebuilt.json with internal package falls back",
			parentAttrsJSON:    `[]`,
			parentPrebuiltJSON: `{}`,
			internalPkg:        true,
			wantOK:             false,
		},
		{
			name:               "internal_access false skips internal package even with leftover parent stamp",
			parentAttrsJSON:    `[]`,
			parentPrebuiltJSON: `{"internal_access": false}`,
			internalPkg:        true,
			wantOK:             true,
			wantLinked:         false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := xtest.NewContext(t)
			parentRoot := t.TempDir()
			wtRoot := t.TempDir()

			parentCheckout := &jiri.Checkout{
				Root:             parentRoot,
				PrebuiltJSON:     "prebuilt.json",
				FetchingAttrs:    tc.wtFetchingAttrs,
				PrebuiltProvider: tc.wtPrebuiltProvider,
			}
			wtCheckout := &jiri.Checkout{
				Root:               wtRoot,
				WorktreeParentRoot: parentRoot,
				PrebuiltJSON:       "prebuilt.json",
				FetchingAttrs:      tc.wtFetchingAttrs,
				PrebuiltProvider:   tc.wtPrebuiltProvider,
			}
			wtCtx := jiri.WithCheckout(ctx, wtCheckout)

			if err := os.MkdirAll(parentCheckout.RootMetaDir(), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(parentCheckout.RootMetaDir(), jiri.AttrsJSON), []byte(tc.parentAttrsJSON), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.parentPrebuiltJSON != "" {
				if err := os.WriteFile(filepath.Join(parentCheckout.RootMetaDir(), parentCheckout.PrebuiltJSON), []byte(tc.parentPrebuiltJSON), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			inst := PackageCacheInstance{
				Name:       pkgName,
				Version:    "version:1",
				InstanceID: instID,
			}
			cache := NewPackageCache(wtCheckout.PackageCacheDir())
			if tc.wtPrebuiltProvider != "rbe-casfs" {
				if err := os.MkdirAll(cache.Root(), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := cache.writeFormatVersion(); err != nil {
					t.Fatal(err)
				}
				instDir := cache.InstanceDir(inst)
				if err := os.MkdirAll(instDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(instDir, "tool-bin"), []byte("binary"), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			parentDest := filepath.Join(parentRoot, "prebuilt", "tool")
			if err := os.MkdirAll(parentDest, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := NewCacheStamp(parentDest).WriteWithMode(WorkspaceDestination{
				RelPath:   "prebuilt/tool",
				Instances: []PackageCacheInstance{inst},
			}, tc.parentVirtualized, nil); err != nil {
				t.Fatal(err)
			}

			pkg := Package{
				Name:      pkgName,
				Path:      "prebuilt/tool",
				Version:   "version:1",
				Internal:  tc.internalPkg,
				Instances: []PackageInstance{{Name: pkgName, ID: instID}},
			}
			pkgs := Packages{pkg.Key(): pkg}

			pkgsWAccess, changed, ok, err := tryLinkPackagesFromParentCache(wtCtx, parentCheckout, pkgs, tc.internalPkg)
			if err != nil {
				t.Fatalf("tryLinkPackagesFromParentCache() error = %v", err)
			}
			if ok != tc.wantOK {
				t.Fatalf("tryLinkPackagesFromParentCache() ok = %v, want %v", ok, tc.wantOK)
			}
			if tc.wtPrebuiltProvider == "rbe-casfs" {
				if _, err := os.Stat(cache.Root()); !os.IsNotExist(err) {
					t.Errorf("expected rbe-casfs not to create CIPD cache dir %s", cache.Root())
				}
			}
			if tc.wantOK {
				if changed != tc.wantLinked {
					t.Errorf("changed = %v, want %v", changed, tc.wantLinked)
				}
				if tc.wantLinked {
					if _, err := os.Stat(filepath.Join(wtRoot, "prebuilt", "tool", "tool-bin")); err != nil {
						t.Errorf("expected hardlinked binary in worktree: %v", err)
					}
					if _, changedAgain, okAgain, err := tryLinkPackagesFromParentCache(wtCtx, parentCheckout, pkgs, tc.internalPkg); err != nil || !okAgain || changedAgain {
						t.Errorf("second tryLinkPackagesFromParentCache() = (changed=%v, ok=%v, err=%v), want (false, true, nil)", changedAgain, okAgain, err)
					}
				} else {
					if _, err := os.Stat(filepath.Join(wtRoot, "prebuilt", "tool")); !os.IsNotExist(err) {
						t.Errorf("expected internal package not to be linked into worktree, stat err = %v", err)
					}
					if len(pkgsWAccess) != 0 {
						t.Errorf("expected empty pkgsWAccess when internal_access=false, got %v", pkgsWAccess)
					}
				}
			}
		})
	}
}

func TestTryLinkPackagesFromParentCacheSkipsMaterializeInSourceFalse(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	parentCheckout := jiri.CheckoutFromContext(ctx)
	parentRoot := parentCheckout.Root

	if err := os.WriteFile(filepath.Join(parentCheckout.RootMetaDir(), jiri.AttrsJSON), []byte(`[]`), 0o644); err != nil {
		t.Fatal(err)
	}

	wtRoot := t.TempDir()
	wtCheckout := &jiri.Checkout{
		Root:               wtRoot,
		WorktreeParentRoot: parentRoot,
		Jobs:               1,
	}
	wtCtx := jiri.WithCheckout(ctx, wtCheckout)

	cache := NewPackageCache(wtCheckout.PackageCacheDir())
	if err := os.MkdirAll(cache.Root(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cache.writeFormatVersion(); err != nil {
		t.Fatal(err)
	}

	falseVal := false
	buildOnlyPkg := Package{
		Name:                "fuchsia/tools/build_only",
		Path:                "prebuilt/tools/build_only/linux-x64",
		Version:             "version:1",
		MaterializeInSource: &falseVal,
		Instances:           []PackageInstance{{Name: "fuchsia/tools/build_only", ID: "build-only-iid-111111111111111111111111"}},
	}
	pkgs := Packages{buildOnlyPkg.Key(): buildOnlyPkg}

	// Create a leftover stamped directory in wtRoot at the unmaterialized path to verify
	// garbageCollectObsoletePrebuilt removes it and its empty parent directory.
	leftoverDir := filepath.Join(wtRoot, "prebuilt", "tools", "build_only", "linux-x64")
	if err := os.MkdirAll(leftoverDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leftoverDir, "old-bin"), []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := NewCacheStamp(leftoverDir).Write(WorkspaceDestination{
		RelPath: buildOnlyPkg.Path,
		Instances: []PackageCacheInstance{{
			Name:       buildOnlyPkg.Name,
			Version:    buildOnlyPkg.Version,
			InstanceID: buildOnlyPkg.Instances[0].ID,
		}},
	}); err != nil {
		t.Fatal(err)
	}

	pkgsWAccess, changed, ok, err := tryLinkPackagesFromParentCache(wtCtx, parentCheckout, pkgs, false)
	if err != nil {
		t.Fatalf("tryLinkPackagesFromParentCache() error = %v", err)
	}
	if !ok {
		t.Fatalf("tryLinkPackagesFromParentCache() ok = false, want true when package has materialize-in-source=false")
	}
	if changed {
		t.Errorf("tryLinkPackagesFromParentCache() changed = true, want false")
	}
	if _, exists := pkgsWAccess[buildOnlyPkg.Key()]; !exists {
		t.Errorf("expected buildOnlyPkg to be retained in pkgsWAccess")
	}

	if err := garbageCollectObsoletePrebuilt(wtCtx, pkgsWAccess); err != nil {
		t.Fatalf("garbageCollectObsoletePrebuilt() error = %v", err)
	}
	if _, statErr := os.Stat(leftoverDir); !os.IsNotExist(statErr) {
		t.Errorf("expected leftover unmaterialized dir %s to be removed, got %v", leftoverDir, statErr)
	}
	emptyParent := filepath.Join(wtRoot, "prebuilt", "tools", "build_only")
	if _, statErr := os.Stat(emptyParent); !os.IsNotExist(statErr) {
		t.Errorf("expected empty parent dir %s to be pruned, got %v", emptyParent, statErr)
	}
}

func TestGarbageCollectObsoletePrebuiltMaterializeInSourceFalseNested(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	falseVal := false

	t.Run("preserves unstamped subdirectory inside active parent when unmaterialized package shares path", func(t *testing.T) {
		root := t.TempDir()
		c := &jiri.Checkout{Root: root, Jobs: 1}
		testCtx := jiri.WithCheckout(ctx, c)

		parentDir := filepath.Join(root, "prebuilt", "foo")
		archiveSubdir := filepath.Join(parentDir, "bar")
		if err := os.MkdirAll(archiveSubdir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(archiveSubdir, "from_parent.txt"), []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := NewCacheStamp(parentDir).Write(WorkspaceDestination{
			RelPath: "prebuilt/foo",
			Instances: []PackageCacheInstance{{
				Name:       "fuchsia/foo",
				Version:    "v1",
				InstanceID: "1111111111111111111111111111111111111111111",
			}},
		}); err != nil {
			t.Fatal(err)
		}

		activeParent := Package{
			Name:    "fuchsia/foo",
			Path:    "prebuilt/foo",
			Version: "v1",
		}
		unmaterializedChild := Package{
			Name:                "fuchsia/foo/bar",
			Path:                "prebuilt/foo/bar",
			Version:             "v1",
			MaterializeInSource: &falseVal,
		}
		pkgs := Packages{
			activeParent.Key():        activeParent,
			unmaterializedChild.Key(): unmaterializedChild,
		}

		if err := garbageCollectObsoletePrebuilt(testCtx, pkgs); err != nil {
			t.Fatalf("garbageCollectObsoletePrebuilt() error = %v", err)
		}
		if _, err := os.Stat(filepath.Join(archiveSubdir, "from_parent.txt")); err != nil {
			t.Errorf("expected active parent's unstamped subdir file to be preserved, got %v", err)
		}
	})

	t.Run("cleans stamped parent transitioning to materialize-in-source=false while preserving active child", func(t *testing.T) {
		root := checkout.Root
		parentDir := filepath.Join(root, "prebuilt", "parent")
		childDir := filepath.Join(parentDir, "child")
		if err := os.MkdirAll(childDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(parentDir, "parent.txt"), []byte("old-parent"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(childDir, "child.txt"), []byte("keep-child"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := NewCacheStamp(parentDir).Write(WorkspaceDestination{
			RelPath: "prebuilt/parent",
			Instances: []PackageCacheInstance{{
				Name:       "fuchsia/parent",
				Version:    "v1",
				InstanceID: "1111111111111111111111111111111111111111111",
			}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := NewCacheStamp(childDir).Write(WorkspaceDestination{
			RelPath: "prebuilt/parent/child",
			Instances: []PackageCacheInstance{{
				Name:       "fuchsia/parent/child",
				Version:    "v1",
				InstanceID: "2222222222222222222222222222222222222222222",
			}},
		}); err != nil {
			t.Fatal(err)
		}

		unmaterializedParent := Package{
			Name:                "fuchsia/parent",
			Path:                "prebuilt/parent",
			Version:             "v1",
			MaterializeInSource: &falseVal,
		}
		activeChild := Package{
			Name:    "fuchsia/parent/child",
			Path:    "prebuilt/parent/child",
			Version: "v1",
		}
		pkgs := Packages{
			unmaterializedParent.Key(): unmaterializedParent,
			activeChild.Key():          activeChild,
		}

		if err := garbageCollectObsoletePrebuilt(ctx, pkgs); err != nil {
			t.Fatalf("garbageCollectObsoletePrebuilt() error = %v", err)
		}
		if _, err := os.Stat(filepath.Join(parentDir, "parent.txt")); !os.IsNotExist(err) {
			t.Errorf("expected old parent file to be removed, got %v", err)
		}
		if NewCacheStamp(parentDir).Exists() {
			t.Errorf("expected old parent stamp to be removed")
		}
		if _, err := os.Stat(filepath.Join(childDir, "child.txt")); err != nil {
			t.Errorf("expected active child file to be preserved, got %v", err)
		}
		if !NewCacheStamp(childDir).Exists() {
			t.Errorf("expected active child stamp to be preserved")
		}
	})
}
