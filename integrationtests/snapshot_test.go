// Copyright 2015 The Vanadium Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package integrationtests

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"go.fuchsia.dev/jiri/project"
)

func TestSnapshot(t *testing.T) {
	t.Parallel()

	remote1 := t.TempDir()
	setupGitRepo(t, remote1, map[string]any{
		"README": "revision 1",
	})
	remote2 := t.TempDir()
	setupGitRepo(t, remote2, map[string]any{
		"README": "revision 1",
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
					Name:   "test-remote-project-1",
					Path:   "test-local-project-1",
					Remote: remote1,
				},
				{
					Name:   "test-remote-project-2",
					Path:   "test-local-project-2",
					Remote: remote2,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc")

	snapshotFile := filepath.Join(t.TempDir(), "jiri-snapshot")
	jiri("snapshot", snapshotFile)

	for _, localName := range []string{"test-local-project-1", "test-local-project-2"} {
		if err := os.RemoveAll(filepath.Join(root, localName)); err != nil {
			t.Fatal(err)
		}
	}

	jiri("update", snapshotFile)

	for _, localName := range []string{"test-local-project-1", "test-local-project-2"} {
		got := readFile(t, filepath.Join(root, localName, "README"))
		if got != "revision 1" {
			t.Fatalf("unexpected content in %s: got %q, want %q", localName, got, "revision 1")
		}
	}
}

func TestCipdSnapshot(t *testing.T) {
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
			Packages: []project.Package{
				{
					Name:    "test_package",
					Path:    "path-to-test-package",
					Version: "git_revision:05715c8fbbdb952ab38e50533a1b653445e74b40",
				},
				{
					Name:     "test_package_internal",
					Path:     "path-to-test-package-internal",
					Version:  "git_revision:05715c8fbbdb952ab38e50533a1b653445e74b41",
					Internal: true,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root, "-enable-lockfile=false")
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-fetch-packages=false")

	snapshotFile := filepath.Join(t.TempDir(), "jiri-snapshot")
	jiri("snapshot", "-cipd", snapshotFile)

	for _, suffix := range []string{".ensure", "_internal.ensure", ".version", "_internal.version"} {
		p := snapshotFile + suffix
		if !fileExists(t, p) {
			t.Errorf("expecting path %q exists, but it does not", p)
		}
	}
}

func TestCheckoutSnapshot(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		testURL bool
	}{
		{name: "url", testURL: true},
		{name: "filesystem", testURL: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testCheckoutSnapshot(t, tc.testURL)
		})
	}
}

func testCheckoutSnapshot(t *testing.T, testURL bool) {
	t.Helper()
	root := t.TempDir()
	var localProjects []project.Project
	var remotes []string
	var oldCommitRevs []string
	var latestCommitRevs []string

	for i := range 3 {
		remoteDir := t.TempDir()
		setupGitRepo(t, remoteDir, map[string]any{
			"README": "initial readme",
		})
		updateGitRepo(t, remoteDir, map[string]any{
			"file1" + strconv.Itoa(i): "file1" + strconv.Itoa(i),
		})
		oldCommitRevs = append(oldCommitRevs, currentRevision(t, remoteDir))
		updateGitRepo(t, remoteDir, map[string]any{
			"file2" + strconv.Itoa(i): "file2" + strconv.Itoa(i),
		})
		latestCommitRevs = append(latestCommitRevs, currentRevision(t, remoteDir))
		remotes = append(remotes, remoteDir)

		p := project.Project{
			Name:   fmt.Sprintf("project-%d", i),
			Path:   filepath.Join(root, fmt.Sprintf("path-%d", i)),
			Remote: remoteDir,
		}
		if i == 2 {
			p.HistoryDepth = 1
		}
		localProjects = append(localProjects, p)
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

	for i, localProject := range localProjects {
		rev := currentRevision(t, localProject.Path)
		if rev != latestCommitRevs[i] {
			t.Fatalf("Current commit for project %q is %v, it should be %v", localProject.Name, rev, latestCommitRevs[i])
		}
		if i == 1 {
			runSubprocess(t, localProject.Path, "git", "checkout", "main")
		}
	}

	snapshotManifest := &project.Manifest{Version: project.ManifestVersion}
	for i, p := range localProjects {
		p.Path = fmt.Sprintf("path-%d", i)
		snapshotManifest.Projects = append(snapshotManifest.Projects, p)
	}
	snapshotManifest.Projects[0].Revision = oldCommitRevs[0]
	snapshotManifest.Projects[1].Revision = oldCommitRevs[1]
	snapshotManifest.Projects[2].Revision = latestCommitRevs[2]

	snapshotBytes, err := snapshotManifest.ToBytes()
	if err != nil {
		t.Fatal(err)
	}
	snapshotFile := filepath.Join(t.TempDir(), "snapshot")
	writeFile(t, snapshotFile, string(snapshotBytes))
	if testURL {
		snapBytes := readFile(t, snapshotFile)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "html/text")
			fmt.Fprintln(w, snapBytes)
		}))
		defer server.Close()
		jiri("update", "-gc=false", server.URL)
	} else {
		jiri("update", "-gc=false", snapshotFile)
	}

	for i, localProject := range localProjects {
		rev := currentRevision(t, localProject.Path)
		expectedRev := snapshotManifest.Projects[i].Revision
		if rev != expectedRev {
			t.Fatalf("Current commit for project %q is %v, it should be %v", localProject.Name, rev, expectedRev)
		}
	}
}
