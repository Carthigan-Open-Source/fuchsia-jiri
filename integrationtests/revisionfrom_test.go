// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package integrationtests

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.fuchsia.dev/jiri/project"
)

// TestRevisionFrom covers two manifests that import different manifests from
// the same repo and must pin the same revision of it.
func TestRevisionFrom(t *testing.T) {
	t.Parallel()

	fooRemote := t.TempDir()
	setupGitRepo(t, fooRemote, map[string]any{
		"manifests/base": project.Manifest{
			Projects: []project.Project{
				{Name: "foo", Path: "foo", Remote: fooRemote},
			},
		},
		"manifests/extended": project.Manifest{
			LocalImports: []project.LocalImport{{File: "base"}},
		},
	})
	oldRev := currentRevision(t, fooRemote)
	updateGitRepo(t, fooRemote, map[string]any{"README": "new"})
	newRev := currentRevision(t, fooRemote)

	rootRemote := t.TempDir()
	setupGitRepo(t, rootRemote, map[string]any{
		"extended/root": `<manifest>
  <imports>
    <localimport file="foo"/>
  </imports>
  <projects>
    <project name="root" path="root" remote="` + rootRemote + `"/>
  </projects>
</manifest>
`,
		"base/foo": `<manifest>
  <imports>
    <import name="foo"
            manifest="manifests/base"
            remote="` + fooRemote + `"
            revision="` + oldRev + `"/>
  </imports>
</manifest>
`,
		"extended/foo": `<manifest>
  <imports>
    <import name="foo"
            manifest="manifests/extended"
            remote="` + fooRemote + `"
            revisionfrom="../base/foo"/>
  </imports>
</manifest>
`,
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "-name=root", "extended/root", rootRemote)
	jiri("update", "-fetch-packages=false")

	fooDir := filepath.Join(root, "foo")
	if got := currentRevision(t, fooDir); got != oldRev {
		t.Fatalf("foo checked out at %s, want %s (from base/foo)", got, oldRev)
	}

	extendedFoo := filepath.Join(root, "root", "extended", "foo")
	baseFoo := filepath.Join(root, "root", "base", "foo")

	t.Run("manifest resolves revisionfrom", func(t *testing.T) {
		got := strings.TrimSpace(jiri("manifest", "-element=foo", "-template={{.Revision}}", extendedFoo))
		if got != oldRev {
			t.Errorf("jiri manifest revision = %q, want %q", got, oldRev)
		}
	})

	t.Run("edit follows revisionfrom", func(t *testing.T) {
		extendedBefore := readFile(t, extendedFoo)
		outputPath := filepath.Join(t.TempDir(), "edit.json")
		jiri("edit", "-json-output", outputPath, "-import", "foo="+newRev, extendedFoo)

		if got := readFile(t, extendedFoo); got != extendedBefore {
			t.Errorf("extended/foo changed; want it to keep revisionfrom:\n%s", got)
		}
		if got := readFile(t, baseFoo); !strings.Contains(got, newRev) {
			t.Errorf("base/foo doesn't contain new revision %s:\n%s", newRev, got)
		}

		raw, err := os.ReadFile(outputPath)
		if err != nil {
			t.Fatal(err)
		}
		var changes struct {
			Imports []struct {
				Name     string `json:"name"`
				NewRev   string `json:"new_revision"`
				Manifest string `json:"manifest"`
			} `json:"imports"`
		}
		if err := json.Unmarshal(raw, &changes); err != nil {
			t.Fatal(err)
		}
		if len(changes.Imports) != 1 || changes.Imports[0].Manifest != baseFoo || changes.Imports[0].NewRev != newRev {
			t.Errorf("edit JSON imports = %+v, want one change to %s at %s", changes.Imports, baseFoo, newRev)
		}
	})

	t.Run("update follows edited pin", func(t *testing.T) {
		// Commit the edit so update reads it from the root repo.
		runSubprocess(t, filepath.Join(root, "root"), "git", "commit", "-am", "roll foo")
		jiri("update", "-local-manifest-project=root", "-fetch-packages=false")
		if got := currentRevision(t, fooDir); got != newRev {
			t.Errorf("foo checked out at %s, want %s", got, newRev)
		}
	})

	t.Run("snapshot has literal revision", func(t *testing.T) {
		snapshot := filepath.Join(t.TempDir(), "snapshot")
		jiri("snapshot", snapshot)
		if got := readFile(t, snapshot); strings.Contains(got, "revisionfrom") {
			t.Errorf("snapshot contains revisionfrom:\n%s", got)
		}
	})
}
