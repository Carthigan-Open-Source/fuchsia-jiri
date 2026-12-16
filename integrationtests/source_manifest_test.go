// Copyright 2017 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package integrationtests

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"go.fuchsia.dev/jiri/project"
)

func TestSourceManifest(t *testing.T) {
	t.Parallel()

	numProjects := 4
	remoteDirs := make([]string, numProjects)
	manifestRemote := t.TempDir()
	manifest := project.Manifest{
		Projects: []project.Project{
			{
				Name:   "manifest",
				Path:   "manifest",
				Remote: manifestRemote,
			},
		},
	}

	for i := range numProjects {
		remoteDir := t.TempDir()
		remoteDirs[i] = remoteDir
		setupGitRepo(t, remoteDir, map[string]any{
			"README": fmt.Sprintf("proj %d", i),
		})
		if i == 2 {
			runSubprocess(t, remoteDir, "git", "checkout", "-b", "test-branch")
			updateGitRepo(t, remoteDir, map[string]any{
				"README": fmt.Sprintf("proj %d branch", i),
			})
		}
		manifest.Projects = append(manifest.Projects, project.Project{
			Name:   fmt.Sprintf("test-remote-project-%d", i+1),
			Path:   fmt.Sprintf("test-local-project-%d", i+1),
			Remote: remoteDir,
		})
	}
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc")

	localProj2 := filepath.Join(root, "test-local-project-3")
	runSubprocess(t, localProj2, "git", "checkout", "test-branch")

	localProj3 := filepath.Join(root, "test-local-project-4")
	writeFile(t, filepath.Join(localProj3, "README"), "file")
	runSubprocess(t, localProj3, "git", "add", "README")
	runSubprocess(t, localProj3, "git", "commit", "-m", "creating README")

	paths := []string{"manifest"}
	for i := range numProjects {
		paths = append(paths, fmt.Sprintf("test-local-project-%d", i+1))
	}
	revMap := make(map[string]string)
	for _, path := range paths {
		revMap[path] = currentRevision(t, filepath.Join(root, path))
	}

	smFile := filepath.Join(t.TempDir(), "jiri-sm.json")
	jiri("source-manifest", smFile)

	sm := &project.SourceManifest{
		Version:     project.SourceManifestVersion,
		Directories: make(map[string]*project.SourceManifest_Directory),
	}
	sm.Directories["manifest"] = &project.SourceManifest_Directory{
		GitCheckout: &project.SourceManifest_GitCheckout{
			RepoUrl:  manifestRemote,
			Revision: revMap["manifest"],
			FetchRef: "refs/heads/main",
		},
	}
	for i := range numProjects {
		ref := "refs/heads/main"
		if i == 2 {
			ref = "refs/heads/test-branch"
		} else if i == 3 {
			ref = ""
		}
		localName := fmt.Sprintf("test-local-project-%d", i+1)
		sm.Directories[localName] = &project.SourceManifest_Directory{
			GitCheckout: &project.SourceManifest_GitCheckout{
				RepoUrl:  remoteDirs[i],
				Revision: revMap[localName],
				FetchRef: ref,
			},
		}
	}

	want, err := json.MarshalIndent(sm, "", "  ")
	if err != nil {
		t.Fatalf("failed to serialize JSON output: %s\n", err)
	}

	got, err := os.ReadFile(smFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("GOT:\n%s, \nWANT:\n%s", string(got), string(want))
	}
}
