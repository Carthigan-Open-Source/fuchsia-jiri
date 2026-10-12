// Copyright 2019 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package integrationtests

import (
	"os"
	"path/filepath"
	"testing"

	"go.fuchsia.dev/jiri/project"
)

func TestResolveProjects(t *testing.T) {
	t.Parallel()

	subprojRemote := t.TempDir()
	setupGitRepo(t, subprojRemote, map[string]any{
		"README": "initial readme",
	})
	subprojRev := currentRevision(t, subprojRemote)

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
					Name:     "project-0",
					Path:     "path-0",
					Remote:   subprojRemote,
					Revision: subprojRev,
				},
			},
		},
	})

	root := t.TempDir()
	jiri := jiriInit(t, root)
	jiri("import", "manifest", manifestRemote)
	jiri("update")

	lockPath := filepath.Join(root, "jiri.lock")
	jiri("resolve", "-output", lockPath, "-enable-package-lock=true", "-enable-project-lock=true")

	data, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("%+v", err)
	}

	projLocks, _, _, err := project.UnmarshalLockEntries(data)
	if err != nil {
		t.Fatalf("parse generated lockfile failed due to error: %v", err)
	}

	expectedRevs := map[project.ProjectLockKey]string{
		(project.ProjectLock{Name: "manifest", Remote: manifestRemote}).Key(): "HEAD",
		(project.ProjectLock{Name: "project-0", Remote: subprojRemote}).Key(): subprojRev,
	}

	if len(expectedRevs) != len(projLocks) {
		t.Errorf("expecting %v project locks, got %v", len(expectedRevs), len(projLocks))
	}

	for k, wantRev := range expectedRevs {
		if projLock, ok := projLocks[k]; ok {
			if wantRev != projLock.Revision {
				t.Errorf("expecting revision %q for project %v, got %q", wantRev, k, projLock.Revision)
			}
		} else {
			t.Errorf("project %v not found in lockfile", k)
		}
	}
}

func TestResolvePackages(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	jiri := jiriInit(t, root)

	pkgData := `
<manifest>
	<packages>
		<package name="gn/gn/${platform}"
             version="git_revision:bdb0fd02324b120cacde634a9235405061c8ea06"
             path="buildtools/{{.OS}}-x64"/>
    	<package name="infra/tools/luci/vpython/${platform}"
             version="git_revision:9a931a5307c46b16b1c12e01e8239d4a73830b89"
             path="buildtools/{{.OS}}-x64"/>
	</packages>
</manifest>
`
	expectedLocks := []project.PackageLock{
		{
			PackageName: "gn/gn/linux-amd64",
			VersionTag:  "git_revision:bdb0fd02324b120cacde634a9235405061c8ea06",
			InstanceID:  "0uGjKAZkJXPZjtYktgEwHiNbwsut_qRsk7ZCGGxi82IC",
			LocalPath:   "buildtools/{{.OS}}-x64",
		},
		{
			PackageName: "gn/gn/mac-amd64",
			VersionTag:  "git_revision:bdb0fd02324b120cacde634a9235405061c8ea06",
			InstanceID:  "rN2F641yR4Bj-H1q8OwC_RiqRpUYxy3hryzRfPER9wcC",
			LocalPath:   "buildtools/{{.OS}}-x64",
		},
		{
			PackageName: "infra/tools/luci/vpython/linux-amd64",
			VersionTag:  "git_revision:9a931a5307c46b16b1c12e01e8239d4a73830b89",
			InstanceID:  "uCjugbKg6wMIF6_H_BHECZQdcGRebhnZ6LzSodPHQ7AC",
			LocalPath:   "buildtools/{{.OS}}-x64",
		},
		{
			PackageName: "infra/tools/luci/vpython/mac-amd64",
			VersionTag:  "git_revision:9a931a5307c46b16b1c12e01e8239d4a73830b89",
			InstanceID:  "yAdok-mh5vfwq1vCAHprmejM9iE7R1t9Wn6RxrWmAAEC",
			LocalPath:   "buildtools/{{.OS}}-x64",
		},
	}
	writeFile(t, filepath.Join(root, ".jiri_manifest"), pkgData)
	lockPath := filepath.Join(root, "jiri.lock")
	jiri("resolve", "-output", lockPath, "-enable-package-lock=true", "-enable-project-lock=true")

	data, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("read generated lockfile failed due to error: %v", err)
	}
	_, pkgLocks, _, err := project.UnmarshalLockEntries(data)
	if err != nil {
		t.Fatalf("parse generated lockfile failed due to error: %v", err)
	}
	if len(expectedLocks) != len(pkgLocks) {
		t.Errorf("expecting %v locks, got %v", len(expectedLocks), len(pkgLocks))
	}
	for _, v := range expectedLocks {
		if pkgLock, ok := pkgLocks[v.Key()]; ok {
			if pkgLock != v {
				t.Errorf("expecting instance id %v for package %q, got %v", v, v.PackageName, pkgLock)
			}
		} else {
			t.Errorf("package %q not found in generated lockfile", v.PackageName)
		}
	}
}

func TestResolvePackagesPartial(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	jiri := jiriInit(t, root)

	pkgData := `
<manifest>
	<packages>
		<package name="gn/gn/${platform}"
             version="git_revision:bdb0fd02324b120cacde634a9235405061c8ea06"
             path="buildtools/{{.OS}}-x64"/>
		<package name="infra/tools/luci/vpython/${platform}"
             version="git_revision:9a931a5307c46b16b1c12e01e8239d4a73830b89"
             path="buildtools/{{.OS}}-x64"/>
	</packages>
</manifest>
`
	lockData := `
[
	{
		"package": "gn/gn/linux-amd64",
		"version": "git_revision:bdb0fd02324b120cacde634a9235405061c8ea06",
		"instance_id": "0uGjKAZkJXPZjtYktgEwHiNbwsut_qRsk7ZCGGxi82IC"
	},
	{
		"package": "gn/gn/mac-amd64",
		"version": "git_revision:bdb0fd02324b120cacde634a9235405061c8ea06",
		"instance_id": "rN2F641yR4Bj-H1q8OwC_RiqRpUYxy3hryzRfPER9wcC"
	},
	{
		"package": "infra/tools/luci/vpython/linux-amd64",
		"version": "git_revision:d7d9ae19b9ace8164177c38a3f0afd2f698c02a7",
		"instance_id": "uiXWd9vshjd1KMvVmdopnRnfAPbWpyvqJqsWn2Rcs9kC"
	},
	{
		"package": "infra/tools/luci/vpython/mac-amd64",
		"version": "git_revision:d7d9ae19b9ace8164177c38a3f0afd2f698c02a7",
		"instance_id": "DEbIUasQv4NGfzxj9b6gYzMrZKr9kQ6mF6ZX41a_9_8C"
	}
]
`
	expectedLocks := []project.PackageLock{
		{
			PackageName: "gn/gn/linux-amd64",
			VersionTag:  "git_revision:bdb0fd02324b120cacde634a9235405061c8ea06",
			InstanceID:  "0uGjKAZkJXPZjtYktgEwHiNbwsut_qRsk7ZCGGxi82IC",
		},
		{
			PackageName: "gn/gn/mac-amd64",
			VersionTag:  "git_revision:bdb0fd02324b120cacde634a9235405061c8ea06",
			InstanceID:  "rN2F641yR4Bj-H1q8OwC_RiqRpUYxy3hryzRfPER9wcC",
		},
		{
			PackageName: "infra/tools/luci/vpython/linux-amd64",
			VersionTag:  "git_revision:9a931a5307c46b16b1c12e01e8239d4a73830b89",
			InstanceID:  "uCjugbKg6wMIF6_H_BHECZQdcGRebhnZ6LzSodPHQ7AC",
		},
		{
			PackageName: "infra/tools/luci/vpython/mac-amd64",
			VersionTag:  "git_revision:9a931a5307c46b16b1c12e01e8239d4a73830b89",
			InstanceID:  "yAdok-mh5vfwq1vCAHprmejM9iE7R1t9Wn6RxrWmAAEC",
		},
	}
	writeFile(t, filepath.Join(root, ".jiri_manifest"), pkgData)
	lockPath := filepath.Join(root, "jiri.lock")
	writeFile(t, lockPath, lockData)

	jiri("resolve", "-output", lockPath, "-enable-package-lock=true", "-enable-project-lock=true", "-full-resolve=false")

	data, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("read generated lockfile failed due to error: %v", err)
	}
	_, pkgLocks, _, err := project.UnmarshalLockEntries(data)
	if err != nil {
		t.Fatalf("parse generated lockfile failed due to error: %v", err)
	}
	if len(expectedLocks) != len(pkgLocks) {
		t.Errorf("expecting %v locks, got %v", len(expectedLocks), len(pkgLocks))
	}
	for _, v := range expectedLocks {
		if pkgLock, ok := pkgLocks[v.Key()]; ok {
			if pkgLock != v {
				t.Errorf("expecting instance %v for package %q, got %v", v, v.PackageName, pkgLock)
			}
		} else {
			t.Errorf("package %q not found in generated lockfile", v.PackageName)
		}
	}
}
