// Copyright 2017 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package integrationtests

import (
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.fuchsia.dev/jiri/project"
)

type statusFlags struct {
	changes   bool
	checkHead bool
	commits   bool
	branch    string
}

func defaultStatusFlags() statusFlags {
	return statusFlags{
		changes:   true,
		checkHead: true,
		commits:   true,
	}
}

func (sf statusFlags) args() []string {
	args := []string{"-color=never", "status",
		fmt.Sprintf("-changes=%t", sf.changes),
		fmt.Sprintf("-check-head=%t", sf.checkHead),
		fmt.Sprintf("-commits=%t", sf.commits),
	}
	if sf.branch != "" {
		args = append(args, "-branch="+sf.branch)
	}
	return args
}

func setupStatusProjects(t *testing.T, numProjects int) (string, string, project.Manifest, []project.Project, []string, func(args ...string) string) {
	t.Helper()

	root := t.TempDir()
	manifestRemote := t.TempDir()
	var localProjects []project.Project
	var remoteDirs []string
	var manifest project.Manifest
	manifest.Projects = append(manifest.Projects, project.Project{
		Name:   "manifest",
		Path:   "manifest",
		Remote: manifestRemote,
	})

	for i := range numProjects {
		name := fmt.Sprintf("project-%d", i)
		relPath := fmt.Sprintf("path-%d", i)
		remoteDir := t.TempDir()
		setupGitRepo(t, remoteDir, map[string]any{
			"README": "initial",
		})
		remoteDirs = append(remoteDirs, remoteDir)
		p := project.Project{
			Name:   name,
			Path:   relPath,
			Remote: remoteDir,
		}
		manifest.Projects = append(manifest.Projects, p)
		localProjects = append(localProjects, project.Project{
			Name:   name,
			Path:   filepath.Join(root, relPath),
			Remote: remoteDir,
		})
	}
	setupGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})

	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	return root, manifestRemote, manifest, localProjects, remoteDirs, jiri
}

func createStatusCommits(t *testing.T, root string, localProjects []project.Project, remoteDirs []string) ([]string, []string, []string, []string) {
	t.Helper()

	var file1CommitRevs []string
	var file2CommitRevs []string
	var latestCommitRevs []string
	var relativePaths []string
	for i, lp := range localProjects {
		remoteDir := remoteDirs[i]
		f1 := "file1" + strconv.Itoa(i)
		writeFile(t, filepath.Join(remoteDir, f1), f1)
		runSubprocess(t, remoteDir, "git", "add", f1)
		runSubprocess(t, remoteDir, "git", "commit", "-m", f1)
		runSubprocess(t, remoteDir, "git", "checkout", "-b", "file-1")
		runSubprocess(t, remoteDir, "git", "checkout", "main")
		file1CommitRev := currentRevision(t, remoteDir)
		file1CommitRevs = append(file1CommitRevs, file1CommitRev)

		runSubprocess(t, remoteDir, "git", "checkout", "-b", "file-2")
		runSubprocess(t, remoteDir, "git", "checkout", "main")
		f2 := "file2" + strconv.Itoa(i)
		writeFile(t, filepath.Join(remoteDir, f2), f2)
		runSubprocess(t, remoteDir, "git", "add", f2)
		runSubprocess(t, remoteDir, "git", "commit", "-m", f2)
		file2CommitRev := currentRevision(t, remoteDir)
		file2CommitRevs = append(file2CommitRevs, file2CommitRev)

		f3 := "file3" + strconv.Itoa(i)
		writeFile(t, filepath.Join(remoteDir, f3), f3)
		runSubprocess(t, remoteDir, "git", "add", f3)
		runSubprocess(t, remoteDir, "git", "commit", "-m", f3)
		file3CommitRev := currentRevision(t, remoteDir)
		latestCommitRevs = append(latestCommitRevs, file3CommitRev)

		relativePath, err := filepath.Rel(root, lp.Path)
		if err != nil {
			t.Fatal(err)
		}
		relativePaths = append(relativePaths, relativePath)
	}
	return file1CommitRevs, file2CommitRevs, latestCommitRevs, relativePaths
}

func oneLineLog(t *testing.T, dir, rev string) string {
	t.Helper()
	return strings.TrimSpace(runSubprocess(t, dir, "git", "log", "--pretty=oneline", "-n", "1", "--abbrev-commit", rev))
}

func expectedStatusOutput(t *testing.T, sf statusFlags, localProjects []project.Project,
	latestCommitRevs, currentCommits, changes, currentBranch, relativePaths []string, extraCommitLogs [][]string) string {
	t.Helper()
	want := ""
	for i, localProject := range localProjects {
		includeForNotHead := sf.checkHead && currentCommits[i] != latestCommitRevs[i]
		includeForChanges := sf.changes && changes[i] != ""
		includeForCommits := sf.commits && extraCommitLogs != nil && len(extraCommitLogs[i]) != 0
		includeProject := (sf.branch == "" && (includeForNotHead || includeForChanges || includeForCommits)) ||
			(sf.branch != "" && sf.branch == currentBranch[i])
		if includeProject {
			currentLog := oneLineLog(t, localProject.Path, currentCommits[i])
			want = fmt.Sprintf("%s%s: ", want, relativePaths[i])
			if currentCommits[i] != latestCommitRevs[i] && sf.checkHead {
				log := oneLineLog(t, localProject.Path, latestCommitRevs[i])
				want = fmt.Sprintf("%s\nJIRI_HEAD: %s", want, log)
				want = fmt.Sprintf("%s\nCurrent Revision: %s", want, currentLog)
			}
			want = fmt.Sprintf("%s\nBranch: ", want)
			branchmsg := currentBranch[i]
			if branchmsg == "" {
				branchmsg = fmt.Sprintf("DETACHED-HEAD(%s)", currentLog)
			}
			want = fmt.Sprintf("%s%s", want, branchmsg)
			if extraCommitLogs != nil && sf.commits && len(extraCommitLogs[i]) != 0 {
				want = fmt.Sprintf("%s\nCommits: %d commit(s) not merged to remote", want, len(extraCommitLogs[i]))
				for _, commitLog := range extraCommitLogs[i] {
					want = fmt.Sprintf("%s\n%s", want, commitLog)
				}
			}
			if sf.changes && changes[i] != "" {
				want = fmt.Sprintf("%s\n%s", want, changes[i])
			}
			want = fmt.Sprintf("%s\n\n", want)
		}
	}
	return strings.TrimSpace(want)
}

func equalStatusBlocks(first, second string) bool {
	firstStrings := strings.Split(first, "\n\n")
	secondStrings := strings.Split(second, "\n\n")
	slices.Sort(firstStrings)
	slices.Sort(secondStrings)
	return slices.Equal(firstStrings, secondStrings)
}

func TestStatus(t *testing.T) {
	t.Parallel()

	root, _, _, localProjects, remoteDirs, jiri := setupStatusProjects(t, 3)
	file1CommitRevs, file2CommitRevs, latestCommitRevs, relativePaths := createStatusCommits(t, root, localProjects, remoteDirs)
	jiri("update")

	sf := defaultStatusFlags()
	got := strings.TrimSpace(jiri(sf.args()...))
	if got != "" {
		t.Errorf("got %s, want empty string", got)
	}

	runSubprocess(t, localProjects[1].Path, "git", "checkout", "HEAD~1")
	runSubprocess(t, localProjects[2].Path, "git", "checkout", "file-2")
	got = strings.TrimSpace(jiri(sf.args()...))
	currentCommits := []string{latestCommitRevs[0], file2CommitRevs[1], file1CommitRevs[2]}
	currentBranch := []string{"", "", "file-2"}
	changes := []string{"", "", ""}
	want := expectedStatusOutput(t, sf, localProjects, latestCommitRevs, currentCommits, changes, currentBranch, relativePaths, nil)
	if !equalStatusBlocks(got, want) {
		t.Errorf("got %s, want %s", got, want)
	}

	writeFile(t, filepath.Join(localProjects[0].Path, "untracked1"), "")
	writeFile(t, filepath.Join(localProjects[0].Path, "untracked2"), "")
	writeFile(t, filepath.Join(localProjects[2].Path, "uncommitted.go"), "")
	runSubprocess(t, localProjects[2].Path, "git", "add", "uncommitted.go")

	got = strings.TrimSpace(jiri(sf.args()...))
	changes = []string{"?? untracked1\n?? untracked2", "", "A  uncommitted.go"}
	want = expectedStatusOutput(t, sf, localProjects, latestCommitRevs, currentCommits, changes, currentBranch, relativePaths, nil)
	if !equalStatusBlocks(got, want) {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestStatusWhenUserUpdatesGitTree(t *testing.T) {
	t.Parallel()

	_, _, _, localProjects, remoteDirs, jiri := setupStatusProjects(t, 1)
	jiri("update")

	updateGitRepo(t, remoteDirs[0], map[string]any{
		"file": "file",
	})
	runSubprocess(t, localProjects[0].Path, "git", "fetch", "origin")

	sf := defaultStatusFlags()
	got := strings.TrimSpace(jiri(sf.args()...))
	if got != "" {
		t.Errorf("got %s, want empty string", got)
	}
}

func TestStatusDeleted(t *testing.T) {
	t.Parallel()

	_, manifestRemote, manifest, localProjects, _, jiri := setupStatusProjects(t, 5)
	jiri("update")

	deletedProjs := localProjects[2:]
	manifest.Projects = manifest.Projects[:3]
	updateGitRepo(t, manifestRemote, map[string]any{
		"manifest": manifest,
	})
	jiri("update", "-gc=false")

	got := strings.TrimSpace(jiri("-color=never", "status", "-d"))
	numOfLines := len(strings.Split(got, "\n"))
	if numOfLines != 3 {
		t.Errorf("got %s, wanted 3 deleted projects", got)
	}
	for _, dp := range deletedProjs {
		if !strings.Contains(got, dp.Name) {
			t.Fatalf("project %s should have been deleted, got\n%s", dp.Name, got)
		}
		if !strings.Contains(got, filepath.Base(dp.Path)) {
			t.Fatalf("project %s should have been deleted, got\n%s", dp.Path, got)
		}
	}
}

func TestStatusFlags(t *testing.T) {
	t.Parallel()

	root, _, _, localProjects, remoteDirs, jiri := setupStatusProjects(t, 6)
	file1CommitRevs, file2CommitRevs, latestCommitRevs, relativePaths := createStatusCommits(t, root, localProjects, remoteDirs)
	jiri("update")

	runSubprocess(t, localProjects[0].Path, "git", "checkout", "HEAD~1")
	runSubprocess(t, localProjects[1].Path, "git", "checkout", "file-2")
	runSubprocess(t, localProjects[3].Path, "git", "checkout", "HEAD~2")
	runSubprocess(t, localProjects[4].Path, "git", "checkout", "main")
	runSubprocess(t, localProjects[5].Path, "git", "checkout", "main")

	writeFile(t, filepath.Join(localProjects[0].Path, "untracked1"), "")
	writeFile(t, filepath.Join(localProjects[0].Path, "untracked2"), "")

	writeFile(t, filepath.Join(localProjects[1].Path, "uncommitted.go"), "")
	runSubprocess(t, localProjects[1].Path, "git", "add", "uncommitted.go")

	writeFile(t, filepath.Join(localProjects[2].Path, "untracked1"), "")
	writeFile(t, filepath.Join(localProjects[2].Path, "uncommitted.go"), "")
	runSubprocess(t, localProjects[2].Path, "git", "add", "uncommitted.go")

	var extraCommits5 []string
	for i := range 2 {
		file := fmt.Sprintf("extrafile%d", i)
		writeFile(t, filepath.Join(localProjects[5].Path, file), file+"log")
		runSubprocess(t, localProjects[5].Path, "git", "add", file)
		runSubprocess(t, localProjects[5].Path, "git", "commit", "-m", file+"log")
		log := oneLineLog(t, localProjects[5].Path, "HEAD")
		extraCommits5 = append([]string{log}, extraCommits5...)
	}
	currentCommit5 := currentRevision(t, localProjects[5].Path)
	currentCommits := []string{file2CommitRevs[0], file1CommitRevs[1], latestCommitRevs[2], file1CommitRevs[3], latestCommitRevs[4], currentCommit5}
	extraCommitLogs := [][]string{nil, nil, nil, nil, nil, extraCommits5}
	currentBranch := []string{"", "file-2", "", "", "main", "main"}
	changes := []string{"?? untracked1\n?? untracked2", "A  uncommitted.go", "A  uncommitted.go\n?? untracked1", "", "", ""}

	statusFlagsTest := func(t *testing.T, sf statusFlags) {
		t.Helper()
		got := strings.TrimSpace(jiri(sf.args()...))
		want := expectedStatusOutput(t, sf, localProjects, latestCommitRevs, currentCommits, changes, currentBranch, relativePaths, extraCommitLogs)
		if !equalStatusBlocks(got, want) {
			t.Errorf("got %s, want %s", got, want)
		}
	}

	testCases := []struct {
		name  string
		flags statusFlags
	}{
		{
			name:  "default flags",
			flags: statusFlags{changes: true, checkHead: true, commits: true},
		},
		{
			name:  "no changes",
			flags: statusFlags{changes: false, checkHead: true, commits: true},
		},
		{
			name:  "no changes, no check head",
			flags: statusFlags{changes: false, checkHead: false, commits: true},
		},
		{
			name:  "no check head",
			flags: statusFlags{changes: true, checkHead: false, commits: true},
		},
		{
			name:  "no changes, no check head, branch main",
			flags: statusFlags{changes: false, checkHead: false, commits: true, branch: "main"},
		},
		{
			name:  "no check head, no commits, branch main",
			flags: statusFlags{changes: true, checkHead: false, commits: false, branch: "main"},
		},
		{
			name:  "no changes, branch main",
			flags: statusFlags{changes: false, checkHead: true, commits: true, branch: "main"},
		},
		{
			name:  "no changes, no check head, branch file-2",
			flags: statusFlags{changes: false, checkHead: false, commits: true, branch: "file-2"},
		},
		{
			name:  "no check head, branch file-2",
			flags: statusFlags{changes: true, checkHead: false, commits: true, branch: "file-2"},
		},
		{
			name:  "no changes, branch file-2",
			flags: statusFlags{changes: false, checkHead: true, commits: true, branch: "file-2"},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			statusFlagsTest(t, tc.flags)
		})
	}
}
