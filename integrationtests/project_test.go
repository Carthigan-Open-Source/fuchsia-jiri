// Copyright 2020 The Fuchsia Authors. All rights reserved.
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

func TestProjectIgnoresByAttribute(t *testing.T) {
	t.Parallel()

	numProjects := 3
	numOptionalProjects := 2
	totalProjects := numProjects + numOptionalProjects
	numManifestProjects := 1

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

	createRemoteProj := func(i int, attributes string) {
		t.Helper()
		name := fmt.Sprintf("project-%d", i)
		path := fmt.Sprintf("path-%d", i)
		remoteDir := t.TempDir()
		setupGitRepo(t, remoteDir, map[string]any{
			"README": "initial readme",
		})
		manifest.Projects = append(manifest.Projects, project.Project{
			Name:       name,
			Path:       path,
			Remote:     remoteDir,
			Attributes: attributes,
		})
	}

	for i := range numProjects {
		createRemoteProj(i, "")
	}
	for i := numProjects; i < totalProjects; i++ {
		createRemoteProj(i, "optional")
	}

	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update", "-gc")

	outputPath := filepath.Join(t.TempDir(), "output.json")
	jiri("project", "-json-output", outputPath, "-list-remote-projects")

	var projectInfo []map[string]any
	bytes, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(bytes, &projectInfo); err != nil {
		t.Fatal(err)
	}

	expectedProjects := numProjects + numManifestProjects
	if len(projectInfo) != expectedProjects {
		t.Errorf("Unexpected number of projects returned (%d, %d) (want, got)\n%v", expectedProjects, len(projectInfo), projectInfo)
	}

	jiri("init", "-fetch-optional=optional", root)
	jiri("update", "-gc")
	jiri("project", "-json-output", outputPath, "-list-remote-projects")

	bytes, err = os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	projectInfo = nil
	if err := json.Unmarshal(bytes, &projectInfo); err != nil {
		t.Fatal(err)
	}

	expectedProjects = totalProjects + numManifestProjects
	if len(projectInfo) != expectedProjects {
		t.Errorf("Unexpected number of projects returned (%d, %d) (want, got)\n%v", expectedProjects, len(projectInfo), projectInfo)
	}
}
