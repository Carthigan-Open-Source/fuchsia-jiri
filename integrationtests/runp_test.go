// Copyright 2015 The Vanadium Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package integrationtests

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"go.fuchsia.dev/jiri/project"
)

func TestRunP(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	manifestRemote := t.TempDir()
	manifest := project.Manifest{
		Projects: []project.Project{
			{
				Name:         "manifest",
				Path:         "manifest",
				Remote:       manifestRemote,
				RemoteBranch: "main",
			},
		},
	}

	var projects []*project.Project
	for _, name := range []string{"a", "b", "c", "t1", "t2"} {
		projectPath := "r." + name
		if name == "t1" {
			projectPath = "sub/" + projectPath
		}
		if name == "t2" {
			projectPath = "sub/sub2/" + projectPath
		}
		remoteBase := t.TempDir()
		remoteDir := filepath.Join(remoteBase, projectPath)
		if err := os.MkdirAll(remoteDir, 0o755); err != nil {
			t.Fatal(err)
		}
		setupGitRepo(t, remoteDir, map[string]any{
			"README": "initial",
		})
		manifest.Projects = append(manifest.Projects, project.Project{
			Name:         projectPath,
			Path:         projectPath,
			Remote:       remoteDir,
			RemoteBranch: "main",
		})
		p := project.Project{
			Name:         projectPath,
			Path:         filepath.Join(root, projectPath),
			Remote:       remoteDir,
			RemoteBranch: "main",
		}
		projects = append(projects, &p)
	}
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})

	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update")

	manifestProject := project.Project{
		Name:   "manifest",
		Path:   filepath.Join(root, "manifest"),
		Remote: manifestRemote,
	}
	keys := []string{manifestProject.Key().String()}
	paths := []string{manifestProject.Path}
	for _, p := range projects {
		keys = append(keys, p.Key().String())
		paths = append(paths, p.Path)
	}

	cwd := projects[0].Path
	runp := func(args ...string) string {
		t.Helper()
		stdout, stderr, err := runJiri(t, root, cwd, append([]string{"runp"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(strings.Join([]string{stdout, stderr}, " "))
	}

	stdout, stderr, err := runJiri(t, root, cwd, "-q", "-v", "runp", "-collate-stdout=true", "-show-name-prefix=true", "echo")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(strings.Join([]string{stdout, stderr}, " "))
	hdr := "Project Names: manifest r.a r.b r.c sub/r.t1 sub/sub2/r.t2\n"
	hdr += "Project Keys: " + strings.Join(keys, " ") + "\n"
	want := hdr + "manifest: \nr.a: \nr.b: \nr.c: \nsub/r.t1: \nsub/sub2/r.t2:"
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("unexpected diff:\n%s", diff)
	}

	got = runp("-collate-stdout=true", "git", "rev-parse", "--abbrev-ref", "HEAD")
	if want := "HEAD\nHEAD\nHEAD\nHEAD\nHEAD\nHEAD"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	got = runp("-show-key-prefix=true", "-collate-stdout=true", "git", "rev-parse", "--abbrev-ref", "HEAD")
	if want := strings.Join(keys, ": HEAD\n") + ": HEAD"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	uncollated := runp("-show-name-prefix=true", "-collate-stdout=true", "git", "rev-parse", "--abbrev-ref", "HEAD")
	split := strings.Split(uncollated, "\n")
	slices.Sort(split)
	got = strings.TrimSpace(strings.Join(split, "\n"))
	if want := "manifest: HEAD\nr.a: HEAD\nr.b: HEAD\nr.c: HEAD\nsub/r.t1: HEAD\nsub/sub2/r.t2: HEAD"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	got = runp("-show-path-prefix=true", "-collate-stdout=true", "git", "rev-parse", "--abbrev-ref", "HEAD")
	if diff := cmp.Diff(strings.Join(paths, ": HEAD\n")+": HEAD", got); diff != "" {
		t.Errorf("Unexpected diff (-want +got):\n%s", diff)
	}

	got = runp("-projects=r.t[12]", "-show-name-prefix=true", "-collate-stdout=true", "echo")
	if want := "sub/r.t1: \nsub/sub2/r.t2:"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	rb := projects[1].Path
	rc := projects[2].Path
	t1 := projects[3].Path

	writeFile(t, filepath.Join(rb, "untracked.go"), "")

	got = runp("-untracked=true", "-show-name-prefix=true", "-collate-stdout=true", "echo")
	if want := "r.b:"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	got = runp("-no-untracked=true", "-show-name-prefix=true", "-collate-stdout=true", "echo")
	if want := "manifest: \nr.a: \nr.c: \nsub/r.t1: \nsub/sub2/r.t2:"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	writeFile(t, filepath.Join(rc, "uncommitted.go"), "")
	runSubprocess(t, rc, "git", "add", "uncommitted.go")

	got = runp("-uncommitted=true", "-show-name-prefix=true", "-collate-stdout=true", "echo")
	if want := "r.c:"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	got = runp("-no-uncommitted=true", "-show-name-prefix=true", "-collate-stdout=true", "echo")
	if want := "manifest: \nr.a: \nr.b: \nsub/r.t1: \nsub/sub2/r.t2:"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	writeFile(t, filepath.Join(rc, "untracked.go"), "")

	got = runp("-uncommitted=true", "-untracked=true", "-show-name-prefix=true", "-collate-stdout=true", "echo")
	if want := "r.c:"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	runSubprocess(t, rb, "git", "checkout", "-b", "a1")
	runSubprocess(t, rb, "git", "checkout", "-b", "b2")
	runSubprocess(t, rc, "git", "checkout", "-b", "b2")
	runSubprocess(t, t1, "git", "checkout", "-b", "a1")

	cwd = rc

	got = runp("-show-name-prefix=true", "-branch=b2", "-collate-stdout=true", "echo")
	if want := "r.b: \nr.c:"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	got = runp("-show-name-prefix=true", "-collate-stdout=true", "echo")
	if want := "manifest: \nr.a: \nr.b: \nr.c: \nsub/r.t1: \nsub/sub2/r.t2:"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	got = runp("-projects=.*", "-show-name-prefix=true", "-collate-stdout=true", "echo")
	if want := "manifest: \nr.a: \nr.b: \nr.c: \nsub/r.t1: \nsub/sub2/r.t2:"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	if err := os.MkdirAll(filepath.Join(rb, ".jiri", "a1"), 0755); err != nil {
		t.Fatal(err)
	}

	got = runp("-remote=sub", "-show-name-prefix=true", "-collate-stdout=true", "echo")
	if want := "sub/r.t1: \nsub/sub2/r.t2:"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	stdout, stderr, err = runJiri(t, root, cwd, "runp", "-exit-on-error=true", "false")
	if err == nil {
		t.Errorf("expected error with exit-on-error, got nil")
	}
	if combined := stdout + stderr; !strings.Contains(combined, "FAILED:") {
		t.Errorf("expected FAILED in output with exit-on-error, got: %q", combined)
	}

	stdout, stderr, err = runJiri(t, root, cwd, "runp", "-projects=r.a", "-collate-stdout=true", "false")
	if err != nil {
		t.Errorf("unexpected error without exit-on-error: %v", err)
	}
	if combined := stdout + stderr; !strings.Contains(combined, "FAILED:") {
		t.Errorf("expected FAILED in output, got: %q", combined)
	}

	got = runp("-projects=r.a", "-interactive=true", "echo", "hello")
	if want := "hello"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
