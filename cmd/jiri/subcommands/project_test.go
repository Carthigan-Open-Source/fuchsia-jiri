// Copyright 2020 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"go.fuchsia.dev/jiri/jiritest"
	"go.fuchsia.dev/jiri/project"
)

func TestProjectIgnoresByAttribute(t *testing.T) {
	t.Parallel()

	fake := jiritest.NewFakeJiriRoot(t)

	// Set up projects and packages with explicit attributes
	numProjects := 3
	numOptionalProjects := 2
	localProjects := []project.Project{}
	totalProjects := numProjects + numOptionalProjects
	// Project info returns the manifest project info as well.
	numManifestProjects := 1

	manifest, err := fake.ReadRemoteManifest()
	if err != nil {
		t.Fatal(err)
	}
	createRemoteProj := func(i int, attributes string) {
		name := projectName(i)
		path := fmt.Sprintf("path-%d", i)
		if err := fake.CreateRemoteProject(name); err != nil {
			t.Fatalf("failed to create remote project due to error: %v", err)
		}
		p := project.Project{
			Name:       name,
			Path:       filepath.Join(fake.Checkout.Root, path),
			Remote:     fake.Projects[name],
			Attributes: attributes,
		}
		localProjects = append(localProjects, p)
		manifest.Projects = append(manifest.Projects, p)
	}

	for i := 0; i < numProjects; i++ {
		createRemoteProj(i, "")
	}

	for i := numProjects; i < totalProjects; i++ {
		createRemoteProj(i, "optional")
	}
	if err := fake.WriteRemoteManifest(manifest); err != nil {
		t.Fatalf("failed to add projects to manifest due to error: %v", err)
	}

	// Create initial commit in each repo.
	for _, remoteProjectDir := range fake.Projects {
		writeReadme(t, fake.Context(), remoteProjectDir, "initial readme")
	}

	// Try default mode
	fake.Checkout.FetchingAttrs = ""
	fake.UpdateUniverse(true)

	outputPath := filepath.Join(t.TempDir(), "output.json")

	cmd := projectCmd{
		jsonOutput:        outputPath,
		useRemoteProjects: true,
	}

	if err := cmd.run(fake.Context(), []string{}); err != nil {
		t.Fatal(err)
	}

	var projectInfo []projectInfoOutput
	bytes, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(bytes, &projectInfo); err != nil {
		t.Fatal(err)
	}

	expectedProjects := numProjects + numManifestProjects

	if len(projectInfo) != expectedProjects {
		t.Errorf("Unexpected number of projects returned (%d, %d) (want, got)\n%v", expectedProjects, len(projectInfo), projectInfo)
	}

	// Try attributes
	fake.Checkout.FetchingAttrs = "optional"
	fake.UpdateUniverse(true)

	if err := cmd.run(fake.Context(), []string{}); err != nil {
		t.Fatal(err)
	}

	bytes, err = os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	err = json.Unmarshal(bytes, &projectInfo)
	if err != nil {
		t.Fatal(err)
	}

	expectedProjects = totalProjects + numManifestProjects

	if len(projectInfo) != expectedProjects {
		t.Errorf("Unexpected number of projects returned (%d, %d) (want, got)\n%v", expectedProjects, len(projectInfo), projectInfo)
	}
}
