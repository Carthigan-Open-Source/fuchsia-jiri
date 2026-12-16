// Copyright 2017 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package integrationtests

import (
	"path/filepath"
	"strings"
	"testing"

	"go.fuchsia.dev/jiri/project"
)

func TestRunHookSimple(t *testing.T) {
	t.Parallel()

	projRemote := t.TempDir()
	setupGitRepo(t, projRemote, map[string]any{
		"file10": "file10",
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
					Remote: projRemote,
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

	jiriMustFail(t, root, "update")
	jiriMustFail(t, root, "run-hooks")
}

func TestRunHookLocalManifest(t *testing.T) {
	t.Parallel()

	projRemote := t.TempDir()
	setupGitRepo(t, projRemote, map[string]any{
		"file10": "file10",
	})

	manifestRemote := t.TempDir()
	manifest := project.Manifest{
		Projects: []project.Project{
			{
				Name:   "manifest",
				Path:   "manifest",
				Remote: manifestRemote,
			},
			{
				Name:   "project-0",
				Path:   "path-0",
				Remote: projRemote,
			},
		},
		Hooks: []project.Hook{
			{
				Name:        "hook1",
				Action:      "action.sh",
				ProjectName: "project-0",
			},
		},
	}
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)

	jiriMustFail(t, root, "update")

	manifest.Hooks[0].Action = "action1.sh"
	bytes, err := manifest.ToBytes()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "manifest", "manifest"), string(bytes))

	errOut := jiriMustFail(t, root, "run-hooks", "-local-manifest")
	if !strings.Contains(errOut, "action1.sh") {
		t.Fatalf("run-hooks should throw error for action1.sh script, got: %s", errOut)
	}
}
