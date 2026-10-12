// Copyright 2017 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package integrationtests

import (
	"path/filepath"
	"strconv"
	"testing"

	"go.fuchsia.dev/jiri/project"
)

func TestConfig(t *testing.T) {
	t.Parallel()

	projRemote := t.TempDir()
	setupGitRepo(t, projRemote, map[string]any{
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
					Remote: projRemote,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update")

	projPath := filepath.Join(root, "path-1")

	testCases := []struct {
		args         []string
		wantIgnore   bool
		wantNoUpdate bool
		wantNoRebase bool
	}{
		{args: []string{"-ignore=true"}, wantIgnore: true},
		{args: []string{"-no-update=true", "-no-rebase=true"}, wantIgnore: true, wantNoUpdate: true, wantNoRebase: true},
		{args: nil, wantIgnore: true, wantNoUpdate: true, wantNoRebase: true},
		{args: []string{"-ignore=true", "-no-rebase=false"}, wantIgnore: true, wantNoUpdate: true, wantNoRebase: false},
		{args: []string{"-no-update=false", "-no-rebase=false"}, wantIgnore: true, wantNoUpdate: false, wantNoRebase: false},
		{args: []string{"-ignore=false", "-no-update=false", "-no-rebase=false"}, wantIgnore: false, wantNoUpdate: false, wantNoRebase: false},
	}
	for _, tc := range testCases {
		if len(tc.args) > 0 {
			jiriRunInDir(t, root, projPath, append([]string{"project-config"}, tc.args...)...)
		}
		got := jiriRunInDir(t, root, projPath, "project-config")
		want := "Config:\n" +
			"ignore: " + strconv.FormatBool(tc.wantIgnore) + "\n" +
			"no-update: " + strconv.FormatBool(tc.wantNoUpdate) + "\n" +
			"no-rebase: " + strconv.FormatBool(tc.wantNoRebase) + "\n"
		if got != want {
			t.Errorf("project-config after %v:\ngot:\n%s\nwant:\n%s", tc.args, got, want)
		}
	}
}
