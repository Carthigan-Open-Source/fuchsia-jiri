// Copyright 2015 The Vanadium Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project_test

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cipd"
	"go.fuchsia.dev/jiri/gitutil"
	"go.fuchsia.dev/jiri/jiritest"
	"go.fuchsia.dev/jiri/jiritest/xtest"
	"go.fuchsia.dev/jiri/project"
)

func TestMain(m *testing.M) {
	jiritest.IsolateGitEnv()
	m.Run()
}

func projectName(i int) string {
	return fmt.Sprintf("project-%d", i)
}

func checkProjectsMatchPaths(t *testing.T, gotProjects project.Projects, wantProjectPaths []string) {
	gotProjectPaths := []string{}
	for _, p := range gotProjects {
		gotProjectPaths = append(gotProjectPaths, p.Path)
	}
	sort.Strings(gotProjectPaths)
	sort.Strings(wantProjectPaths)
	if !reflect.DeepEqual(gotProjectPaths, wantProjectPaths) {
		t.Errorf("project paths got %v, want %v", gotProjectPaths, wantProjectPaths)
	}
}

// TestProjectKeysMatch tests that projects with same remote match when
// accessed with different URL schemes.
func TestProjectKeysMatch(t *testing.T) {
	t.Parallel()

	expected := project.Project{
		Name:   "project1",
		Remote: "https://fuchsia.googlesource.com/project1",
	}
	testProjectListsTrue := []project.Project{
		{
			Name:   "project1",
			Remote: "persistent-https://fuchsia.googlesource.com/project1",
		},
		{
			Name:   "project1",
			Remote: "sso://fuchsia/project1",
		},
	}
	testProjectListsFalse := []project.Project{
		{
			Name:   "project2",
			Remote: "https://fuchsia.googlesource.com/project2",
		},
		{
			Name:   "project1",
			Remote: "https://fuchsia.googlesource.com/project2",
		},
		{
			Name:   "project1",
			Remote: "sso://fuchia/project2",
		},
	}
	for _, item := range testProjectListsTrue {
		if item.Key() != expected.Key() {
			t.Errorf("expecting Key() to match between Projects %v and %v", expected, item)
		}
	}
	for _, item := range testProjectListsFalse {
		if item.Key() == expected.Key() {
			t.Errorf("expecting Key() to not match between Projects %v and %v", expected, item)
		}
	}
}

// TestLocalProjects tests the behavior of the LocalProjects method with
// different ScanModes.
func TestLocalProjects(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)

	// Create some projects.
	numProjects, projectPaths := 3, []string{}
	for i := 0; i < numProjects; i++ {
		name := projectName(i)
		path := filepath.Join(checkout.Root, name)
		if err := os.MkdirAll(path, 0755); err != nil {
			t.Fatal(err)
		}

		// Initialize empty git repository.  The commit is necessary, otherwise
		// "git rev-parse main" fails.
		git := gitutil.New(ctx, gitutil.UserNameOpt("John Doe"), gitutil.UserEmailOpt("john.doe@example.com"), gitutil.RootDirOpt(path))
		if err := git.Init(ctx, path); err != nil {
			t.Fatal(err)
		}
		if err := git.Commit(ctx); err != nil {
			t.Fatal(err)
		}

		// Write project metadata.
		p := project.Project{
			Path: path,
			Name: name,
		}
		if err := project.InternalWriteMetadata(ctx, p, path); err != nil {
			t.Fatalf("writeMetadata %v %v) failed: %v\n", p, path, err)
		}
		projectPaths = append(projectPaths, path)
	}

	// Create a latest update snapshot but only tell it about the first project.
	manifest := project.Manifest{
		Version: project.ManifestVersion,
		Projects: []project.Project{
			{
				Name: projectName(0),
				Path: projectPaths[0],
			},
		},
	}
	if err := os.MkdirAll(checkout.UpdateHistoryDir(), 0755); err != nil {
		t.Fatalf("MkdirAll(%v) failed: %v", checkout.UpdateHistoryDir(), err)
	}
	if err := manifest.ToFile(ctx, checkout.UpdateHistoryLatestLink()); err != nil {
		t.Fatalf("manifest.ToFile(%v) failed: %v", checkout.UpdateHistoryLatestLink(), err)
	}

	// LocalProjects with scanMode = FastScan should only find the first
	// project.
	foundProjects, err := project.LocalProjects(ctx, project.FastScan)
	if err != nil {
		t.Fatalf("LocalProjects(%v) failed: %v", project.FastScan, err)
	}
	checkProjectsMatchPaths(t, foundProjects, projectPaths[:1])

	// LocalProjects with scanMode = FullScan should find all projects.
	foundProjects, err = project.LocalProjects(ctx, project.FullScan)
	if err != nil {
		t.Fatalf("LocalProjects(%v) failed: %v", project.FastScan, err)
	}
	checkProjectsMatchPaths(t, foundProjects, projectPaths[:])

	// Check that deleting a project forces LocalProjects to run a full scan,
	// even if FastScan is specified.
	if err := os.RemoveAll(projectPaths[0]); err != nil {
		t.Fatalf("RemoveAll(%s) failed: %s", projectPaths[0], err)
	}
	foundProjects, err = project.LocalProjects(ctx, project.FastScan)
	if err != nil {
		t.Fatalf("LocalProjects(%v) failed: %v", project.FastScan, err)
	}
	checkProjectsMatchPaths(t, foundProjects, projectPaths[1:])
}

func TestLocalProjectWithConfig(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)

	var localProjects []project.Project
	for i := range 2 {
		name := projectName(i)
		path := filepath.Join(checkout.Root, name)
		if err := os.MkdirAll(path, 0755); err != nil {
			t.Fatal(err)
		}
		git := gitutil.New(ctx, gitutil.UserNameOpt("John Doe"), gitutil.UserEmailOpt("john.doe@example.com"), gitutil.RootDirOpt(path))
		if err := git.Init(ctx, path); err != nil {
			t.Fatal(err)
		}
		if err := git.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		p := project.Project{
			Path:   path,
			Name:   name,
			Remote: path,
		}
		if err := project.InternalWriteMetadata(ctx, p, path); err != nil {
			t.Fatalf("writeMetadata(%v, %v) failed: %v", p, path, err)
		}
		localProjects = append(localProjects, p)
	}

	if err := (&project.Manifest{}).ToFile(ctx, checkout.JiriManifestFile()); err != nil {
		t.Fatal(err)
	}
	if err := project.WriteUpdateHistorySnapshot(ctx, nil, nil, nil); err != nil {
		t.Fatal(err)
	}

	lc := project.LocalConfig{Ignore: true}
	if err := project.WriteLocalConfig(ctx, localProjects[1], lc); err != nil {
		t.Fatal(err)
	}
	scanModes := []project.ScanMode{project.FullScan, project.FastScan}
	for _, scanMode := range scanModes {
		newLocalProjects, err := project.LocalProjects(ctx, scanMode)
		if err != nil {
			t.Fatal(err)
		}
		for k, p := range newLocalProjects {
			expectedIgnore := k == localProjects[1].Key()
			if p.LocalConfig.Ignore != expectedIgnore {
				t.Errorf("local config ignore: got %t, want %t", p.LocalConfig.Ignore, expectedIgnore)
			}

			if p.LocalConfig.NoUpdate != false {
				t.Errorf("local config no-update: got %t, want %t", p.LocalConfig.NoUpdate, false)
			}

			if p.LocalConfig.NoRebase != false {
				t.Errorf("local config no-rebase: got %t, want %t", p.LocalConfig.NoUpdate, false)
			}
		}
	}
}

func TestFileImportCycle(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)

	// Set up the cycle .jiri_manifest -> A -> B -> A
	jiriManifest := project.Manifest{
		LocalImports: []project.LocalImport{
			{File: "A"},
		},
	}
	manifestA := project.Manifest{
		LocalImports: []project.LocalImport{
			{File: "B"},
		},
	}
	manifestB := project.Manifest{
		LocalImports: []project.LocalImport{
			{File: "A"},
		},
	}
	if err := jiriManifest.ToFile(ctx, checkout.JiriManifestFile()); err != nil {
		t.Fatal(err)
	}
	if err := manifestA.ToFile(ctx, filepath.Join(checkout.Root, "A")); err != nil {
		t.Fatal(err)
	}
	if err := manifestB.ToFile(ctx, filepath.Join(checkout.Root, "B")); err != nil {
		t.Fatal(err)
	}

	// The update should complain about the cycle.
	err := project.UpdateUniverse(ctx, project.UpdateUniverseParams{
		RunHooks:             true,
		FetchPackages:        true,
		RunHookTimeout:       project.DefaultHookTimeout,
		FetchPackagesTimeout: project.DefaultPackageTimeout,
	})
	if got, want := fmt.Sprint(err), "import cycle detected in local manifest files"; !strings.Contains(got, want) {
		t.Errorf("got error %v, want substr %v", got, want)
	}
}

func TestManifestToFromBytes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		Manifest project.Manifest
		XML      string
	}{
		{
			project.Manifest{},
			`<manifest>
</manifest>
`,
		},
		{
			project.Manifest{
				Imports: []project.Import{
					{
						Manifest:     "manifest1",
						Name:         "remoteimport1",
						Remote:       "remote1",
						Revision:     "HEAD",
						RemoteBranch: "",
					},
					{
						Manifest:     "manifest2",
						Name:         "remoteimport2",
						Remote:       "remote2",
						Revision:     "HEAD",
						RemoteBranch: "branch2",
					},
					{
						Manifest:     "manifest3",
						Name:         "remoteimport3",
						Remote:       "remote3",
						Revision:     "rev3",
						RemoteBranch: "branch3",
					},
				},
				LocalImports: []project.LocalImport{
					{File: "fileimport"},
				},
				Projects: []project.Project{
					{
						Name:         "project1",
						Path:         "path1",
						Remote:       "remote1",
						RemoteBranch: "",
						Revision:     "HEAD",
						GerritHost:   "https://test-review.googlesource.com",
						GitHooks:     "path/to/githooks",
					},
					{
						Name:         "project2",
						Path:         "path2",
						Remote:       "remote2",
						RemoteBranch: "branch2",
						Revision:     "rev2",
					},
				},
				Hooks: []project.Hook{
					{
						Name:        "testhook",
						ProjectName: "project1",
						Action:      "action.sh",
					},
				},
			},
			`<manifest>
  <imports>
    <import manifest="manifest1" name="remoteimport1" remote="remote1"/>
    <import manifest="manifest2" name="remoteimport2" remote="remote2" remotebranch="branch2"/>
    <import manifest="manifest3" name="remoteimport3" remote="remote3" revision="rev3" remotebranch="branch3"/>
    <localimport file="fileimport"/>
  </imports>
  <projects>
    <project name="project1" path="path1" remote="remote1" gerrithost="https://test-review.googlesource.com" githooks="path/to/githooks"/>
    <project name="project2" path="path2" remote="remote2" remotebranch="branch2" revision="rev2"/>
  </projects>
  <hooks>
    <hook name="testhook" action="action.sh" project="project1"/>
  </hooks>
</manifest>
`,
		},
	}
	for _, test := range tests {
		gotBytes, err := test.Manifest.ToBytes()
		if err != nil {
			t.Errorf("%+v ToBytes failed: %v", test.Manifest, err)
		}
		if got, want := string(gotBytes), test.XML; got != want {
			t.Errorf("%+v ToBytes GOT\n%v\nWANT\n%v", test.Manifest, got, want)
		}
		manifest, err := project.ManifestFromBytes([]byte(test.XML))
		if err != nil {
			t.Errorf("%+v FromBytes failed: %v", test.Manifest, err)
		}
		if got, want := manifest, &test.Manifest; !reflect.DeepEqual(got, want) {
			t.Errorf("%+v FromBytes GOT\n%#v\nWANT\n%#v", test.Manifest, got, want)
		}
	}
}

func TestProjectToFromFile(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)

	tests := []struct {
		Project project.Project
		XML     string
	}{
		{
			// Default fields are dropped when marshaled, and added when unmarshaled.
			project.Project{
				Name:         "project1",
				Path:         filepath.Join(checkout.Root, "path1"),
				Remote:       "remote1",
				RemoteBranch: "",
				Revision:     "HEAD",
			},
			`<project name="project1" path="path1" remote="remote1"/>
`,
		},
		{
			project.Project{
				Name:         "project2",
				Path:         filepath.Join(checkout.Root, "path2"),
				GitHooks:     filepath.Join(checkout.Root, "git-hooks"),
				Remote:       "remote2",
				RemoteBranch: "branch2",
				Revision:     "rev2",
			},
			`<project name="project2" path="path2" remote="remote2" remotebranch="branch2" revision="rev2" githooks="git-hooks"/>
`,
		},
	}
	for index, test := range tests {
		filename := filepath.Join(checkout.Root, fmt.Sprintf("test-%d", index))
		if err := test.Project.ToFile(ctx, filename); err != nil {
			t.Errorf("%+v ToFile failed: %v", test.Project, err)
		}
		gotBytes, err := os.ReadFile(filename)
		if err != nil {
			t.Errorf("%+v ReadFile failed: %v", test.Project, err)
		}
		if got, want := string(gotBytes), test.XML; got != want {
			t.Errorf("%+v ToFile GOT\n%v\nWANT\n%v", test.Project, got, want)
		}
		project, err := project.ProjectFromFile(ctx, filename)
		if err != nil {
			t.Errorf("%+v FromFile failed: %v", test.Project, err)
		}
		if got, want := project, &test.Project; !reflect.DeepEqual(got, want) {
			t.Errorf("%+v FromFile got %#v, want %#v", test.Project, got, want)
		}
	}
}

func TestMarshalAndUnmarshalLockEntries(t *testing.T) {
	t.Parallel()

	projectLock0 := project.ProjectLock{"https://dart.googlesource.com/web_socket_channel.git", "dart", "1.0.9"}
	pkgLock0 := project.PackageLock{
		PackageName: "fuchsia/go/mac-amd64",
		VersionTag:  "git_revision:b8bd7d94a2ae6c80ab8b6ed5900d3eeba8a777c3",
		InstanceID:  "3c33b55c1a75b900536c91181805bb8668857341",
	}

	testProjectLocks0 := project.ProjectLocks{
		projectLock0.Key(): projectLock0,
	}
	testPkgLocks0 := project.PackageLocks{
		pkgLock0.Key(): pkgLock0,
	}

	jsonData, err := project.MarshalLockEntries(testProjectLocks0, testPkgLocks0, "0.0")

	if err != nil {
		t.Errorf("marshalling lockfile failed due to error: %v", err)
	}

	projectLocks, pkgLocks, version, err := project.UnmarshalLockEntries(jsonData)
	if err != nil {
		t.Errorf("unmarshalling lockfile failed due to error: %v", err)
	}

	if version != "0.0" {
		t.Errorf("unmarshalled lockfile version does not match test data, expecting %q, got %q", "0.0", version)
	}

	if !reflect.DeepEqual(projectLocks, testProjectLocks0) {
		t.Errorf("unmarshalled project locks do not match test data, expecting %v, got %v", testProjectLocks0, projectLocks)
	}

	if !reflect.DeepEqual(pkgLocks, testPkgLocks0) {
		t.Errorf("unmarshalled locks do not match test data, expecting %v, got %v", testPkgLocks0, pkgLocks)
	}

	jsonDataV1 := []byte(`{
		"version": "1.0",
		"projects": [
			{
				"repository_url": "https://fuchsia.googlesource.com/fuchsia",
				"name": "fuchsia",
				"revision": "abcdef123456"
			}
		],
		"packages": [
			{
				"package": "fuchsia/go/mac-amd64",
				"version": "git_revision:b8bd7d94a2ae6c80ab8b6ed5900d3eeba8a777c3",
				"instance_id": "3c33b55c1a75b900536c91181805bb8668857341",
				"path": "prebuilt/tools/go/mac-x64",
				"attributes": "os:mac,arch:x64"
			}
		]
	}`)

	projectLocksV1, pkgLocksV1, versionV1, err := project.UnmarshalLockEntries(jsonDataV1)
	if err != nil {
		t.Errorf("unmarshalling lockfile v1 failed due to error: %v", err)
	}

	if versionV1 != "1.0" {
		t.Errorf("unmarshalled lockfile version v1 does not match test data, expecting %q, got %q", "1.0", versionV1)
	}

	projectLock0 = project.ProjectLock{
		Remote:   "https://fuchsia.googlesource.com/fuchsia",
		Name:     "fuchsia",
		Revision: "abcdef123456",
	}

	pkgLock0 = project.PackageLock{
		PackageName: "fuchsia/go/mac-amd64",
		VersionTag:  "git_revision:b8bd7d94a2ae6c80ab8b6ed5900d3eeba8a777c3",
		InstanceID:  "3c33b55c1a75b900536c91181805bb8668857341",
		LocalPath:   "prebuilt/tools/go/mac-x64",
		Attributes:  "os:mac,arch:x64",
	}

	testProjectLocksV1 := project.ProjectLocks{
		projectLock0.Key(): projectLock0,
	}
	testPkgLocksV1 := project.PackageLocks{
		pkgLock0.Key(): pkgLock0,
	}

	if !reflect.DeepEqual(projectLocksV1, testProjectLocksV1) {
		t.Errorf("unmarshalled project locks v1 do not match test data, expecting %v, got %v", testProjectLocksV1, projectLocksV1)
	}

	if !reflect.DeepEqual(pkgLocksV1, testPkgLocksV1) {
		t.Errorf("unmarshalled package locks v1 do not match test data, expecting %v, got %v", testPkgLocksV1, pkgLocksV1)
	}

	jsonData = []byte(`
[
	{
		"repository_url": "https://dart.googlesource.com/web_socket_channel.git",
		"name": "dart",
		"revision": "1.0.9"
	},
	{
		"repository_url": "https://dart.googlesource.com/web_socket_channel.git",
		"name": "dart",
		"revision": "1.1.0"
	}
]`)

	if _, _, _, err := project.UnmarshalLockEntries(jsonData); err == nil {
		t.Errorf("unmarshalling lockfile with conflicting data should fail but it did not happen")
	} else {
		if !strings.Contains(err.Error(), "has more than 1") {
			t.Errorf("unmarshalling lockfile with conflicting data failed due to unrelated error: %v", err)
		}
	}
}

func TestGetPath(t *testing.T) {
	t.Parallel()

	testPkgs := []project.Package{
		{Name: "test0", Version: "version", Path: "A/test0"},
		{Name: "test1/${platform}", Version: "version", Path: ""},
		{Name: "test2/${os}-${arch}", Version: "version", Path: ""},
		{Name: "test3/${platform=linux-armv6l}", Version: "version", Path: ""},
	}
	testResults := []string{
		"A/test0",
		"prebuilt/test1/",
		"prebuilt/test2/",
		"prebuilt",
	}

	for i, v := range testPkgs {
		defaultPath, err := v.ResolvePath()
		if err != nil {
			t.Errorf("TestGetPath failed due to error: %v", err)
		}
		if strings.HasSuffix(testResults[i], "/") {
			testResults[i] += cipd.CurrentPlatform.String()
		}
		if testResults[i] != defaultPath {
			t.Errorf("expecting %q, got %q", testResults[i], defaultPath)
		}
	}
}

func TestWritePackageFlags(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)

	testPkgsWAS := []project.Package{
		{Name: "test0", Version: "version", Flag: "flagfile0|internal = true|internal = false"},
		{Name: "test1", Version: "version", Flag: "flagfile1|{\"internal\" = true}|{\"internal\" = false}"},
	}
	testPkgsWoAS := []project.Package{
		{Name: "test2", Version: "version", Flag: "flagfile2|internal = true|internal = false"},
		{Name: "test3", Version: "version", Flag: "flagfile3|{\"internal\" = true}|{\"internal\" = false}"},
	}
	expected := map[string]string{
		"flagfile0": "internal = true",
		"flagfile1": "{\"internal\" = true}",
		"flagfile2": "internal = false",
		"flagfile3": "{\"internal\" = false}",
	}

	testPkgs := make(project.Packages)
	testPkgsWA := make(project.Packages)
	for _, v := range testPkgsWAS {
		testPkgs[v.Key()] = v
		testPkgsWA[v.Key()] = v
	}
	for _, v := range testPkgsWoAS {
		testPkgs[v.Key()] = v
	}

	if err := project.WritePackageFlags(ctx, testPkgs, testPkgsWA); err != nil {
		t.Errorf("WritePackageFlags failed due to error: %v", err)
	}

	for k, v := range expected {
		flagFile := filepath.Join(checkout.Root, k)
		data, err := os.ReadFile(flagFile)
		if err != nil {
			t.Errorf("read flag file %q failed due error: %v", k, err)
		}
		if string(data) != v {
			t.Errorf("expecting flag %q from file %q, got %q", v, k, string(data))
		}
	}

	// Second write with identical packages should preserve file mtimes.
	mtimes := make(map[string]time.Time)
	for k := range expected {
		fi, err := os.Stat(filepath.Join(checkout.Root, k))
		if err != nil {
			t.Fatalf("failed to stat %s: %v", k, err)
		}
		mtimes[k] = fi.ModTime()
	}
	if err := project.WritePackageFlags(ctx, testPkgs, testPkgsWA); err != nil {
		t.Errorf("WritePackageFlags second call failed: %v", err)
	}
	for k, origMtime := range mtimes {
		fi, err := os.Stat(filepath.Join(checkout.Root, k))
		if err != nil {
			t.Fatalf("failed to stat %s after second call: %v", k, err)
		}
		if !fi.ModTime().Equal(origMtime) {
			t.Errorf("file %s mtime changed on identical write: %v vs %v", k, origMtime, fi.ModTime())
		}
	}
}

func TestWriteProjectFlags(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)

	testProjsList := []project.Project{
		{Name: "test0", Revision: "version", Flag: "flagfile0|internal = true|internal = false"},
		{Name: "test1", Revision: "version", Flag: ""},
	}
	expected := map[string]string{
		"flagfile0": "internal = true",
	}

	testProjs := make(project.Projects)
	for _, v := range testProjsList {
		testProjs[v.Key()] = v
	}

	if err := project.WriteProjectFlags(ctx, testProjs); err != nil {
		t.Errorf("WritePackageFlags failed due to error: %v", err)
	}

	for k, v := range expected {
		data, err := os.ReadFile(filepath.Join(checkout.Root, k))
		if err != nil {
			t.Errorf("read flag file %q failed due error: %v", k, err)
		}
		if string(data) != v {
			t.Errorf("expecting flag %q from file %q, got %q", v, k, string(data))
		}
	}

	// Second write with identical projects should preserve file mtimes.
	mtimes := make(map[string]time.Time)
	for k := range expected {
		fi, err := os.Stat(filepath.Join(checkout.Root, k))
		if err != nil {
			t.Fatalf("failed to stat %s: %v", k, err)
		}
		mtimes[k] = fi.ModTime()
	}
	if err := project.WriteProjectFlags(ctx, testProjs); err != nil {
		t.Errorf("WriteProjectFlags second call failed: %v", err)
	}
	for k, origMtime := range mtimes {
		fi, err := os.Stat(filepath.Join(checkout.Root, k))
		if err != nil {
			t.Fatalf("failed to stat %s after second call: %v", k, err)
		}
		if !fi.ModTime().Equal(origMtime) {
			t.Errorf("file %s mtime changed on identical write: %v vs %v", k, origMtime, fi.ModTime())
		}
	}
}

func TestHostnameAllowed(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		"*.google.com,fuchsia.google.com":       true,
		"*.google.com,fuchsia.dev.google.com":   true,
		"google.com,google.com":                 true,
		"*google.com,fuchsiagoogle.com":         true,
		"google.com,fuchsiagoogle.com":          false,
		"google.com,oogle.com":                  false,
		"fuchsia-internal,fuchsia-internal":     true,
		"fuchsia-internal,fuchsia":              false,
		",":                                     true,
		"*google*.com,fuchsia.googlesource.com": false,
	}
	for k, v := range tests {
		test := strings.Split(k, ",")
		if len(test) != 2 {
			t.Errorf("expecting a single ',' in %q", k)
		}
		ret := project.HostnameAllowed(test[0], test[1])
		if v != ret {
			t.Errorf("expecting %v, got %v from test %q", v, ret, k)
		}
	}
}

func TestCheckProjectsHostnames(t *testing.T) {
	t.Parallel()

	allowList := []string{
		"*.googlesource.com",
		"fuchsia-internal",
	}
	allowListIllegal := []string{
		"*.google*.com",
		"fuchsia-internal",
	}
	testProjectListsTrue := []project.Project{
		{
			Name:   "project1",
			Remote: "https://fuchsia.googlesource.com/project1",
		},
		{
			Name:   "project2",
			Remote: "https://chromium.googlesource.com/project2",
		},
		{
			Name:   "project4",
			Remote: "sso://fuchsia-internal/project4",
		},
	}
	testProjectListsFalse := []project.Project{
		{
			Name:   "project1",
			Remote: "https://fuchsia.googlesource.com/project1",
		},
		{
			Name:   "project2",
			Remote: "https://chromium.googlesource.com/project2",
		},
		{
			Name:   "project3",
			Remote: "https://test.github.com/project3",
		},
		{
			Name:   "project4",
			Remote: "sso://fuchsia-internal/project4",
		},
	}

	mapTrue := make(project.Projects)
	for _, item := range testProjectListsTrue {
		mapTrue[item.Key()] = item
	}
	if err := project.CheckProjectsHostnames(mapTrue, allowList); err != nil {
		t.Errorf("expecting nil from CheckProjectsHostnames, but got: %v", err)
	}

	mapFalse := make(project.Projects)
	for _, item := range testProjectListsFalse {
		mapFalse[item.Key()] = item
	}
	if err := project.CheckProjectsHostnames(mapFalse, allowList); err == nil {
		t.Errorf("expecting error from CheckProjectsHostnames, but got nil")
	}

	if err := project.CheckProjectsHostnames(mapTrue, allowListIllegal); err == nil {
		t.Errorf("expecting error from CheckProjectsHostnames, but got nil")
	}
}

func TestFilterPackagesByName(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)

	p := []project.Package{
		{Name: "test0", Version: "version"},
		{Name: "test1", Version: "version"},
		{Name: "test2", Version: "version"},
		{Name: "test3", Version: "version"},
	}
	e := []project.Package{
		{Name: "test0", Version: "version"},
		{Name: "test3", Version: "version"},
	}
	pkgsToSkip := []string{"test1", "test2"}

	pkgs := make(project.Packages)
	expected := make(project.Packages)
	for _, v := range p {
		pkgs[v.Key()] = v
	}
	for _, v := range e {
		expected[v.Key()] = v
	}

	project.FilterPackagesByName(ctx, pkgs, pkgsToSkip)
	if !reflect.DeepEqual(pkgs, expected) {
		t.Errorf("filter packages got %v, want %v", pkgs, expected)
	}
}

func TestSafeWriteFile_Idempotent(t *testing.T) {
	t.Parallel()
	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	target := filepath.Join(checkout.Root, "test_file.txt")
	content := []byte("hello world")

	if err := project.SafeWriteFile(ctx, target, content); err != nil {
		t.Fatalf("SafeWriteFile failed: %v", err)
	}
	fi1, err := os.Stat(target)
	if err != nil {
		t.Fatalf("os.Stat failed: %v", err)
	}

	// Rewriting identical bytes must not modify mtime or change inode.
	if err := project.SafeWriteFile(ctx, target, content); err != nil {
		t.Fatalf("SafeWriteFile second write failed: %v", err)
	}
	fi2, err := os.Stat(target)
	if err != nil {
		t.Fatalf("os.Stat second failed: %v", err)
	}
	if !fi1.ModTime().Equal(fi2.ModTime()) {
		t.Errorf("expected mtime to remain unchanged, got %v vs %v", fi1.ModTime(), fi2.ModTime())
	}
	if !os.SameFile(fi1, fi2) {
		t.Errorf("expected file inode to remain unchanged")
	}

	// Writing modified bytes must update file content.
	newContent := []byte("hello world modified")
	if err := project.SafeWriteFile(ctx, target, newContent); err != nil {
		t.Fatalf("SafeWriteFile third write failed: %v", err)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != string(newContent) {
		t.Fatalf("expected file to have new content, got %q, err %v", string(data), err)
	}
}

func TestWriteUpdateHistorySnapshot_Idempotent(t *testing.T) {
	t.Parallel()
	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)

	if err := (&project.Manifest{}).ToFile(ctx, checkout.JiriManifestFile()); err != nil {
		t.Fatal(err)
	}

	// First write creates the initial snapshot and points latest to it.
	if err := project.WriteUpdateHistorySnapshot(ctx, nil, nil, nil); err != nil {
		t.Fatalf("WriteUpdateHistorySnapshot failed: %v", err)
	}

	latestLink := checkout.UpdateHistoryLatestLink()
	fi1, err := os.Stat(latestLink)
	if err != nil {
		t.Fatalf("failed to stat latestLink: %v", err)
	}

	// Count snapshot files in UpdateHistoryDir.
	snapshotsBefore, err := os.ReadDir(checkout.UpdateHistoryDir())
	if err != nil {
		t.Fatalf("failed to read UpdateHistoryDir: %v", err)
	}

	// Second write with identical content should be a no-op:
	// latest link timestamp must remain unchanged, no orphaned snapshot leaked,
	// and second-latest must not be rotated.
	if err := project.WriteUpdateHistorySnapshot(ctx, nil, nil, nil); err != nil {
		t.Fatalf("WriteUpdateHistorySnapshot second call failed: %v", err)
	}

	fi2, err := os.Stat(latestLink)
	if err != nil {
		t.Fatalf("failed to stat latestLink after second call: %v", err)
	}
	if !fi1.ModTime().Equal(fi2.ModTime()) {
		t.Errorf("expected latestLink mtime to remain unchanged, got %v vs %v", fi1.ModTime(), fi2.ModTime())
	}
	if !os.SameFile(fi1, fi2) {
		t.Errorf("expected latestLink inode to remain unchanged")
	}

	// Verify no orphaned snapshots were leaked.
	snapshotsAfter, err := os.ReadDir(checkout.UpdateHistoryDir())
	if err != nil {
		t.Fatalf("failed to read UpdateHistoryDir after second call: %v", err)
	}
	if len(snapshotsAfter) != len(snapshotsBefore) {
		t.Errorf("expected snapshot file count to be %d, got %d (orphan leaked)", len(snapshotsBefore), len(snapshotsAfter))
	}

	// Verify second-latest was not rotated.
	secondLatestLink := checkout.UpdateHistorySecondLatestLink()
	if _, err := os.Lstat(secondLatestLink); err == nil {
		t.Errorf("secondLatestLink should not exist after second identical write")
	}
}
