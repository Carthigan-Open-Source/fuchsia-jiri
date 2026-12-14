// Copyright 2024 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package integrationtests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"go.fuchsia.dev/jiri/gitutil"
	"go.fuchsia.dev/jiri/jiritest"
	"go.fuchsia.dev/jiri/project"
)

func TestMain(m *testing.M) {
	jiritest.IsolateGitEnv()
	m.Run()
}

func TestSimpleProject(t *testing.T) {
	t.Parallel()

	remoteDir := t.TempDir()
	setupGitRepo(t, remoteDir, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest_dir",
					Remote: remoteDir,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", remoteDir)
	jiri("update")

	checkDirContents(t, root, []string{
		"manifest_dir/manifest",
	})

	// Check that configs are set in the project repo
	configPath := filepath.Join(root, "manifest_dir", ".git", "config")
	configContent := string(readFile(t, configPath))
	if !strings.Contains(configContent, "recurse = false") {
		t.Errorf("expected submodule.recurse to be set to false in .git/config")
	}
	if !strings.Contains(configContent, "recurseSubmodules = false") {
		t.Errorf("expected fetch.recurseSubmodules to be set to false in .git/config")
	}
}

func TestUpdateWithDirtyProject(t *testing.T) {
	t.Parallel()

	remoteDir := t.TempDir()
	setupGitRepo(t, remoteDir, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest_dir",
					Remote: remoteDir,
				},
			},
		},
		"foo.txt": "original contents\n",
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", remoteDir)
	jiri("update")

	fooPath := filepath.Join(root, "manifest_dir", "foo.txt")
	newContents := "new contents\n"
	writeFile(t, fooPath, newContents)

	// A Jiri update should not discard uncommitted changes.
	jiri("update")

	got := readFile(t, fooPath)

	if diff := cmp.Diff(newContents, got); diff != "" {
		t.Errorf("Wrong foo.txt contents after update (-want +got):\n%s", diff)
	}
}

func TestImportRemoteManifest(t *testing.T) {
	t.Parallel()

	// Set up a remote repo containing a manifest that includes the repo itself
	// at the root.
	bRemoteDir := t.TempDir()
	setupGitRepo(t, bRemoteDir, map[string]any{
		"b_manifest": project.Manifest{
			Projects: []project.Project{
				// The project itself.
				{
					Name:   "b",
					Remote: bRemoteDir,
					Path:   ".",
				},
			},
		},
		"foo.txt": "foo\n",
	})

	// Set up a remote repo that imports the above repository at the root of the
	// checkout.
	aRemoteDir := t.TempDir()
	setupGitRepo(t, aRemoteDir, map[string]any{
		"a_manifest": project.Manifest{
			Imports: []project.Import{
				{
					Name:     "b",
					Manifest: "b_manifest",
					Remote:   bRemoteDir,
					Revision: currentRevision(t, bRemoteDir),
					Root:     "",
				},
			},
			Projects: []project.Project{
				{
					Name:   "a",
					Remote: aRemoteDir,
					Path:   "a",
				},
			},
		},
	})

	tests := []struct {
		name           string
		useCache       bool
		dissociate     bool
		wantAlternates bool
	}{
		{
			name: "no cache",
		},
		{
			name:           "cache without dissociate",
			useCache:       true,
			wantAlternates: true,
		},
		{
			name:       "cache with dissociate",
			useCache:   true,
			dissociate: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			var initFlags []string
			if tc.useCache {
				initFlags = append(initFlags, "-cache", t.TempDir())
			}
			if tc.dissociate {
				initFlags = append(initFlags, "-dissociate")
			}
			jiri := jiriInit(t, root, initFlags...)
			jiri("import", "-name", "a", "a_manifest", aRemoteDir)
			jiri("update")

			checkDirContents(t, root, []string{
				"foo.txt",
				"b_manifest",
				"a/a_manifest",
			})

			for _, repo := range []struct {
				dir        string
				wantRemote string
			}{
				{dir: root, wantRemote: bRemoteDir},
				{dir: filepath.Join(root, "a"), wantRemote: aRemoteDir},
			} {
				gotRemote := strings.TrimSpace(runSubprocess(t, repo.dir, "git", "config", "--get", "remote.origin.url"))
				if gotRemote != repo.wantRemote {
					t.Errorf("remote.origin.url in %s = %q, want %q", repo.dir, gotRemote, repo.wantRemote)
				}
				alternatesPath := filepath.Join(repo.dir, ".git", "objects", "info", "alternates")
				_, err := os.Stat(alternatesPath)
				if tc.wantAlternates && err != nil {
					t.Errorf("expected alternates file %s to exist: %s", alternatesPath, err)
				} else if !tc.wantAlternates && !os.IsNotExist(err) {
					t.Errorf("expected alternates file %s not to exist, got err: %s", alternatesPath, err)
				}
			}
		})
	}
}

// Checks that -local-manifest works.
func TestUpdateWithLocalManifestChange(t *testing.T) {
	t.Parallel()

	subprojectRemoteDir := t.TempDir()
	setupGitRepo(t, subprojectRemoteDir, map[string]any{
		"foo.txt": "foo",
	})

	remoteDir := t.TempDir()
	setupGitRepo(t, remoteDir, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest_dir",
					Remote: remoteDir,
				},
				{
					Name:     "subproject",
					Path:     "subproject",
					Remote:   subprojectRemoteDir,
					Revision: currentRevision(t, subprojectRemoteDir),
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", remoteDir)
	jiri("update")

	originalContents := []string{
		"manifest_dir/manifest",
		"subproject/foo.txt",
	}
	checkDirContents(t, root, originalContents)

	// Advance the subproject to a new revision, with a new file.
	writeFile(t, filepath.Join(subprojectRemoteDir, "new_file.txt"), "new file contents")
	runSubprocess(t, subprojectRemoteDir, "git", "add", "new_file.txt")
	runSubprocess(t, subprojectRemoteDir, "git", "commit", "-m", "Add new_file.txt")
	subprojectNewRevision := currentRevision(t, subprojectRemoteDir)

	// Edit the manifest to point to the new revision.
	localManifestPath := filepath.Join(root, "manifest_dir", "manifest")
	jiri("edit", "-project", "subproject="+subprojectNewRevision, localManifestPath)

	// A plain old `jiri update` should ignore the manifest changes...
	jiri("update")
	checkDirContents(t, root, originalContents)

	// ... but with the -local-manifest flag, Jiri should respect local manifest
	// changes and pull in the locally pinned version of the subproject, with
	// the new file.
	jiri("update", "-local-manifest")
	checkDirContents(t, root, append(originalContents,
		"subproject/new_file.txt",
	))
}

// Checks that -local-manifest-project <list of projects> respects changes in a manifest in an <import>ed
// project, not just the top-level manifest project.
func TestUpdateWithLocalManifestChangeInImportedProject(t *testing.T) {
	t.Parallel()

	cRemoteDir := t.TempDir()
	setupGitRepo(t, cRemoteDir, map[string]any{
		"foo.txt": "foo\n",
	})

	bRemoteDir := t.TempDir()
	setupGitRepo(t, bRemoteDir, map[string]any{
		"b_manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "b",
					Path:   ".",
					Remote: bRemoteDir,
				},
				{
					Name:     "c",
					Path:     "c",
					Remote:   cRemoteDir,
					Revision: currentRevision(t, cRemoteDir),
				},
			},
		},
	})

	// Set up a remote repo that imports the above repository at the root of the
	// checkout.
	remoteDir := t.TempDir()
	setupGitRepo(t, remoteDir, map[string]any{
		"a_manifest": project.Manifest{
			Imports: []project.Import{
				{
					Name:     "b",
					Manifest: "b_manifest",
					Remote:   bRemoteDir,
					Revision: currentRevision(t, bRemoteDir),
					Root:     "",
				},
			},
			Projects: []project.Project{
				{
					Name:   "a",
					Remote: remoteDir,
					Path:   "a",
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "-name", "a", "a_manifest", remoteDir)
	jiri("update")

	checkDirContents(t, root, []string{
		"a/a_manifest",
		"b_manifest",
		"c/foo.txt",
	})

	// Create a new commit in the transitive dependency.
	writeFile(t, filepath.Join(cRemoteDir, "new_file.txt"), "contents")
	runSubprocess(t, cRemoteDir, "git", "add", "new_file.txt")
	runSubprocess(t, cRemoteDir, "git", "commit", "-m", "Add new_file.txt")
	newTransitiveDepRevision := currentRevision(t, cRemoteDir)

	// Edit the local manifest to point to the new revision.
	localManifestPath := filepath.Join(root, "b_manifest")
	jiri("edit", "-project", "c="+newTransitiveDepRevision, localManifestPath)

	jiri("update", "-local-manifest-project", "b")
	checkDirContents(t, root, []string{
		"a/a_manifest",
		"b_manifest",
		"c/foo.txt",
		"c/new_file.txt",
	})
}

// Checks that -local-manifest-project <list of projects> doesn't update a
// project that isn't in the <list of projects> passed to
// -local-manifest-project.
func TestUpdateWithProjectNotListedInLocalManifestProjects(t *testing.T) {
	t.Parallel()

	cRemoteDir := t.TempDir()
	setupGitRepo(t, cRemoteDir, map[string]any{
		"foo.txt": "foo\n",
	})

	bRemoteDir := t.TempDir()
	setupGitRepo(t, bRemoteDir, map[string]any{
		"b_manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "b",
					Path:   "b",
					Remote: bRemoteDir,
				},
				{
					Name:     "c",
					Path:     "c",
					Remote:   cRemoteDir,
					Revision: currentRevision(t, cRemoteDir),
				},
			},
		},
	})

	// Set up a remote repo that imports the above repository at the root of the
	// checkout.
	aRemoteDir := t.TempDir()
	setupGitRepo(t, aRemoteDir, map[string]any{
		"a_manifest": project.Manifest{
			Imports: []project.Import{
				{
					Name:     "b",
					Manifest: "b_manifest",
					Remote:   bRemoteDir,
					Revision: currentRevision(t, bRemoteDir),
					Root:     "",
				},
			},
			Projects: []project.Project{
				{
					Name:   "a",
					Remote: aRemoteDir,
					Path:   "a",
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "-name", "a", "a_manifest", aRemoteDir)
	jiri("update")

	checkDirContents(t, root, []string{
		"a/a_manifest",
		"b/b_manifest",
		"c/foo.txt",
	})

	// Create a new commit in the transitive dependency.
	writeFile(t, filepath.Join(cRemoteDir, "new_file.txt"), "contents")
	runSubprocess(t, cRemoteDir, "git", "add", "new_file.txt")
	runSubprocess(t, cRemoteDir, "git", "commit", "-m", "Add new_file.txt")
	cNewRevision := currentRevision(t, cRemoteDir)

	// Edit the local manifest to point to the new revision.
	bManifestLocalPath := filepath.Join(root, "b", "b_manifest")
	jiri("edit", "-project", "c="+cNewRevision, bManifestLocalPath)

	jiri("update", "-local-manifest-project", "b")

	// Because -local-manifest-project is not specified, the manifest edit should not
	// take effect after this jiri update.
	jiri("update")
	checkDirContents(t, root, []string{
		"a/a_manifest",
		"b/b_manifest",
		"c/foo.txt",
	})
}

// Checks that if bar is an import of foo and `jiri update -local-manifest-project=bar` and `jiri
// update -local-manifest-project=foo local-manifest-project=bar` behave the same way: only bar
// is updated.
func TestUpdateOnlyImport(t *testing.T) {
	t.Parallel()

	bRemoteDir := t.TempDir()
	setupGitRepo(t, bRemoteDir, map[string]any{
		"b_manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "b",
					Path:   "b",
					Remote: bRemoteDir,
				},
			},
		},
	})

	// Set up a remote repo that imports the above repository.
	aRemoteDir := t.TempDir()
	setupGitRepo(t, aRemoteDir, map[string]any{
		"a_manifest": project.Manifest{
			Imports: []project.Import{
				{
					Name:     "b",
					Manifest: "b_manifest",
					Remote:   bRemoteDir,
					Revision: currentRevision(t, bRemoteDir),
					Root:     "",
				},
			},
			Projects: []project.Project{
				{
					Name:   "a",
					Remote: aRemoteDir,
					Path:   "a",
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "-name", "a", "a_manifest", aRemoteDir)
	jiri("update")

	aLocalDir := filepath.Join(root, "a")
	oldRev := currentRevision(t, aLocalDir)

	// Create a new commit in manifest repository's remote.
	writeFile(t, filepath.Join(aRemoteDir, "new_file.txt"), "contents")
	runSubprocess(t, aRemoteDir, "git", "add", "new_file.txt")
	runSubprocess(t, aRemoteDir, "git", "commit", "-m", "Add new_file.txt")

	jiri("update", "-local-manifest-project", "b")
	log := runSubprocess(t, aLocalDir, "git", "log", "--pretty=oneline")
	newRev := currentRevision(t, aLocalDir)

	// Validate that the local "a" repo is still at the original commit, not the
	// new one.
	if newRev != oldRev {
		t.Errorf("Root project revision incorrect; want %q, got %q. Git log:\n%s", oldRev, newRev, log)
	}
}

// Test that it's possible to change the path of a project to a subdirectory of
// the old path, even if that subdirectory already existed.
func TestMovingProjectIntoSubdir(t *testing.T) {
	t.Parallel()

	aRemoteDir := t.TempDir()
	setupGitRepo(t, aRemoteDir, map[string]any{
		// project A contains a "src" subdirectory, which shouldn't stop us from
		// moving project A into the "src" subdirectory of its original
		// path.
		"src/foo.txt": "foo\n",
	})

	bRemoteDir := t.TempDir()
	setupGitRepo(t, bRemoteDir, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "a",
					Path:   "path_to_a",
					Remote: aRemoteDir,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", bRemoteDir)
	jiri("update")
	checkDirContents(t, root, []string{
		"path_to_a/src/foo.txt",
	})

	manifestPath := filepath.Join(bRemoteDir, "manifest")
	manifestContents := readFile(t, manifestPath)
	// Update project a's path from `path_to_a` to `path_to_a/src`, which is a
	// directory that already exists (but as a subdirectory of project a).
	writeFile(t, manifestPath, strings.ReplaceAll(manifestContents, "path_to_a", "path_to_a/src"))
	runSubprocess(t, bRemoteDir, "git", "commit", "-am", "Update project a's path")

	jiri("update")
	checkDirContents(t, root, []string{
		"path_to_a/src/src/foo.txt",
	})
}

func TestUpdateGC(t *testing.T) {
	t.Parallel()

	remoteDir := t.TempDir()
	setupGitRepo(t, remoteDir, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest_dir",
					Remote: remoteDir,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", remoteDir)

	obsoleteDir := filepath.Join(root, "prebuilt", "obsolete_tool")
	writeFile(t, filepath.Join(obsoleteDir, ".jiri_cache_hash"), "hash")

	if !fileExists(t, obsoleteDir) {
		t.Fatalf("Obsolete prebuilt dir does not exist before update")
	}

	jiri("update", "-gc=true", "-fetch-packages=false", "-run-hooks=false", "-rebase-tracked=true")

	if fileExists(t, obsoleteDir) {
		t.Errorf("Expected obsolete prebuilt dir to be deleted, but it still exists")
	}
}

func TestUpdateInWorktree(t *testing.T) {
	t.Parallel()

	remoteDir := t.TempDir()
	setupGitRepo(t, remoteDir, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest_dir",
					Remote: remoteDir,
				},
			},
		},
		"foo.txt": "v1",
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", remoteDir)
	jiri("update")

	wtDir := filepath.Join(t.TempDir(), "wt")
	jiri("worktree", "add", wtDir)

	updateGitRepo(t, remoteDir, map[string]any{
		"foo.txt": "v2",
	})

	jiriRunInDir(t, wtDir, wtDir, "update", "-fetch-packages=false", "-run-hooks=false", "-rebase-tracked=true")

	if got := readFile(t, filepath.Join(root, "manifest_dir", "foo.txt")); got != "v2" {
		t.Errorf("Expected parent checkout foo.txt to be updated to v2, got %q", got)
	}
}

func checkJiriRevFiles(t *testing.T, p project.Project) {
	t.Helper()
	g := gitutil.New(gitutil.RootDirOpt(p.Path))

	gitDir, err := g.AbsoluteGitDir(t.Context())
	if err != nil {
		t.Fatalf("AbsoluteGitDir failed: %s", err)
	}

	projectRevision := p.Revision
	if projectRevision == "" {
		projectRevision = "origin/main"
	}
	revisionCommit, err := g.CurrentRevisionForRef(t.Context(), projectRevision)
	if err != nil {
		t.Fatalf("CurrentRevisionForRef failed: %s", err)
	}

	for _, file := range []string{"JIRI_HEAD", filepath.Join("refs", "remotes", "jiri", "head")} {
		data, err := os.ReadFile(filepath.Join(gitDir, file))
		if err != nil {
			t.Fatalf("ReadFile(.git/%s) failed: %s", file, err)
		}
		headFileContents := strings.TrimSpace(string(data))
		headFileCommit, err := g.CurrentRevisionForRef(t.Context(), headFileContents)
		if err != nil {
			t.Fatalf("CurrentRevisionForRef failed: %s", err)
		}
		if revisionCommit != headFileCommit {
			t.Fatalf("JIRI_HEAD contains %s (%s) expected %s (%s)", headFileContents, headFileCommit, projectRevision, revisionCommit)
		}
	}
}

func TestUpdateUniverseSimple(t *testing.T) {
	t.Parallel()

	remote0 := t.TempDir()
	setupGitRepo(t, remote0, map[string]any{
		"README":     "initial readme",
		".gitignore": "path-nested/\n",
	})
	remoteNested := t.TempDir()
	setupGitRepo(t, remoteNested, map[string]any{
		"README": "initial readme",
	})
	remoteShallow := t.TempDir()
	setupGitRepo(t, remoteShallow, map[string]any{
		"README": "initial readme",
	})

	root := t.TempDir()
	localProjects := []project.Project{
		{
			Name:   "project-0",
			Path:   filepath.Join(root, "path-0"),
			Remote: remote0,
		},
		{
			Name:   "project-nested",
			Path:   filepath.Join(root, "path-0", "path-nested"),
			Remote: remoteNested,
		},
		{
			Name:         "project-shallow",
			Path:         filepath.Join(root, "path-shallow"),
			Remote:       remoteShallow,
			HistoryDepth: 1,
		},
	}

	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: append([]project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
			}, localProjects...),
		},
	})

	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	for _, p := range localProjects {
		if !fileExists(t, p.Path) {
			t.Fatalf("expected project to exist at path %q but none found", p.Path)
		}
		if branches, _, err := gitutil.New(gitutil.RootDirOpt(p.Path)).GetBranches(t.Context()); err != nil {
			t.Fatal(err)
		} else if len(branches) != 0 {
			t.Fatalf("expected project %s(%s) to contain no branches but it contains %s", p.Name, p.Path, branches)
		}
		if got := readFile(t, filepath.Join(p.Path, "README")); got != "initial readme" {
			t.Fatalf("unexpected README in %s: got %q", p.Name, got)
		}
		checkJiriRevFiles(t, p)
	}
}

func TestUpdateUniverseWhenLocalTracksLocal(t *testing.T) {
	t.Parallel()

	subprojRemote := t.TempDir()
	setupGitRepo(t, subprojRemote, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: subprojRemote,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	projPath := filepath.Join(root, "path-1")
	gitLocal := gitutil.New(gitutil.RootDirOpt(projPath))
	if err := gitLocal.CreateBranchWithUpstream(t.Context(), "A", "origin/main"); err != nil {
		t.Fatal(err)
	}
	if err := gitLocal.CreateBranch(t.Context(), "B"); err != nil {
		t.Fatal(err)
	}
	if err := gitLocal.SetUpstream(t.Context(), "B", "A"); err != nil {
		t.Fatal(err)
	}

	updateGitRepo(t, subprojRemote, map[string]any{
		"file1": "file1",
	})
	remoteRev := currentRevision(t, subprojRemote)

	jiri("update", "-rebase-all")

	for _, branch := range []string{"A", "B"} {
		rev, err := gitLocal.CurrentRevisionForRef(t.Context(), branch)
		if err != nil {
			t.Fatal(err)
		}
		if rev != remoteRev {
			t.Fatalf("Branch %q should have rev %q, instead it has %q", branch, remoteRev, rev)
		}
	}
}

func TestUpdateUniverseWhenLocalTracksEachOther(t *testing.T) {
	t.Parallel()

	subprojRemote := t.TempDir()
	setupGitRepo(t, subprojRemote, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: subprojRemote,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	projPath := filepath.Join(root, "path-1")
	gitLocal := gitutil.New(gitutil.RootDirOpt(projPath))
	if err := gitLocal.CreateBranch(t.Context(), "A"); err != nil {
		t.Fatal(err)
	}
	if err := gitLocal.CreateBranch(t.Context(), "B"); err != nil {
		t.Fatal(err)
	}
	if err := gitLocal.SetUpstream(t.Context(), "B", "A"); err != nil {
		t.Fatal(err)
	}
	if err := gitLocal.SetUpstream(t.Context(), "A", "B"); err != nil {
		t.Fatal(err)
	}

	oldRemoteRev := currentRevision(t, subprojRemote)
	updateGitRepo(t, subprojRemote, map[string]any{
		"file1": "file1",
	})

	jiriMustFail(t, root, "update", "-rebase-all")

	for _, branch := range []string{"A", "B"} {
		rev, err := gitLocal.CurrentRevisionForRef(t.Context(), branch)
		if err != nil {
			t.Fatal(err)
		}
		if rev != oldRemoteRev {
			t.Fatalf("Branch %q should have rev %q, instead it has %q", branch, oldRemoteRev, rev)
		}
	}
}

func TestUpdateUniverseWithCache(t *testing.T) {
	t.Parallel()
	t.Skip("`jiri init -cache` is broken")
}

func TestProjectUpdateWhenNoUpdate(t *testing.T) {
	t.Parallel()

	subprojRemote := t.TempDir()
	setupGitRepo(t, subprojRemote, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: subprojRemote,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	projPath := filepath.Join(root, "path-1")
	jiriRunInDir(t, root, projPath, "project-config", "-no-update=true")

	updateGitRepo(t, subprojRemote, map[string]any{
		"README": "main commit",
	})
	remoteRev := currentRevision(t, subprojRemote)

	jiri("update", "-gc=false")

	localRev := currentRevision(t, projPath)
	if remoteRev == localRev {
		t.Fatal("local project should not be updated")
	}
}

func TestRecursiveImport(t *testing.T) {
	t.Parallel()

	subprojRemote := t.TempDir()
	setupGitRepo(t, subprojRemote, map[string]any{
		"README": "initial readme",
	})
	lastPRev := currentRevision(t, subprojRemote)

	remoteManifestDir := t.TempDir()
	setupGitRepo(t, remoteManifestDir, map[string]any{
		"README": "initial readme",
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:     "project-last",
					Path:     "path-last",
					Remote:   subprojRemote,
					Revision: lastPRev,
				},
				{
					Name:   "remotemanifest",
					Path:   "remotemanifest",
					Remote: remoteManifestDir,
				},
			},
		},
	})
	rev := currentRevision(t, remoteManifestDir)

	// Unpin project-last in next commit on remotemanifest
	updateGitRepo(t, remoteManifestDir, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "project-last",
					Path:   "path-last",
					Remote: subprojRemote,
				},
				{
					Name:   "remotemanifest",
					Path:   "remotemanifest",
					Remote: remoteManifestDir,
				},
			},
		},
	})
	updateGitRepo(t, subprojRemote, map[string]any{
		"file1": "file1",
	})

	manifestRemote := t.TempDir()
	manifest := project.Manifest{
		Imports: []project.Import{
			{
				Name:     "remotemanifest",
				Remote:   remoteManifestDir,
				Manifest: "manifest",
				Revision: rev,
			},
		},
		Projects: []project.Project{
			{
				Name:   "manifest",
				Path:   "manifest",
				Remote: manifestRemote,
			},
		},
	}
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	remoteManifestPath := filepath.Join(root, "remotemanifest")
	if currentRev := currentRevision(t, remoteManifestPath); currentRev != rev {
		t.Fatalf("For project remotemanifest expected rev to be %q got %q", rev, currentRev)
	}
	lastProjPath := filepath.Join(root, "path-last")
	if currentRev := currentRevision(t, lastProjPath); currentRev != lastPRev {
		t.Fatalf("For project project-last expected rev to be %q got %q", lastPRev, currentRev)
	}

	// Unpin import
	manifest.Imports[0].Revision = ""
	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})
	jiri("update", "-gc=false")

	if currentRev := currentRevision(t, remoteManifestPath); currentRev == rev {
		t.Fatalf("For project remotemanifest expected rev to NOT be %q", rev)
	}
	if currentRev := currentRevision(t, lastProjPath); currentRev == lastPRev {
		t.Fatalf("For project project-last expected rev to NOT be %q", lastPRev)
	}
}

func TestLoadManifestFileRecursiveImport(t *testing.T) {
	t.Parallel()

	subprojRemote := t.TempDir()
	setupGitRepo(t, subprojRemote, map[string]any{
		"README": "initial readme",
	})
	remoteManifestDir := t.TempDir()
	setupGitRepo(t, remoteManifestDir, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "project-last",
					Path:   "path-last",
					Remote: subprojRemote,
				},
				{
					Name:   "remotemanifest",
					Path:   "remotemanifest",
					Remote: remoteManifestDir,
				},
			},
		},
	})
	rev := currentRevision(t, remoteManifestDir)

	manifestRemote := t.TempDir()
	manifest := project.Manifest{
		Imports: []project.Import{
			{
				Name:     "remotemanifest",
				Remote:   remoteManifestDir,
				Manifest: "manifest",
				Revision: rev,
			},
		},
		Projects: []project.Project{
			{
				Name:   "manifest",
				Path:   "manifest",
				Remote: manifestRemote,
			},
		},
	}
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	manifest.Imports[0].Revision = "AB"
	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})

	runSubprocess(t, filepath.Join(root, "manifest"), "git", "fetch", "origin")
	// Verify jiri project command (which calls LoadManifestFile) succeeds using the local checkout.
	jiri("project")
}

func TestUpdateMissingImportRevision(t *testing.T) {
	t.Parallel()

	remoteManifestDir := t.TempDir()
	setupGitRepo(t, remoteManifestDir, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "remotemanifest",
					Path:   "remotemanifest",
					Remote: remoteManifestDir,
				},
			},
		},
	})
	rev := currentRevision(t, remoteManifestDir)

	manifestRemote := t.TempDir()
	manifest := project.Manifest{
		Imports: []project.Import{
			{
				Name:     "remotemanifest",
				Remote:   remoteManifestDir,
				Manifest: "manifest",
				Revision: rev,
			},
		},
		Projects: []project.Project{
			{
				Name:   "manifest",
				Path:   "manifest",
				Remote: manifestRemote,
			},
		},
	}
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	missingRev := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	manifest.Imports[0].Revision = missingRev
	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})

	stderr := jiriMustFail(t, root, "update", "-gc=false")
	want := "revision " + missingRev + " not found"
	if !strings.Contains(stderr, want) {
		t.Fatalf("expected error containing %q, got: %s", want, stderr)
	}
}

func TestUpdateMissingProjectRevision(t *testing.T) {
	t.Parallel()

	subprojRemote := t.TempDir()
	setupGitRepo(t, subprojRemote, map[string]any{
		"README": "initial readme",
	})
	rev := currentRevision(t, subprojRemote)

	manifestRemote := t.TempDir()
	manifest := project.Manifest{
		Projects: []project.Project{
			{
				Name:   "manifest",
				Path:   "manifest",
				Remote: manifestRemote,
			},
			{
				Name:     "subproj",
				Path:     "subproj",
				Remote:   subprojRemote,
				Revision: rev,
			},
		},
	}
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	missingRev := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	manifest.Projects[1].Revision = missingRev
	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})

	stderr := jiriMustFail(t, root, "update", "-gc=false")
	want := "revision " + missingRev + " not found"
	if !strings.Contains(stderr, want) {
		t.Fatalf("expected error containing %q, got: %s", want, stderr)
	}
}

func TestLoadManifestFileMissingRevision(t *testing.T) {
	t.Parallel()

	remoteManifestDir := t.TempDir()
	setupGitRepo(t, remoteManifestDir, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "remotemanifest",
					Path:   "remotemanifest",
					Remote: remoteManifestDir,
				},
			},
		},
	})
	rev := currentRevision(t, remoteManifestDir)

	manifestRemote := t.TempDir()
	manifest := project.Manifest{
		Imports: []project.Import{
			{
				Name:     "remotemanifest",
				Remote:   remoteManifestDir,
				Manifest: "manifest",
				Revision: rev,
			},
		},
		Projects: []project.Project{
			{
				Name:   "manifest",
				Path:   "manifest",
				Remote: manifestRemote,
			},
		},
	}
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	missingRev := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	manifest.Imports[0].Revision = missingRev
	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})
	runSubprocess(t, filepath.Join(root, "manifest"), "git", "fetch", "origin")
	for _, repo := range []string{"manifest", "remotemanifest"} {
		if err := os.Remove(filepath.Join(root, repo, ".git", "JIRI_HEAD")); err != nil {
			t.Fatalf("Remove(JIRI_HEAD) failed: %s", err)
		}
	}

	stderr := jiriMustFail(t, root, "project", "-list-remote-projects")
	want := "revision " + missingRev + " could not be found"
	if !strings.Contains(stderr, want) {
		t.Fatalf("expected error containing %q, got: %s", want, stderr)
	}
}
func TestProjectUpdateWhenIgnore(t *testing.T) {
	t.Parallel()

	subprojRemote := t.TempDir()
	setupGitRepo(t, subprojRemote, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: subprojRemote,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	projPath := filepath.Join(root, "path-1")
	jiriRunInDir(t, root, projPath, "project-config", "-ignore=true")

	updateGitRepo(t, subprojRemote, map[string]any{
		"README": "main commit",
	})
	remoteRev := currentRevision(t, subprojRemote)

	jiri("update", "-gc=false")

	localRev := currentRevision(t, projPath)
	if remoteRev == localRev {
		t.Fatal("local project should not be updated")
	}
}

func TestProjectUpdateWhenNoRebase(t *testing.T) {
	t.Parallel()

	subprojRemote := t.TempDir()
	setupGitRepo(t, subprojRemote, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: subprojRemote,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	projPath := filepath.Join(root, "path-1")
	jiriRunInDir(t, root, projPath, "project-config", "-no-rebase=true")

	updateGitRepo(t, subprojRemote, map[string]any{
		"README": "main commit",
	})
	remoteRev := currentRevision(t, subprojRemote)

	jiri("update", "-gc=false")

	localRev := currentRevision(t, projPath)
	if remoteRev != localRev {
		t.Fatal("local project should be updated")
	}
}

func TestBranchUpdateWhenNoRebase(t *testing.T) {
	t.Parallel()

	subprojRemote := t.TempDir()
	setupGitRepo(t, subprojRemote, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: subprojRemote,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	projPath := filepath.Join(root, "path-1")
	runSubprocess(t, projPath, "git", "checkout", "main")
	jiriRunInDir(t, root, projPath, "project-config", "-no-rebase=true")

	updateGitRepo(t, subprojRemote, map[string]any{
		"README": "main commit",
	})
	remoteRev := currentRevision(t, subprojRemote)

	jiri("update", "-gc=false", "-rebase-tracked")

	localRev := currentRevision(t, projPath)
	if remoteRev == localRev {
		t.Fatal("local branch main should not be updated")
	}
}

func TestHookLoadSimple(t *testing.T) {
	t.Parallel()

	subprojRemote := t.TempDir()
	setupGitRepo(t, subprojRemote, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-0",
					Path:   "path-0",
					Remote: subprojRemote,
				},
			},
			Hooks: []project.Hook{
				{
					Name:        "hook1",
					Action:      "action.sh",
					ProjectName: "project-0",
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiriMustFail(t, root, "update", "-gc=false")
}

func TestRunHookFlag(t *testing.T) {
	t.Parallel()

	subprojRemote := t.TempDir()
	setupGitRepo(t, subprojRemote, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-0",
					Path:   "path-0",
					Remote: subprojRemote,
				},
			},
			Hooks: []project.Hook{
				{
					Name:        "hook1",
					Action:      "action.sh",
					ProjectName: "project-0",
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false", "-run-hooks=false", "-fetch-packages=false")
}

func TestHookLoadError(t *testing.T) {
	t.Parallel()

	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
			},
			Hooks: []project.Hook{
				{
					Name:        "hook1",
					Action:      "action",
					ProjectName: "non-existent",
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	stderr := jiriMustFail(t, root, "update", "-gc=false")
	if !strings.Contains(stderr, "invalid hook") {
		t.Fatalf("expected invalid hook error, got: %s", stderr)
	}
}

func TestUpdateUniverseWithRevision(t *testing.T) {
	t.Parallel()

	remote0 := t.TempDir()
	setupGitRepo(t, remote0, map[string]any{
		"README": "initial readme",
	})
	remote1 := t.TempDir()
	setupGitRepo(t, remote1, map[string]any{
		"README": "initial readme",
	})
	rev1 := currentRevision(t, remote1)

	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-0",
					Path:   "path-0",
					Remote: remote0,
				},
				{
					Name:     "project-1",
					Path:     "path-1",
					Remote:   remote1,
					Revision: rev1,
				},
			},
		},
	})

	updateGitRepo(t, remote0, map[string]any{
		"README": "new revision",
	})
	updateGitRepo(t, remote1, map[string]any{
		"README": "new revision",
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	if got := readFile(t, filepath.Join(root, "path-0", "README")); got != "new revision" {
		t.Fatalf("expected project-0 README to be 'new revision', got %q", got)
	}
	if got := readFile(t, filepath.Join(root, "path-1", "README")); got != "initial readme" {
		t.Fatalf("expected project-1 README to be 'initial readme', got %q", got)
	}
}

func TestSubDirToNestedProj(t *testing.T) {
	t.Parallel()

	remote1 := t.TempDir()
	setupGitRepo(t, remote1, map[string]any{
		"README":               "initial readme",
		"nested_folder/README": "nested folder",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: remote1,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	if err := os.RemoveAll(filepath.Join(remote1, "nested_folder")); err != nil {
		t.Fatal(err)
	}
	runSubprocess(t, remote1, "git", "add", "-u")
	runSubprocess(t, remote1, "git", "commit", "-m", "remove nested_folder")

	nestedRemote := t.TempDir()
	setupGitRepo(t, nestedRemote, map[string]any{
		"README": "nested folder",
	})
	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: remote1,
				},
				{
					Name:   "nested_folder",
					Path:   "path-1/nested_folder",
					Remote: nestedRemote,
				},
			},
		},
	})

	jiri("update", "-gc=false")
	if got := readFile(t, filepath.Join(root, "path-1", "nested_folder", "README")); got != "nested folder" {
		t.Fatalf("unexpected content in nested_folder/README: got %q", got)
	}
}

func TestMoveNestedProjects(t *testing.T) {
	t.Parallel()

	remote1 := t.TempDir()
	setupGitRepo(t, remote1, map[string]any{
		"README": "initial readme",
	})
	nestedRemote := t.TempDir()
	setupGitRepo(t, nestedRemote, map[string]any{
		"README": "nested folder",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: remote1,
				},
				{
					Name:   "nested_proj",
					Path:   "path-1/nested_proj",
					Remote: nestedRemote,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "new-project-path",
					Remote: remote1,
				},
				{
					Name:   "nested_proj",
					Path:   "new-project-path/nested_proj",
					Remote: nestedRemote,
				},
			},
		},
	})

	jiri("update", "-gc=false")
	if got := readFile(t, filepath.Join(root, "new-project-path", "README")); got != "initial readme" {
		t.Fatalf("unexpected README in moved parent: got %q", got)
	}
	if got := readFile(t, filepath.Join(root, "new-project-path", "nested_proj", "README")); got != "nested folder" {
		t.Fatalf("unexpected README in moved nested project: got %q", got)
	}
	if fileExists(t, filepath.Join(root, "path-1")) {
		t.Fatalf("expected old project path 'path-1' not to exist")
	}
}

func TestUpdateUniverseMovedProject(t *testing.T) {
	t.Parallel()

	remote1 := t.TempDir()
	setupGitRepo(t, remote1, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: remote1,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "new-project-path",
					Remote: remote1,
				},
			},
		},
	})

	jiri("update", "-gc=false")
	if fileExists(t, filepath.Join(root, "path-1")) {
		t.Fatalf("expected old path 'path-1' not to exist")
	}
	if got := readFile(t, filepath.Join(root, "new-project-path", "README")); got != "initial readme" {
		t.Fatalf("unexpected README in new-project-path: got %q", got)
	}

	// Move the project into a subdirectory of its current path.
	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "new-project-path/nested-path",
					Remote: remote1,
				},
			},
		},
	})

	jiri("update", "-gc=false")
	if got := readFile(t, filepath.Join(root, "new-project-path", "nested-path", "README")); got != "initial readme" {
		t.Fatalf("unexpected README in nested-path: got %q", got)
	}
}

func TestUpdateUniverseChangeRemote(t *testing.T) {
	t.Parallel()

	remoteBase := t.TempDir()
	remote1 := filepath.Join(remoteBase, "project-1")
	if err := os.MkdirAll(remote1, 0o755); err != nil {
		t.Fatal(err)
	}
	setupGitRepo(t, remote1, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: remote1,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	changedRemoteDir := remote1 + "-remote-changed"
	if err := os.Rename(remote1, changedRemoteDir); err != nil {
		t.Fatal(err)
	}
	updateGitRepo(t, changedRemoteDir, map[string]any{
		"README": "new commit",
	})
	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: changedRemoteDir,
				},
			},
		},
	})

	jiri("update", "-gc=false")
	if got := readFile(t, filepath.Join(root, "path-1", "README")); got != "new commit" {
		t.Fatalf("unexpected README: got %q, want 'new commit'", got)
	}
}

func TestIgnoredProjectsNotMoved(t *testing.T) {
	t.Parallel()

	remote1 := t.TempDir()
	setupGitRepo(t, remote1, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: remote1,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	oldProjectPath := filepath.Join(root, "path-1")
	jiriRunInDir(t, root, oldProjectPath, "project-config", "-ignore=true")

	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "new-project-path",
					Remote: remote1,
				},
			},
		},
	})

	jiri("update", "-gc=false")
	if !fileExists(t, oldProjectPath) {
		t.Fatalf("expected ignored project at %q to still exist", oldProjectPath)
	}
	if fileExists(t, filepath.Join(root, "new-project-path")) {
		t.Fatalf("expected new-project-path not to exist for ignored project")
	}
}

func TestUpdateUniverseRenamedProject(t *testing.T) {
	t.Parallel()

	remote1 := t.TempDir()
	setupGitRepo(t, remote1, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: remote1,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1new",
					Path:   "path-1",
					Remote: remote1,
				},
			},
		},
	})

	jiri("update", "-gc=false")
	out := jiri("project")
	if !strings.Contains(out, "* project project-1new") {
		t.Fatalf("Project with updated name(project-1new) not found in output:\n%s", out)
	}
}

func testUpdateUniverseDeletedProject(t *testing.T, testDirtyProjectDelete, testProjectWithBranch bool) {
	t.Helper()
	root := t.TempDir()
	var localProjects []project.Project
	for i := range 6 {
		name := "project-" + string(rune('0'+i))
		remoteDir := t.TempDir()
		files := map[string]any{
			"README": "initial readme",
		}
		if i == 2 {
			files[".gitignore"] = "path-3/\npath-5/\n"
		} else if i == 3 {
			files[".gitignore"] = "path-4/\n"
		}
		setupGitRepo(t, remoteDir, files)
		p := project.Project{
			Name:   name,
			Path:   filepath.Join(root, "path-"+string(rune('0'+i))),
			Remote: remoteDir,
		}
		localProjects = append(localProjects, p)
	}
	localProjects[2].HistoryDepth = 1
	localProjects[3].Path = filepath.Join(localProjects[2].Path, "path-3")
	localProjects[4].Path = filepath.Join(localProjects[3].Path, "path-4")
	localProjects[5].Path = filepath.Join(localProjects[2].Path, "path-5")

	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: append([]project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
			}, localProjects...),
		},
	})

	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	if testDirtyProjectDelete {
		writeFile(t, filepath.Join(localProjects[4].Path, "extra"), "")
	} else if testProjectWithBranch {
		runSubprocess(t, localProjects[4].Path, "git", "checkout", "-b", "main")
	}

	// Remove projects 1..5 from manifest.
	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				localProjects[0],
			},
		},
	})

	jiri("update", "-gc=false")
	for i := 1; i <= 5; i++ {
		if !fileExists(t, localProjects[i].Path) {
			t.Fatalf("expected project %q at path %q to exist but it did not", localProjects[i].Name, localProjects[i].Path)
		}
	}

	jiri("update", "-gc=true")
	for i := 1; i <= 5; i++ {
		exists := fileExists(t, localProjects[i].Path)
		if (testProjectWithBranch || testDirtyProjectDelete) && i >= 2 && i <= 4 {
			if !exists {
				t.Fatalf("expected project %q at path %q to exist but it did not", localProjects[i].Name, localProjects[i].Path)
			}
		} else if exists {
			t.Fatalf("expected project %q at path %q not to exist but it did", localProjects[i].Name, localProjects[i].Path)
		}
	}
}

func TestUpdateUniverseDeletedProject(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		dirty    bool
		onBranch bool
	}{
		{name: "default"},
		{name: "dirty", dirty: true},
		{name: "branch", onBranch: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testUpdateUniverseDeletedProject(t, tc.dirty, tc.onBranch)
		})
	}
}

func TestIgnoredProjectsNotDeleted(t *testing.T) {
	t.Parallel()

	remote1 := t.TempDir()
	setupGitRepo(t, remote1, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: remote1,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	projPath := filepath.Join(root, "path-1")
	jiriRunInDir(t, root, projPath, "project-config", "-ignore=true")

	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
			},
		},
	})

	jiri("update", "-gc=true")
	if !fileExists(t, projPath) {
		t.Fatalf("expected ignored project at path %q to exist but it did not", projPath)
	}
}

func TestUpdateUniverseNewProjectSamePath(t *testing.T) {
	t.Parallel()

	remote1 := t.TempDir()
	setupGitRepo(t, remote1, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: remote1,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "new-project-name",
					Path:   "path-1",
					Remote: remote1,
				},
			},
		},
	})

	jiri("update", "-gc=true")
}

func TestUpdateWhenRemoteChangesRebased(t *testing.T) {
	t.Parallel()

	remote1 := t.TempDir()
	setupGitRepo(t, remote1, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: remote1,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	runSubprocess(t, remote1, "git", "checkout", "-b", "non-main")

	projPath := filepath.Join(root, "path-1")
	runSubprocess(t, projPath, "git", "fetch", "origin", "--prune")
	runSubprocess(t, projPath, "git", "checkout", "non-main")

	updateGitRepo(t, remote1, map[string]any{
		"README": "non-main commit",
	})
	updateGitRepo(t, remote1, map[string]any{
		"file1": "file1",
	})
	file1CommitRev := currentRevision(t, remote1)
	updateGitRepo(t, remote1, map[string]any{
		"file2": "file2",
	})
	file2CommitRev := currentRevision(t, remote1)

	runSubprocess(t, projPath, "git", "fetch", "origin", "--prune")
	runSubprocess(t, projPath, "git", "cherry-pick", file1CommitRev)

	jiri("update", "-gc=false", "-rebase-tracked")

	localRev := currentRevision(t, projPath)
	if file2CommitRev != localRev {
		t.Fatalf("Current commit is %v, it should be %v", localRev, file2CommitRev)
	}
}

func TestUpdateWhenConflictMerge(t *testing.T) {
	t.Parallel()

	remote1 := t.TempDir()
	setupGitRepo(t, remote1, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: remote1,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	runSubprocess(t, remote1, "git", "checkout", "-b", "non-main")

	projPath := filepath.Join(root, "path-1")
	runSubprocess(t, projPath, "git", "fetch", "origin", "--prune")
	runSubprocess(t, projPath, "git", "checkout", "non-main")

	updateGitRepo(t, remote1, map[string]any{
		"README": "non-main commit",
	})
	updateGitRepo(t, remote1, map[string]any{
		"file1": "file1",
	})
	file1CommitRev := currentRevision(t, remote1)
	updateGitRepo(t, remote1, map[string]any{
		"file2": "file2",
	})

	runSubprocess(t, projPath, "git", "fetch", "origin", "--prune")
	runSubprocess(t, projPath, "git", "cherry-pick", file1CommitRev)
	rev := currentRevision(t, projPath)

	jiriMustFail(t, root, "update", "-gc=false")

	localRev := currentRevision(t, projPath)
	if rev != localRev {
		t.Fatalf("Current commit is %v, it should be %v", localRev, rev)
	}
	checkJiriRevFiles(t, project.Project{
		Name:   "project-1",
		Path:   projPath,
		Remote: remote1,
	})
}

func TestTagNotContainedInBranch(t *testing.T) {
	t.Parallel()

	remote1 := t.TempDir()
	setupGitRepo(t, remote1, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: remote1,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	runSubprocess(t, remote1, "git", "checkout", "-b", "non-main")
	updateGitRepo(t, remote1, map[string]any{
		"README": "non-main commit",
		"file1":  "file1",
	})
	file1CommitRev := currentRevision(t, remote1)
	runSubprocess(t, remote1, "git", "tag", "testtag")
	runSubprocess(t, remote1, "git", "checkout", "main")
	runSubprocess(t, remote1, "git", "branch", "-D", "non-main")

	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:     "project-1",
					Path:     "path-1",
					Remote:   remote1,
					Revision: "testtag",
				},
			},
		},
	})

	jiri("update", "-gc=false")

	localRev := currentRevision(t, filepath.Join(root, "path-1"))
	if file1CommitRev != localRev {
		t.Fatalf("Current commit is %v, it should be %v", localRev, file1CommitRev)
	}
}

func TestCommitOnlyReachableFromTag(t *testing.T) {
	t.Parallel()

	remote1 := t.TempDir()
	setupGitRepo(t, remote1, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: remote1,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	runSubprocess(t, remote1, "git", "checkout", "-b", "temp-branch")
	updateGitRepo(t, remote1, map[string]any{
		"README": "tag-only commit",
	})
	commitRev := currentRevision(t, remote1)
	runSubprocess(t, remote1, "git", "tag", "my-tag")
	runSubprocess(t, remote1, "git", "checkout", "main")
	runSubprocess(t, remote1, "git", "branch", "-D", "temp-branch")

	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:     "project-1",
					Path:     "path-1",
					Remote:   remote1,
					Revision: commitRev,
				},
			},
		},
	})

	runSubprocess(t, remote1, "git", "config", "uploadpack.allowAnySHA1InWant", "false")
	runSubprocess(t, remote1, "git", "config", "uploadpack.allowReachableSHA1InWant", "false")

	jiri("update", "-gc=false")

	localRev := currentRevision(t, filepath.Join(root, "path-1"))
	if commitRev != localRev {
		t.Fatalf("Expected local revision %q, got %q", commitRev, localRev)
	}
}

func testLocalBranchesAreUpdated(t *testing.T, shouldLocalBeOnABranch, rebaseAll bool) {
	t.Helper()
	remote1 := t.TempDir()
	setupGitRepo(t, remote1, map[string]any{
		"README": "initial readme",
	})
	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-1",
					Path:   "path-1",
					Remote: remote1,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	runSubprocess(t, remote1, "git", "checkout", "-b", "non-main")
	jiri("update", "-gc=false")

	updateGitRepo(t, remote1, map[string]any{
		"README": "non-main commit",
	})
	nonMainRemoteRev := currentRevision(t, remote1)

	runSubprocess(t, remote1, "git", "checkout", "main")
	updateGitRepo(t, remote1, map[string]any{
		"README": "main commit",
	})

	projPath := filepath.Join(root, "path-1")
	runSubprocess(t, projPath, "git", "checkout", "non-main")
	if !shouldLocalBeOnABranch {
		runSubprocess(t, projPath, "git", "checkout", "--detach", "HEAD")
	}

	args := []string{"update", "-gc=false"}
	if rebaseAll {
		args = append(args, "-rebase-all")
	}
	jiri(args...)

	gitLocal := gitutil.New(gitutil.RootDirOpt(projPath))
	if shouldLocalBeOnABranch && !gitLocal.IsOnBranch(t.Context()) {
		t.Fatalf("local repo should be on the branch after update")
	} else if !shouldLocalBeOnABranch && gitLocal.IsOnBranch(t.Context()) {
		t.Fatalf("local repo should be on detached head after update")
	}

	if shouldLocalBeOnABranch {
		branch, err := gitLocal.CurrentBranchName(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if branch != "non-main" {
			t.Fatalf("local repo should be on branch(non-main) it is on %q", branch)
		}
	}

	localNonMainRev, err := gitLocal.CurrentRevisionForRef(t.Context(), "non-main")
	if err != nil {
		t.Fatal(err)
	}
	if rebaseAll || shouldLocalBeOnABranch {
		if localNonMainRev != nonMainRemoteRev {
			t.Fatalf("branch non-main has different revision (%s) than remote branch (%s)", localNonMainRev, nonMainRemoteRev)
		}
	} else {
		if localNonMainRev == nonMainRemoteRev {
			t.Fatalf("branch non-main should have different revision than remote branch")
		}
	}
}

func TestLocalBranchesAreUpdated(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		onBranch  bool
		rebaseAll bool
	}{
		{name: "updated when on head", onBranch: false, rebaseAll: true},
		{name: "updated when on branch", onBranch: true, rebaseAll: true},
		{name: "not updated when on head", onBranch: false, rebaseAll: false},
		{name: "not updated when on branch", onBranch: true, rebaseAll: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testLocalBranchesAreUpdated(t, tc.onBranch, tc.rebaseAll)
		})
	}
}

func TestRemoteImportCycle(t *testing.T) {
	t.Parallel()

	remote1 := t.TempDir()
	remote2 := t.TempDir()
	setupGitRepo(t, remote1, map[string]any{
		"A": project.Manifest{
			Imports: []project.Import{
				{Manifest: "B", Name: "n2", Remote: remote2},
			},
		},
	})
	setupGitRepo(t, remote2, map[string]any{
		"B": project.Manifest{
			Imports: []project.Import{
				{Manifest: "A", Name: "n3", Remote: remote1},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "-name", "n1", "A", remote1)

	stderr := jiriMustFail(t, root, "update", "-gc=false")
	if want := "import cycle detected in remote manifest imports"; !strings.Contains(stderr, want) {
		t.Errorf("got error %v, want substr %v", stderr, want)
	}
}

func TestFileAndRemoteImportCycle(t *testing.T) {
	t.Parallel()

	remote1 := t.TempDir()
	remote2 := t.TempDir()
	setupGitRepo(t, remote1, map[string]any{
		"A": project.Manifest{
			Imports: []project.Import{
				{Manifest: "B", Root: "r2", Name: "n2", Remote: remote2},
			},
		},
		"D": project.Manifest{
			LocalImports: []project.LocalImport{
				{File: "A"},
			},
		},
	})
	setupGitRepo(t, remote2, map[string]any{
		"B": project.Manifest{
			LocalImports: []project.LocalImport{
				{File: "C"},
			},
		},
		"C": project.Manifest{
			Imports: []project.Import{
				{Manifest: "D", Root: "r3", Name: "n3", Remote: remote1},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "-name", "n1", "-manifest-root", "r1", "A", remote1)

	stderr := jiriMustFail(t, root, "update", "-gc=false")
	if want := "import cycle detected"; !strings.Contains(stderr, want) {
		t.Errorf("got error %v, want substr %v", stderr, want)
	}
}

func TestOptionalProjectsAndPackages(t *testing.T) {
	t.Parallel()

	remote0 := t.TempDir()
	setupGitRepo(t, remote0, map[string]any{"README": "initial readme"})
	remoteOpt := t.TempDir()
	setupGitRepo(t, remoteOpt, map[string]any{"README": "initial readme"})

	pkg0 := project.Package{
		Name:       "gn/gn/${platform}",
		Path:       "prebuilt/path-optional-pkg0",
		Version:    "git_revision:bdb0fd02324b120cacde634a9235405061c8ea06",
		Attributes: "debug,testing",
	}
	pkg1 := project.Package{
		Name:       "fuchsia/tools/jiri/${platform}",
		Path:       "prebuilt/path-optional-pkg1",
		Version:    "git_revision:05715c8fbbdb952ab38e50533a1b653445e74b40",
		Attributes: "",
	}

	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-0",
					Path:   "path-0",
					Remote: remote0,
				},
				{
					Name:       "project-opt",
					Path:       "path-opt",
					Remote:     remoteOpt,
					Attributes: "optional,debug",
				},
			},
			Packages: []project.Package{pkg0, pkg1},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root, "-enable-lockfile=false")
	jiri("import", "manifest", manifestRemote)

	// Default mode: optional projects and packages should not be fetched.
	jiri("update", "-gc=true")
	if !fileExists(t, filepath.Join(root, "path-0")) {
		t.Errorf("expected path-0 to exist")
	}
	if fileExists(t, filepath.Join(root, "path-opt")) {
		t.Errorf("expected path-opt not to exist")
	}
	if fileExists(t, filepath.Join(root, pkg0.Path)) {
		t.Errorf("expected %s not to exist", pkg0.Path)
	}
	if !fileExists(t, filepath.Join(root, pkg1.Path)) {
		t.Errorf("expected %s to exist", pkg1.Path)
	}

	// Setting attributes to "optional, testing"
	jiri("init", "-fetch-optional=optional, testing", root)
	jiri("update", "-gc=true")
	if !fileExists(t, filepath.Join(root, "path-0")) {
		t.Errorf("expected path-0 to exist")
	}
	if !fileExists(t, filepath.Join(root, "path-opt")) {
		t.Errorf("expected path-opt to exist")
	}
	if !fileExists(t, filepath.Join(root, pkg0.Path)) {
		t.Errorf("expected %s to exist", pkg0.Path)
	}
	if !fileExists(t, filepath.Join(root, pkg1.Path)) {
		t.Errorf("expected %s to exist", pkg1.Path)
	}

	// Reset optional attributes
	jiri("init", "-fetch-optional=nonexist", root)
	jiri("update", "-gc=true")
	if !fileExists(t, filepath.Join(root, "path-0")) {
		t.Errorf("expected path-0 to exist")
	}
	if fileExists(t, filepath.Join(root, "path-opt")) {
		t.Errorf("expected path-opt not to exist")
	}
	if fileExists(t, filepath.Join(root, pkg0.Path)) {
		t.Errorf("expected %s not to exist", pkg0.Path)
	}
	if !fileExists(t, filepath.Join(root, pkg1.Path)) {
		t.Errorf("expected %s to exist", pkg1.Path)
	}
}

func TestMultiplePackageVersions(t *testing.T) {
	t.Parallel()

	pkg0 := project.Package{
		Name:    "fuchsia/tools/jiri/${platform}",
		Path:    "path-multi-pkg0",
		Version: "git_revision:9904764ed228c7fb87bfb252762952b502d1e360",
	}
	pkg1 := project.Package{
		Name:    "fuchsia/tools/jiri/${platform}",
		Path:    "path-multi-pkg1",
		Version: "git_revision:05715c8fbbdb952ab38e50533a1b653445e74b40",
	}

	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
			},
			Packages: []project.Package{pkg0, pkg1},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root, "-enable-lockfile=false")
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=true")

	if !fileExists(t, filepath.Join(root, pkg0.Path)) {
		t.Errorf("expecting path %q exists, but it does not", pkg0.Path)
	}
	if !fileExists(t, filepath.Join(root, pkg1.Path)) {
		t.Errorf("expecting path %q exists, but it does not", pkg1.Path)
	}
}

func TestPackageConflics(t *testing.T) {
	t.Parallel()

	pkg0 := project.Package{
		Name:    "fuchsia/tools/jiri/${platform}",
		Path:    "path-multi-pkg0",
		Version: "git_revision:9904764ed228c7fb87bfb252762952b502d1e360",
	}
	pkg1 := project.Package{
		Name:    "fuchsia/tools/jiri/${platform}",
		Path:    "path-multi-pkg0",
		Version: "git_revision:05715c8fbbdb952ab38e50533a1b653445e74b40",
	}

	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
			},
			Packages: []project.Package{pkg0, pkg1},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root, "-enable-lockfile=false")
	jiri("import", "manifest", manifestRemote)
	stderr := jiriMustFail(t, root, "update", "-gc=true")
	if !strings.Contains(stderr, "conflicting packages:") {
		t.Errorf("expecting package conflicting error, but got %v", stderr)
	}
}

func TestOverrideImport(t *testing.T) {
	t.Parallel()

	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
			},
		},
	})
	firstHash := currentRevision(t, manifestRemote)
	updateGitRepo(t, manifestRemote, map[string]any{
		"README": "second commit",
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("override", "-import-manifest=manifest", "-revision="+firstHash, "manifest", manifestRemote)
	jiri("update", "-gc=false")

	currentHash := currentRevision(t, filepath.Join(root, "manifest"))
	if currentHash != firstHash {
		t.Errorf("expected git hash %q, got %q", firstHash, currentHash)
	}
}

func TestOverrideProject(t *testing.T) {
	t.Parallel()

	subprojRemote := t.TempDir()
	setupGitRepo(t, subprojRemote, map[string]any{
		"README": "initial",
	})
	firstHash := currentRevision(t, subprojRemote)
	updateGitRepo(t, subprojRemote, map[string]any{
		"README": "updated",
	})

	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:   "project-0",
					Path:   "path-0",
					Remote: subprojRemote,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("override", "-revision="+firstHash, "project-0", subprojRemote)
	jiri("update", "-gc=true")

	currentHash := currentRevision(t, filepath.Join(root, "path-0"))
	if currentHash != firstHash {
		t.Errorf("expected git hash %q, got %q", firstHash, currentHash)
	}
}

func TestUpdateUniverseWithInvalidLocalManifests(t *testing.T) {
	t.Parallel()

	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("import", "-name", "import", "manifest", "remote")
	jiriMustFail(t, root, "update", "-local-manifest-project=fake")
}

func TestUpdateDetach(t *testing.T) {
	t.Parallel()

	assertDetachedAt := func(dir, wantRev string) {
		t.Helper()
		branch := strings.TrimSpace(runSubprocess(t, dir, "git", "branch", "--show-current"))
		if branch != "" {
			t.Errorf("expected detached HEAD in %s, got branch %q", dir, branch)
		}
		if got := currentRevision(t, dir); got != wantRev {
			t.Errorf("expected HEAD in %s to be %s, got %s", dir, wantRev, got)
		}
	}

	childRemote := t.TempDir()
	setupGitRepo(t, childRemote, map[string]any{
		"BUILD.gn": "child build file",
	})
	childRev := currentRevision(t, childRemote)

	parentRemote := t.TempDir()
	setupGitRepo(t, parentRemote, map[string]any{
		"README": "initial",
	})
	parentInitialRev := currentRevision(t, parentRemote)

	manifestRemote := t.TempDir()
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:     "parent",
					Path:     "parent",
					Remote:   parentRemote,
					Revision: parentInitialRev,
				},
				{
					Name:     "child",
					Path:     "parent/child",
					Remote:   childRemote,
					Revision: childRev,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc=false")

	// Combining -detach with rebase flags or a snapshot argument should fail.
	for _, flag := range []string{"-rebase-all", "-rebase-current", "-rebase-tracked", "-rebase-untracked"} {
		stderr := jiriMustFail(t, root, "update", "-detach", flag)
		if !strings.Contains(stderr, "Cannot combine -detach with rebase flags") {
			t.Errorf("expected usage error for -detach %s, got: %s", flag, stderr)
		}
	}
	stderr := jiriMustFail(t, root, "update", "-detach", "some-snapshot")
	if !strings.Contains(stderr, "Cannot combine -detach with a snapshot argument") {
		t.Errorf("expected usage error for -detach with snapshot arg, got: %s", stderr)
	}

	// Put parent on a tracked branch and child on an untracked branch at their
	// current manifest revisions. Even when HEAD already matches the manifest
	// revision, -detach should detach both branches.
	parentDir := filepath.Join(root, "parent")
	childDir := filepath.Join(root, "parent", "child")
	runSubprocess(t, parentDir, "git", "checkout", "-b", "tracked-parent", "--track", "origin/main")
	runSubprocess(t, childDir, "git", "checkout", "-b", "local-child")

	jiri("update", "-detach", "-gc=false")
	assertDetachedAt(parentDir, parentInitialRev)
	assertDetachedAt(childDir, childRev)

	// Put parent on a local branch with a local commit not in the manifest
	// (simulating a previous un-rebased patched build), add a commit to the
	// parent remote that creates a tracked file colliding with a filename in
	// child, and move child into a subdirectory in the manifest.
	runSubprocess(t, parentDir, "git", "checkout", "-b", "patched-parent")
	writeFile(t, filepath.Join(parentDir, "LOCAL"), "local patch")
	runSubprocess(t, parentDir, "git", "add", "LOCAL")
	runSubprocess(t, parentDir, "git", "commit", "-m", "local patch commit")
	runSubprocess(t, childDir, "git", "checkout", "local-child")

	updateGitRepo(t, parentRemote, map[string]any{
		"child/BUILD.gn": "parent build file",
	})
	parentUpdatedRev := currentRevision(t, parentRemote)
	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": project.Manifest{
			Projects: []project.Project{
				{
					Name:   "manifest",
					Path:   "manifest",
					Remote: manifestRemote,
				},
				{
					Name:     "parent",
					Path:     "parent",
					Remote:   parentRemote,
					Revision: parentUpdatedRev,
				},
				{
					Name:     "child",
					Path:     "parent/child/src",
					Remote:   childRemote,
					Revision: childRev,
				},
			},
		},
	})

	// Updating with -detach should move child into parent/child/src before
	// detaching and advancing parent, avoiding clobbering child/BUILD.gn.
	jiri("update", "-detach", "-gc=false")
	newChildDir := filepath.Join(root, "parent", "child", "src")
	assertDetachedAt(parentDir, parentUpdatedRev)
	assertDetachedAt(newChildDir, childRev)
	if fileExists(t, filepath.Join(parentDir, "LOCAL")) {
		t.Errorf("expected local patch file to be removed after detaching to manifest revision")
	}
	if got := readFile(t, filepath.Join(parentDir, "child", "BUILD.gn")); got != "parent build file" {
		t.Errorf("unexpected parent/child/BUILD.gn: got %q, want %q", got, "parent build file")
	}
	if got := readFile(t, filepath.Join(newChildDir, "BUILD.gn")); got != "child build file" {
		t.Errorf("unexpected parent/child/src/BUILD.gn: got %q, want %q", got, "child build file")
	}

	// Uncommitted changes should still prevent -detach from overwriting work.
	runSubprocess(t, parentDir, "git", "checkout", "-b", "dirty-branch")
	writeFile(t, filepath.Join(parentDir, "README"), "uncommitted edit")
	jiriMustFail(t, root, "update", "-detach", "-gc=false")
	if got := strings.TrimSpace(runSubprocess(t, parentDir, "git", "branch", "--show-current")); got != "dirty-branch" {
		t.Errorf("expected parent to remain on dirty-branch, got %q", got)
	}
	if got := readFile(t, filepath.Join(parentDir, "README")); got != "uncommitted edit" {
		t.Errorf("expected uncommitted edit to be preserved, got %q", got)
	}
}
