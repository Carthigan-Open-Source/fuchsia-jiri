// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cipd"
	"go.fuchsia.dev/jiri/jiritest"
	"go.fuchsia.dev/jiri/jiritest/xtest"
	"go.fuchsia.dev/jiri/project"
)

func TestFetchPackagePaths(t *testing.T) {
	t.Parallel()

	fuchsiaPlat := cipd.FuchsiaPlatform(cipd.CurrentPlatform)
	platSubdir := fmt.Sprintf("%s-%s", fuchsiaPlat.OS, fuchsiaPlat.Arch)
	cipdPlatStr := cipd.CurrentPlatform.String()

	const (
		edk2IID   = "TfGjbhGrxzU0x2fYk8elEgwMTrvwe-3DSPTQe4gb0tMC"
		qemuIID   = "TDWhWdNilJMXsvMLvdrLeqjo8KHaGUEQUB82NHMFPXEC"
		parentIID = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
		childIID  = "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	)

	snapshotXML := fmt.Sprintf(`<manifest version="1.1">
  <packages>
    <package name="fuchsia/third_party/edk2" version="git_revision:edk2" path="prebuilt/third_party/edk2" platforms="%s">
      <instance name="fuchsia/third_party/edk2" id="%s"></instance>
    </package>
    <package name="fuchsia/third_party/qemu/${platform}" version="git_revision:qemu" path="prebuilt/third_party/qemu/{{.OS}}-{{.Arch}}" platforms="%s">
      <instance name="fuchsia/third_party/qemu/%s" id="%s"></instance>
    </package>
    <package name="fuchsia/third_party/parent" version="git_revision:parent" path="prebuilt/third_party/parent" platforms="%s">
      <instance name="fuchsia/third_party/parent" id="%s"></instance>
    </package>
    <package name="fuchsia/third_party/parent/child" version="git_revision:child" path="prebuilt/third_party/parent/child" platforms="%s">
      <instance name="fuchsia/third_party/parent/child" id="%s"></instance>
    </package>
    <package name="fuchsia/third_party/opt_pkg" version="git_revision:opt" path="prebuilt/third_party/opt_pkg" attributes="opt" platforms="%s">
      <instance name="fuchsia/third_party/opt_pkg" id="%s"></instance>
    </package>
  </packages>
</manifest>
`, cipdPlatStr, edk2IID, cipdPlatStr, cipdPlatStr, qemuIID, cipdPlatStr, parentIID, cipdPlatStr, childIID, cipdPlatStr, edk2IID)

	var fetchCalls atomic.Int32
	mockFetcher := func(_ context.Context, inst project.PackageCacheInstance, destDir string, _ uint) error {
		fetchCalls.Add(1)
		switch inst.InstanceID {
		case edk2IID:
			sub := filepath.Join(destDir, "qemu-x64")
			if err := os.MkdirAll(sub, 0755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(sub, "OVMF_CODE.fd"), []byte("ovmf-code"), 0644)
		case qemuIID:
			binDir := filepath.Join(destDir, "bin")
			if err := os.MkdirAll(binDir, 0755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(binDir, "qemu-system-x86_64"), []byte("#!/bin/sh\necho qemu\n"), 0755)
		case parentIID:
			if err := os.MkdirAll(destDir, 0755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(destDir, "parent.txt"), []byte("parent-data"), 0644)
		case childIID:
			if err := os.MkdirAll(destDir, 0755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(destDir, "child.txt"), []byte("child-data"), 0644)
		default:
			return fmt.Errorf("unexpected instance %+v", inst)
		}
	}
	opts := project.PrebuiltProviderOptions{
		InstanceFetcher: mockFetcher,
	}

	writeSnapshot := func(t *testing.T, root string) {
		t.Helper()
		updateHistoryDir := filepath.Join(root, jiri.RootMetaDir, "update_history")
		if err := os.MkdirAll(updateHistoryDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(updateHistoryDir, "latest"), []byte(snapshotXML), 0644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("materializes enclosing package and re-links deleted file without re-downloading", func(t *testing.T) {
		ctx := xtest.NewContext(t)
		checkout := jiri.CheckoutFromContext(ctx)
		writeSnapshot(t, checkout.Root)

		fetchCalls.Store(0)
		reqFile := "prebuilt/third_party/edk2/qemu-x64/OVMF_CODE.fd"
		if err := project.FetchPackagePaths(ctx, []string{reqFile}, 5, opts); err != nil {
			t.Fatalf("FetchPackagePaths(%s) failed: %v", reqFile, err)
		}
		if got := fetchCalls.Load(); got != 1 {
			t.Fatalf("expected 1 fetch call on cold miss, got %d", got)
		}
		// Warm hit does not invoke fetcher.
		if err := project.FetchPackagePaths(ctx, []string{reqFile}, 5, opts); err != nil {
			t.Fatalf("warm FetchPackagePaths(%s) failed: %v", reqFile, err)
		}
		if got := fetchCalls.Load(); got != 1 {
			t.Errorf("expected warm hit not to call fetcher, got %d", got)
		}
		// Deleting single file inside stamped destination re-links from cache without re-fetching.
		if err := os.Remove(filepath.Join(checkout.Root, reqFile)); err != nil {
			t.Fatal(err)
		}
		if err := project.FetchPackagePaths(ctx, []string{reqFile}, 5, opts); err != nil {
			t.Fatalf("re-link FetchPackagePaths(%s) failed: %v", reqFile, err)
		}
		if got := fetchCalls.Load(); got != 1 {
			t.Errorf("expected re-link from cache not to call fetcher, got %d", got)
		}
		if _, err := os.Stat(filepath.Join(checkout.Root, reqFile)); err != nil {
			t.Errorf("expected %s to be restored on disk: %v", reqFile, err)
		}
	})

	t.Run("resolves umbrella directory, optional attributes, and .jiri_manifest fallback", func(t *testing.T) {
		ctx := xtest.NewContext(t)
		checkout := jiri.CheckoutFromContext(ctx)
		checkout.LockfileEnabled = false
		manifestXML := fmt.Sprintf(`<manifest>
  <packages>
    <package name="fuchsia/third_party/qemu/${platform}" version="%s" path="prebuilt/third_party/qemu/{{.OS}}-{{.Arch}}" platforms="%s"/>
    <package name="fuchsia/third_party/opt_pkg" version="%s" path="prebuilt/third_party/opt_pkg" attributes="opt" platforms="%s"/>
  </packages>
</manifest>
`, qemuIID, cipdPlatStr, edk2IID, cipdPlatStr)
		if err := os.WriteFile(checkout.JiriManifestFile(), []byte(manifestXML), 0644); err != nil {
			t.Fatal(err)
		}

		// Umbrella directory matches descendant platform destination via .jiri_manifest.
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/third_party/qemu"}, 5, opts); err != nil {
			t.Fatalf("umbrella FetchPackagePaths failed: %v", err)
		}
		qemuBin := filepath.Join(checkout.Root, "prebuilt", "third_party", "qemu", platSubdir, "bin", "qemu-system-x86_64")
		if _, err := os.Stat(qemuBin); err != nil {
			t.Errorf("expected %s to exist: %v", qemuBin, err)
		}

		// Optional package is skipped until FetchingAttrs includes "opt", even if an older
		// update_history/latest snapshot without optional packages exists on disk.
		snapshotWithoutOpt := fmt.Sprintf(`<manifest version="1.1">
  <packages>
    <package name="fuchsia/third_party/qemu/${platform}" version="git_revision:qemu" path="prebuilt/third_party/qemu/{{.OS}}-{{.Arch}}" platforms="%s">
      <instance name="fuchsia/third_party/qemu/%s" id="%s"></instance>
    </package>
  </packages>
</manifest>
`, cipdPlatStr, cipdPlatStr, qemuIID)
		updateHistoryDir := filepath.Join(checkout.Root, jiri.RootMetaDir, "update_history")
		if err := os.MkdirAll(updateHistoryDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(updateHistoryDir, "latest"), []byte(snapshotWithoutOpt), 0644); err != nil {
			t.Fatal(err)
		}

		optFile := "prebuilt/third_party/opt_pkg/qemu-x64/OVMF_CODE.fd"
		if err := project.FetchPackagePaths(ctx, []string{optFile}, 5, opts); err == nil || !strings.Contains(err.Error(), "no prebuilt package found in manifest") {
			t.Fatalf("expected missing optional package error, got %v", err)
		}
		checkout.FetchingAttrs = "opt"
		if err := project.FetchPackagePaths(ctx, []string{optFile}, 5, opts); err != nil {
			t.Fatalf("FetchPackagePaths(%s) with FetchingAttrs=opt failed: %v", optFile, err)
		}
	})

	t.Run("preserves nested child destination and ignores unstamped child directory", func(t *testing.T) {
		ctx := xtest.NewContext(t)
		checkout := jiri.CheckoutFromContext(ctx)
		writeSnapshot(t, checkout.Root)

		parentFile := "prebuilt/third_party/parent/parent.txt"
		childFile := "prebuilt/third_party/parent/child/child.txt"
		if err := os.MkdirAll(filepath.Join(checkout.Root, "prebuilt", "third_party", "parent", "child"), 0755); err != nil {
			t.Fatal(err)
		}

		fetchCalls.Store(0)
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/third_party/parent"}, 5, opts); err != nil {
			t.Fatalf("fetch parent directory failed: %v", err)
		}
		if got := fetchCalls.Load(); got != 1 {
			t.Fatalf("expected unstamped child directory not to trigger child fetch when requesting parent directory, got %d calls", got)
		}
		if err := project.FetchPackagePaths(ctx, []string{childFile}, 5, opts); err != nil {
			t.Fatalf("fetch child failed: %v", err)
		}
		if err := os.Remove(filepath.Join(checkout.Root, parentFile)); err != nil {
			t.Fatal(err)
		}
		if err := project.FetchPackagePaths(ctx, []string{parentFile}, 5, opts); err != nil {
			t.Fatalf("re-fetch parent failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(checkout.Root, childFile)); err != nil {
			t.Errorf("expected child file to survive parent re-materialization: %v", err)
		}
	})

	t.Run("worktree falls back to WorktreeParentRoot prebuilt.json for internal package access", func(t *testing.T) {
		parentCtx := xtest.NewContext(t)
		parentCheckout := jiri.CheckoutFromContext(parentCtx)
		parentCheckout.PrebuiltJSON = "prebuilt.json"
		internalXML := fmt.Sprintf(`<manifest version="1.1">
  <packages>
    <package name="fuchsia/internal/edk2" version="git_revision:edk2" path="prebuilt/third_party/edk2" internal="true" platforms="%s">
      <instance name="fuchsia/internal/edk2" id="%s"></instance>
    </package>
  </packages>
</manifest>
`, cipdPlatStr, edk2IID)
		updateHistoryDir := filepath.Join(parentCheckout.Root, jiri.RootMetaDir, "update_history")
		if err := os.MkdirAll(updateHistoryDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(updateHistoryDir, "latest"), []byte(internalXML), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(parentCheckout.RootMetaDir(), parentCheckout.PrebuiltJSON), []byte(`{"internal_access": true}`), 0644); err != nil {
			t.Fatal(err)
		}

		wtCtx := xtest.NewContext(t)
		wtCheckout := jiri.CheckoutFromContext(wtCtx)
		wtCheckout.PrebuiltJSON = "prebuilt.json"
		wtCheckout.WorktreeParentRoot = parentCheckout.Root
		reqFile := "prebuilt/third_party/edk2/qemu-x64/OVMF_CODE.fd"
		if err := project.FetchPackagePaths(wtCtx, []string{reqFile}, 5, opts); err != nil {
			t.Fatalf("worktree FetchPackagePaths for internal package failed: %v", err)
		}
		// Once materialized on disk, even if prebuilt.json is removed, the pinned up-to-date fast path returns without calling FilterACL.
		if err := os.Remove(filepath.Join(parentCheckout.RootMetaDir(), parentCheckout.PrebuiltJSON)); err != nil {
			t.Fatal(err)
		}
		if err := project.FetchPackagePaths(wtCtx, []string{reqFile}, 5, opts); err != nil {
			t.Fatalf("warm FetchPackagePaths for internal package without prebuilt.json failed: %v", err)
		}
	})

	t.Run("skips packages with constrained CIPD template names excluding current platform", func(t *testing.T) {
		ctx := xtest.NewContext(t)
		checkout := jiri.CheckoutFromContext(ctx)
		// Include current platform in platforms="..." so GetPlatforms() passes on all
		// host architectures (including arm64), while the inline CIPD template
		// constrains the package to a non-host OS.
		otherOS := "windows"
		if cipd.CurrentPlatform.OS == "windows" {
			otherOS = "linux"
		}
		constrainedXML := fmt.Sprintf(`<manifest version="1.1">
  <packages>
    <package name="fuchsia/third_party/edk2" version="git_revision:edk2" path="prebuilt/third_party/edk2" platforms="%s">
      <instance name="fuchsia/third_party/edk2" id="%s"></instance>
    </package>
    <package name="fuchsia/third_party/other/${os=%s}-${arch}" version="git_revision:other" path="prebuilt/third_party/other" platforms="%s">
      <instance name="fuchsia/third_party/other/%s-amd64" id="CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC"></instance>
    </package>
  </packages>
</manifest>
`, cipdPlatStr, edk2IID, otherOS, cipdPlatStr, otherOS)
		updateHistoryDir := filepath.Join(checkout.Root, jiri.RootMetaDir, "update_history")
		if err := os.MkdirAll(updateHistoryDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(updateHistoryDir, "latest"), []byte(constrainedXML), 0644); err != nil {
			t.Fatal(err)
		}

		// Direct request for the excluded platform package must report not found.
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/third_party/other"}, 5, opts); err == nil || !strings.Contains(err.Error(), "no prebuilt package found in manifest") {
			t.Fatalf("expected missing package error for platform-excluded constrained template, got %v", err)
		}

		// Umbrella request must materialize edk2 without attempting to fetch the excluded package.
		fetchCalls.Store(0)
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/third_party"}, 5, opts); err != nil {
			t.Fatalf("umbrella FetchPackagePaths with platform-excluded sibling failed: %v", err)
		}
		if got := fetchCalls.Load(); got != 1 {
			t.Errorf("expected 1 fetch call (edk2 only), got %d", got)
		}
	})

	t.Run("falls back to .jiri_manifest on snapshot miss when attributes match", func(t *testing.T) {
		ctx := xtest.NewContext(t)
		checkout := jiri.CheckoutFromContext(ctx)
		checkout.LockfileEnabled = false

		// Snapshot has matching empty attributes but only contains edk2.
		staleSnapshotXML := fmt.Sprintf(`<manifest version="1.1">
  <packages>
    <package name="fuchsia/third_party/edk2" version="git_revision:edk2" path="prebuilt/third_party/edk2" platforms="%s">
      <instance name="fuchsia/third_party/edk2" id="%s"></instance>
    </package>
  </packages>
</manifest>
`, cipdPlatStr, edk2IID)
		updateHistoryDir := filepath.Join(checkout.Root, jiri.RootMetaDir, "update_history")
		if err := os.MkdirAll(updateHistoryDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(updateHistoryDir, "latest"), []byte(staleSnapshotXML), 0644); err != nil {
			t.Fatal(err)
		}

		// Local .jiri_manifest adds qemu.
		localManifestXML := fmt.Sprintf(`<manifest>
  <packages>
    <package name="fuchsia/third_party/edk2" version="%s" path="prebuilt/third_party/edk2" platforms="%s"/>
    <package name="fuchsia/third_party/qemu/${platform}" version="%s" path="prebuilt/third_party/qemu/{{.OS}}-{{.Arch}}" platforms="%s"/>
  </packages>
</manifest>
`, edk2IID, cipdPlatStr, qemuIID, cipdPlatStr)
		if err := os.WriteFile(checkout.JiriManifestFile(), []byte(localManifestXML), 0644); err != nil {
			t.Fatal(err)
		}

		qemuBinRel := filepath.Join("prebuilt", "third_party", "qemu", platSubdir, "bin", "qemu-system-x86_64")
		if err := project.FetchPackagePaths(ctx, []string{qemuBinRel}, 5, opts); err != nil {
			t.Fatalf("FetchPackagePaths(%s) with local .jiri_manifest addition failed: %v", qemuBinRel, err)
		}
		if _, err := os.Stat(filepath.Join(checkout.Root, qemuBinRel)); err != nil {
			t.Errorf("expected %s to be materialized via .jiri_manifest fallback: %v", qemuBinRel, err)
		}
	})

	t.Run("preserves cipd auth-login hint when up-to-date public package is batched with ACL-filtered internal package", func(t *testing.T) {
		ctx := xtest.NewContext(t)
		checkout := jiri.CheckoutFromContext(ctx)
		jiritest.InstallFakeCIPDACL(t, checkout.CIPDPath())

		mixedXML := fmt.Sprintf(`<manifest version="1.1">
  <packages>
    <package name="fuchsia/third_party/edk2" version="git_revision:edk2" path="prebuilt/third_party/edk2" platforms="%s">
      <instance name="fuchsia/third_party/edk2" id="%s"></instance>
    </package>
    <package name="denied/internal_tool" version="git_revision:internal" path="prebuilt/internal/tool" internal="true" platforms="%s">
      <instance name="denied/internal_tool" id="%s"></instance>
    </package>
  </packages>
</manifest>
`, cipdPlatStr, edk2IID, cipdPlatStr, childIID)
		updateHistoryDir := filepath.Join(checkout.Root, jiri.RootMetaDir, "update_history")
		if err := os.MkdirAll(updateHistoryDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(updateHistoryDir, "latest"), []byte(mixedXML), 0644); err != nil {
			t.Fatal(err)
		}

		// Pre-materialize edk2 so the remaining public destination is already up to date.
		edk2File := "prebuilt/third_party/edk2/qemu-x64/OVMF_CODE.fd"
		if err := project.FetchPackagePaths(ctx, []string{edk2File}, 5, opts); err != nil {
			t.Fatalf("pre-fetch edk2 failed: %v", err)
		}

		err := project.FetchPackagePaths(ctx, []string{edk2File, "prebuilt/internal/tool/bin"}, 5, opts)
		if err == nil {
			t.Fatalf("expected error for ACL-filtered internal package, got nil")
		}
		if !strings.Contains(err.Error(), "cipd auth-login") {
			t.Errorf("expected 'cipd auth-login' hint in error, got: %v", err)
		}
	})
}

func TestPackageMaterializeInSourceManifestRoundTrip(t *testing.T) {
	t.Parallel()

	rawXML := `<manifest>
  <packages>
    <package name="fuchsia/pkg/default" version="v1" path="prebuilt/default"/>
    <package name="fuchsia/pkg/explicit_true" version="v1" path="prebuilt/true" materialize-in-source="true"/>
    <package name="fuchsia/pkg/build_only" version="v1" path="prebuilt/build_only" materialize-in-source="false"/>
  </packages>
</manifest>
`
	m, err := project.ManifestFromBytes([]byte(rawXML))
	if err != nil {
		t.Fatalf("ManifestFromBytes failed: %v", err)
	}
	if len(m.Packages) != 3 {
		t.Fatalf("got %d packages, want 3", len(m.Packages))
	}
	byName := make(map[string]project.Package, len(m.Packages))
	for _, p := range m.Packages {
		byName[p.Name] = p
	}
	if !byName["fuchsia/pkg/default"].ShouldMaterializeInSource() {
		t.Errorf("expected default package ShouldMaterializeInSource() = true")
	}
	if !byName["fuchsia/pkg/explicit_true"].ShouldMaterializeInSource() {
		t.Errorf("expected explicit_true package ShouldMaterializeInSource() = true")
	}
	if byName["fuchsia/pkg/build_only"].ShouldMaterializeInSource() {
		t.Errorf("expected build_only package ShouldMaterializeInSource() = false")
	}

	serialized, err := m.ToBytes()
	if err != nil {
		t.Fatalf("ToBytes failed: %v", err)
	}
	serializedStr := string(serialized)
	if !strings.Contains(serializedStr, `materialize-in-source="false"`) {
		t.Errorf("expected ToBytes output to preserve materialize-in-source=\"false\", got:\n%s", serializedStr)
	}
	if strings.Contains(serializedStr, `materialize-in-source="true"`) {
		t.Errorf("expected ToBytes output to omit default materialize-in-source=\"true\", got:\n%s", serializedStr)
	}
}

func TestLoadWorktreePackageIndexMaterializeInSourceFalse(t *testing.T) {
	t.Parallel()

	cipdPlatStr := cipd.CurrentPlatform.String()
	const (
		inSourceIID  = "1111111111111111111111111111111111111111111"
		buildOnlyIID = "2222222222222222222222222222222222222222222"
	)

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)

	falseVal := false
	inSourcePkg := project.Package{
		Name:      "fuchsia/third_party/in_source",
		Version:   "git_revision:1",
		Path:      "prebuilt/third_party/in_source",
		Platforms: cipdPlatStr,
		Instances: []project.PackageInstance{{Name: "fuchsia/third_party/in_source", ID: inSourceIID}},
	}
	buildOnlyPkg := project.Package{
		Name:                "fuchsia/third_party/build_only",
		Version:             "git_revision:2",
		Path:                "prebuilt/third_party/build_only/nested",
		Platforms:           cipdPlatStr,
		MaterializeInSource: &falseVal,
		Instances:           []project.PackageInstance{{Name: "fuchsia/third_party/build_only", ID: buildOnlyIID}},
	}
	pkgs := project.Packages{
		inSourcePkg.Key():  inSourcePkg,
		buildOnlyPkg.Key(): buildOnlyPkg,
	}

	// Before buildOnlyPkg is cached on disk, LoadWorktreePackageIndex excludes it from both
	// DestinationsByWorkspace and Instances.
	idx, err := project.LoadWorktreePackageIndex(ctx, pkgs)
	if err != nil {
		t.Fatalf("LoadWorktreePackageIndex failed: %v", err)
	}
	dests := idx.DestinationsFor(checkout.Root)
	if len(dests) != 1 || dests[0].RelPath != "prebuilt/third_party/in_source" {
		t.Fatalf("expected only in_source destination, got %+v", dests)
	}
	if len(idx.Instances) != 1 || idx.Instances[0].InstanceID != inSourceIID {
		t.Fatalf("expected only inSourceIID in Instances when buildOnlyIID is not cached, got %+v", idx.Instances)
	}

	// Once buildOnlyIID exists in .jiri_root/packages/instances/, LoadWorktreePackageIndex
	// retains buildOnlyIID in Instances so jiri update will not prune it, while still
	// excluding it from DestinationsByWorkspace.
	cache := project.NewPackageCache(checkout.PackageCacheDir())
	buildOnlyInst := project.PackageCacheInstance{
		Name:       "fuchsia/third_party/build_only",
		Version:    "git_revision:2",
		InstanceID: buildOnlyIID,
	}
	if err := os.MkdirAll(cache.InstanceDir(buildOnlyInst), 0755); err != nil {
		t.Fatal(err)
	}
	idxWithCached, err := project.LoadWorktreePackageIndex(ctx, pkgs)
	if err != nil {
		t.Fatalf("LoadWorktreePackageIndex with cached instance failed: %v", err)
	}
	if len(idxWithCached.DestinationsFor(checkout.Root)) != 1 {
		t.Fatalf("expected DestinationsFor to still exclude buildOnlyPkg, got %+v", idxWithCached.DestinationsFor(checkout.Root))
	}
	if len(idxWithCached.Instances) != 2 {
		t.Fatalf("expected both inSourceIID and cached buildOnlyIID in Instances, got %+v", idxWithCached.Instances)
	}

	// An unpinned materialize-in-source="false" package that is not installed in .cipd/pkgs
	// must be skipped without invoking cipd ensure-file-resolve (even when another instance
	// exists in instances/).
	// Remove any hardlinked shared test CIPD binary before writing the fake script
	// so os.TempDir()'s cached binary is not overwritten.
	if err := os.Remove(checkout.CIPDPath()); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(checkout.CIPDPath()), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(checkout.CIPDPath(), []byte("#!/bin/sh\necho 'cipd should not be invoked' >&2\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	unpinnedBuildOnlyPkg := project.Package{
		Name:                "fuchsia/third_party/unpinned_build_only",
		Version:             "latest",
		Path:                "prebuilt/third_party/unpinned_build_only",
		Platforms:           cipdPlatStr,
		MaterializeInSource: &falseVal,
	}
	pkgs[unpinnedBuildOnlyPkg.Key()] = unpinnedBuildOnlyPkg
	idxWithUnpinned, err := project.LoadWorktreePackageIndex(ctx, pkgs)
	if err != nil {
		t.Fatalf("LoadWorktreePackageIndex with uncached unpinned build-only pkg failed: %v", err)
	}
	if len(idxWithUnpinned.Instances) != 2 {
		t.Fatalf("expected uncached unpinned build-only pkg not to alter Instances, got %+v", idxWithUnpinned.Instances)
	}
}

func TestCIPDPrebuiltProviderPrunesRolledUnmaterializedCacheWhenIndexEmpty(t *testing.T) {
	t.Parallel()

	cipdPlatStr := cipd.CurrentPlatform.String()
	const (
		oldBuildOnlyIID = "3333333333333333333333333333333333333333333"
		newBuildOnlyIID = "4444444444444444444444444444444444444444444"
	)

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	cache := project.NewPackageCache(checkout.PackageCacheDir())

	// Seed cache with a previously fetched build-only instance (including a read-only
	// directory and .cipd/pkgs metadata) and a current format version stamp.
	oldInst := project.PackageCacheInstance{
		Name:       "fuchsia/third_party/build_only",
		Version:    "git_revision:old",
		InstanceID: oldBuildOnlyIID,
	}
	roDir := filepath.Join(cache.InstanceDir(oldInst), "ro")
	if err := os.MkdirAll(roDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roDir, "tool"), []byte("old-tool"), 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roDir, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0755) })

	cipdSlotDir := filepath.Join(cache.Root(), ".cipd", "pkgs", "0")
	if err := os.MkdirAll(cipdSlotDir, 0755); err != nil {
		t.Fatal(err)
	}
	desc := fmt.Sprintf(`{"subdir":"instances/%s","package_name":"fuchsia/third_party/build_only"}`, oldBuildOnlyIID)
	if err := os.WriteFile(filepath.Join(cipdSlotDir, "description.json"), []byte(desc), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache.Root(), project.PackageCacheFormatVersionFileName), []byte(fmt.Sprintf("%d\n", project.CurrentPackageCacheFormatVersion)), 0644); err != nil {
		t.Fatal(err)
	}

	// Active manifest only contains the rolled unfetched materialize-in-source="false" package.
	falseVal := false
	rolledPkg := project.Package{
		Name:                "fuchsia/third_party/build_only",
		Version:             "git_revision:new",
		Path:                "prebuilt/third_party/build_only",
		Platforms:           cipdPlatStr,
		MaterializeInSource: &falseVal,
		Instances:           []project.PackageInstance{{Name: "fuchsia/third_party/build_only", ID: newBuildOnlyIID}},
	}
	pkgs := project.Packages{rolledPkg.Key(): rolledPkg}

	if err := project.RunUnifiedPackageCachePipeline(ctx, pkgs, 5); err != nil {
		t.Fatalf("RunUnifiedPackageCachePipeline failed: %v", err)
	}
	if _, err := os.Stat(cache.InstanceDir(oldInst)); !os.IsNotExist(err) {
		t.Errorf("expected stale rolled instance %s to be pruned, got err=%v", oldBuildOnlyIID, err)
	}
	if installed := cache.InstalledInstances(); len(installed) != 0 {
		t.Errorf("expected no installed instances after pruning empty index, got %+v", installed)
	}
	if _, err := os.Stat(filepath.Join(cache.Root(), project.PackageCacheFormatVersionFileName)); err != nil {
		t.Errorf("expected format version file to remain after pruning, got err=%v", err)
	}
}

func TestFetchPackagePaths_MaterializeInSourceFalse(t *testing.T) {
	t.Parallel()

	cipdPlatStr := cipd.CurrentPlatform.String()
	const (
		inSourceIID      = "1111111111111111111111111111111111111111111"
		buildOnlyIID     = "2222222222222222222222222222222222222222222"
		parentIID        = "3333333333333333333333333333333333333333333"
		buildOnlyChildID = "4444444444444444444444444444444444444444444"
		layeredInSrcIID  = "5555555555555555555555555555555555555555555"
		layeredBuildIID  = "6666666666666666666666666666666666666666666"
		publicChildIID   = "7777777777777777777777777777777777777777777"
		internalChildIID = "8888888888888888888888888888888888888888888"
	)

	mixedXML := fmt.Sprintf(`<manifest version="1.1">
  <packages>
    <package name="fuchsia/third_party/in_source" version="git_revision:1" path="prebuilt/third_party/in_source" platforms="%s">
      <instance name="fuchsia/third_party/in_source" id="%s"></instance>
    </package>
    <package name="fuchsia/third_party/build_only" version="git_revision:2" path="prebuilt/third_party/build_only" platforms="%s" materialize-in-source="false">
      <instance name="fuchsia/third_party/build_only" id="%s"></instance>
    </package>
    <package name="fuchsia/only_build/tool" version="git_revision:3" path="prebuilt/only_build/tool" platforms="%s" materialize-in-source="false">
      <instance name="fuchsia/only_build/tool" id="%s"></instance>
    </package>
    <package name="denied/internal_build_only" version="git_revision:4" path="prebuilt/internal/build_only" internal="true" platforms="%s" materialize-in-source="false">
      <instance name="denied/internal_build_only" id="%s"></instance>
    </package>
    <package name="allowed/internal_build_only" version="git_revision:5" path="prebuilt/internal/allowed_build_only" internal="true" platforms="%s" materialize-in-source="false">
      <instance name="allowed/internal_build_only" id="%s"></instance>
    </package>
    <package name="fuchsia/nested/parent" version="git_revision:6" path="prebuilt/nested/parent" platforms="%s">
      <instance name="fuchsia/nested/parent" id="%s"></instance>
    </package>
    <package name="fuchsia/nested/build_only_child" version="git_revision:7" path="prebuilt/nested/parent/build_only_child" platforms="%s" materialize-in-source="false">
      <instance name="fuchsia/nested/build_only_child" id="%s"></instance>
    </package>
    <package name="fuchsia/layered/in_source" version="git_revision:8" path="prebuilt/layered/shared" platforms="%s">
      <instance name="fuchsia/layered/in_source" id="%s"></instance>
    </package>
    <package name="fuchsia/layered/build_only" version="git_revision:9" path="prebuilt/layered/shared" platforms="%s" materialize-in-source="false">
      <instance name="fuchsia/layered/build_only" id="%s"></instance>
    </package>
    <package name="denied/build_only_parent" version="git_revision:10" path="prebuilt/bo_parent" internal="true" platforms="%s" materialize-in-source="false">
      <instance name="denied/build_only_parent" id="%s"></instance>
    </package>
    <package name="fuchsia/public_child" version="git_revision:11" path="prebuilt/bo_parent/public_child" platforms="%s">
      <instance name="fuchsia/public_child" id="%s"></instance>
    </package>
    <package name="fuchsia/public_bo_parent" version="git_revision:12" path="prebuilt/pub_bo_parent" platforms="%s" materialize-in-source="false">
      <instance name="fuchsia/public_bo_parent" id="%s"></instance>
    </package>
    <package name="denied/internal_child" version="git_revision:13" path="prebuilt/pub_bo_parent/internal_child" internal="true" platforms="%s">
      <instance name="denied/internal_child" id="%s"></instance>
    </package>
  </packages>
</manifest>
`, cipdPlatStr, inSourceIID,
		cipdPlatStr, buildOnlyIID,
		cipdPlatStr, buildOnlyIID,
		cipdPlatStr, buildOnlyIID,
		cipdPlatStr, buildOnlyIID,
		cipdPlatStr, parentIID,
		cipdPlatStr, buildOnlyChildID,
		cipdPlatStr, layeredInSrcIID,
		cipdPlatStr, layeredBuildIID,
		cipdPlatStr, buildOnlyIID,
		cipdPlatStr, publicChildIID,
		cipdPlatStr, buildOnlyIID,
		cipdPlatStr, internalChildIID)

	setupEnv := func(t *testing.T) (context.Context, *jiri.Checkout, *atomic.Int32, func(context.Context, project.PackageCacheInstance, string, uint) error, func() map[string]int) {
		t.Helper()
		var fetchCalls atomic.Int32
		mockFetcher := func(_ context.Context, inst project.PackageCacheInstance, destDir string, _ uint) error {
			fetchCalls.Add(1)
			if err := os.MkdirAll(destDir, 0755); err != nil {
				return err
			}
			switch inst.InstanceID {
			case inSourceIID:
				return os.WriteFile(filepath.Join(destDir, "in_source.txt"), []byte("in-source"), 0644)
			case buildOnlyIID:
				return os.WriteFile(filepath.Join(destDir, "tool"), []byte("tool"), 0755)
			case parentIID:
				return os.WriteFile(filepath.Join(destDir, "parent.txt"), []byte("parent"), 0644)
			case buildOnlyChildID:
				return os.WriteFile(filepath.Join(destDir, "child.txt"), []byte("child"), 0644)
			case layeredInSrcIID:
				return os.WriteFile(filepath.Join(destDir, "in_source_layer.txt"), []byte("in-source-layer"), 0644)
			case layeredBuildIID:
				return os.WriteFile(filepath.Join(destDir, "build_only_layer.txt"), []byte("build-only-layer"), 0644)
			case publicChildIID:
				return os.WriteFile(filepath.Join(destDir, "pub_child.txt"), []byte("pub-child"), 0644)
			case internalChildIID:
				return os.WriteFile(filepath.Join(destDir, "int_child.txt"), []byte("int-child"), 0644)
			default:
				return fmt.Errorf("unexpected instance %+v", inst)
			}
		}

		ctx := xtest.NewContext(t)
		checkout := jiri.CheckoutFromContext(ctx)
		aclCalls := jiritest.InstallFakeCIPDACL(t, checkout.CIPDPath())
		uhDir := filepath.Join(checkout.Root, jiri.RootMetaDir, "update_history")
		if err := os.MkdirAll(uhDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(uhDir, "latest"), []byte(mixedXML), 0644); err != nil {
			t.Fatal(err)
		}
		return ctx, checkout, &fetchCalls, mockFetcher, aclCalls
	}

	writeStaleStampedDest := func(t *testing.T, checkout *jiri.Checkout, relPath, pkgName, version, iid, fileName string) {
		t.Helper()
		dir := filepath.Join(checkout.Root, relPath)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if fileName != "" {
			if err := os.WriteFile(filepath.Join(dir, fileName), []byte("stale"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		cache := project.NewPackageCache(checkout.PackageCacheDir())
		inst := project.PackageCacheInstance{
			Name:       pkgName,
			Version:    version,
			InstanceID: iid,
		}
		if err := os.MkdirAll(cache.InstanceDir(inst), 0755); err != nil {
			t.Fatal(err)
		}
		if err := project.NewCacheStamp(dir).Write(project.WorkspaceDestination{
			RelPath:   relPath,
			Instances: []project.PackageCacheInstance{inst},
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("direct build-only request fails without fetching", func(t *testing.T) {
		t.Parallel()
		ctx, checkout, fetchCalls, mockFetcher, _ := setupEnv(t)
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/third_party/build_only/tool"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
		}); err == nil || !strings.Contains(err.Error(), `materialize-in-source="false"`) {
			t.Fatalf("expected materialize-in-source=\"false\" error, got %v", err)
		}
		if got := fetchCalls.Load(); got != 0 {
			t.Errorf("expected 0 fetch calls, got %d", got)
		}
		if _, err := os.Stat(filepath.Join(checkout.Root, "prebuilt", "third_party", "build_only")); !os.IsNotExist(err) {
			t.Errorf("expected build_only not to be created in source tree, got %v", err)
		}
	})

	t.Run("umbrella materializes in-source and skips build-only", func(t *testing.T) {
		t.Parallel()
		ctx, checkout, _, mockFetcher, _ := setupEnv(t)
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/third_party"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
		}); err != nil {
			t.Fatalf("umbrella prebuilt/third_party failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(checkout.Root, "prebuilt", "third_party", "in_source", "in_source.txt")); err != nil {
			t.Errorf("expected in_source.txt to be materialized: %v", err)
		}
		if _, err := os.Stat(filepath.Join(checkout.Root, "prebuilt", "third_party", "build_only")); !os.IsNotExist(err) {
			t.Errorf("expected build_only to be skipped by umbrella in-source fetch, got %v", err)
		}
	})

	t.Run("umbrella containing only build-only packages fails", func(t *testing.T) {
		t.Parallel()
		ctx, _, fetchCalls, mockFetcher, _ := setupEnv(t)
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/only_build"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
		}); err == nil || !strings.Contains(err.Error(), `materialize-in-source="false"`) {
			t.Fatalf("expected materialize-in-source=\"false\" for build-only umbrella, got %v", err)
		}
		if got := fetchCalls.Load(); got != 0 {
			t.Errorf("expected 0 fetch calls, got %d", got)
		}
	})

	t.Run("direct mixed in-source and build-only request fails without fetching", func(t *testing.T) {
		t.Parallel()
		ctx, checkout, fetchCalls, mockFetcher, _ := setupEnv(t)
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/third_party/in_source", "prebuilt/third_party/build_only"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
		}); err == nil || !strings.Contains(err.Error(), `materialize-in-source="false"`) {
			t.Fatalf("expected materialize-in-source=\"false\" when build-only path is explicitly requested, got %v", err)
		}
		if got := fetchCalls.Load(); got != 0 {
			t.Errorf("expected 0 fetch calls on rejected mixed request, got %d", got)
		}
		if _, err := os.Stat(filepath.Join(checkout.Root, "prebuilt", "third_party", "in_source")); !os.IsNotExist(err) {
			t.Errorf("expected in_source not to be materialized on rejected mixed request, got %v", err)
		}
	})

	t.Run("mixed layered destination skips build-only layer and hints on missing build-only file", func(t *testing.T) {
		t.Parallel()
		ctx, checkout, fetchCalls, mockFetcher, _ := setupEnv(t)
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/layered/shared/in_source_layer.txt"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
		}); err != nil {
			t.Fatalf("mixed layered destination in-source file fetch failed: %v", err)
		}
		if got := fetchCalls.Load(); got != 1 {
			t.Errorf("expected only in-source layer to be fetched (1 call), got %d", got)
		}
		if _, err := os.Stat(filepath.Join(checkout.Root, "prebuilt", "layered", "shared", "in_source_layer.txt")); err != nil {
			t.Errorf("expected in_source_layer.txt to exist: %v", err)
		}
		if _, err := os.Stat(filepath.Join(checkout.Root, "prebuilt", "layered", "shared", "build_only_layer.txt")); !os.IsNotExist(err) {
			t.Errorf("expected build_only_layer.txt not to be materialized, got %v", err)
		}
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/layered/shared/build_only_layer.txt"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
		}); err == nil || !strings.Contains(err.Error(), `materialize-in-source="false"`) {
			t.Fatalf("expected missing build-only layer file to hint materialize-in-source=\"false\", got %v", err)
		}
	})

	t.Run("ACL-denied internal build-only reports cipd auth-login even with stale stamped files", func(t *testing.T) {
		t.Parallel()
		ctx, checkout, fetchCalls, mockFetcher, _ := setupEnv(t)
		writeStaleStampedDest(t, checkout, "prebuilt/internal/build_only", "denied/internal_build_only", "git_revision:4", buildOnlyIID, "tool")
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/internal/build_only"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
		}); err == nil || !strings.Contains(err.Error(), "cipd auth-login") {
			t.Fatalf("expected 'cipd auth-login' for ACL-denied internal build-only package, got %v", err)
		}
		if got := fetchCalls.Load(); got != 0 {
			t.Errorf("expected 0 fetch calls, got %d", got)
		}
	})

	t.Run("ACL-allowed internal build-only rejects even with stale stamped files", func(t *testing.T) {
		t.Parallel()
		ctx, checkout, fetchCalls, mockFetcher, aclCalls := setupEnv(t)
		writeStaleStampedDest(t, checkout, "prebuilt/internal/allowed_build_only", "allowed/internal_build_only", "git_revision:5", buildOnlyIID, "tool")
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/internal/allowed_build_only"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
		}); err == nil || !strings.Contains(err.Error(), `materialize-in-source="false"`) {
			t.Fatalf("expected materialize-in-source=\"false\" for ACL-allowed internal build-only package, got %v", err)
		}
		if got := fetchCalls.Load(); got != 0 {
			t.Errorf("expected 0 fetch calls, got %d", got)
		}
		if len(aclCalls()) == 0 {
			t.Errorf("expected FilterACL to run instead of hitting stale up-to-date fast path")
		}
	})

	t.Run("batched in-source and ACL-denied build-only with stale files reports cipd auth-login", func(t *testing.T) {
		t.Parallel()
		ctx, checkout, fetchCalls, mockFetcher, _ := setupEnv(t)
		writeStaleStampedDest(t, checkout, "prebuilt/internal/build_only", "denied/internal_build_only", "git_revision:4", buildOnlyIID, "tool")
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/third_party/in_source", "prebuilt/internal/build_only"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
		}); err == nil || !strings.Contains(err.Error(), "cipd auth-login") {
			t.Fatalf("expected 'cipd auth-login' for batched stale ACL-denied build-only request, got %v", err)
		}
		if got := fetchCalls.Load(); got != 0 {
			t.Errorf("expected 0 fetch calls, got %d", got)
		}
	})

	t.Run("in-source parent ignores stale stamped build-only child", func(t *testing.T) {
		t.Parallel()
		ctx, checkout, fetchCalls, mockFetcher, _ := setupEnv(t)
		writeStaleStampedDest(t, checkout, "prebuilt/nested/parent/build_only_child", "fuchsia/nested/build_only_child", "git_revision:7", buildOnlyChildID, "")
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/nested/parent/parent.txt"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
		}); err != nil {
			t.Fatalf("fetching in-source parent with stale build-only child failed: %v", err)
		}
		if got := fetchCalls.Load(); got != 1 {
			t.Errorf("expected only parent to be fetched (1 call), got %d calls", got)
		}
	})

	t.Run("ACL-denied build-only parent over stamped public child reports cipd auth-login", func(t *testing.T) {
		t.Parallel()
		ctx, checkout, fetchCalls, mockFetcher, _ := setupEnv(t)
		writeStaleStampedDest(t, checkout, "prebuilt/bo_parent/public_child", "fuchsia/public_child", "git_revision:11", publicChildIID, "pub_child.txt")
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/bo_parent"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
		}); err == nil || !strings.Contains(err.Error(), "cipd auth-login") {
			t.Fatalf("expected 'cipd auth-login' for ACL-denied build-only parent over stamped public child, got %v", err)
		}
		if got := fetchCalls.Load(); got != 0 {
			t.Errorf("expected 0 fetch calls, got %d", got)
		}
	})

	t.Run("public build-only parent over stamped internal child rejects without FilterACL RPC", func(t *testing.T) {
		t.Parallel()
		ctx, checkout, fetchCalls, mockFetcher, aclCalls := setupEnv(t)
		writeStaleStampedDest(t, checkout, "prebuilt/pub_bo_parent/internal_child", "denied/internal_child", "git_revision:13", internalChildIID, "int_child.txt")
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/pub_bo_parent"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
		}); err == nil || !strings.Contains(err.Error(), `materialize-in-source="false"`) {
			t.Fatalf("expected materialize-in-source=\"false\" for public build-only parent, got %v", err)
		}
		if got := fetchCalls.Load(); got != 0 {
			t.Errorf("expected 0 fetch calls, got %d", got)
		}
		if calls := aclCalls(); len(calls) != 0 {
			t.Errorf("expected 0 FilterACL calls for public build-only parent, got %v", calls)
		}
	})
}

func TestFetchPackageOutputDir(t *testing.T) {
	t.Parallel()

	fuchsiaPlat := cipd.FuchsiaPlatform(cipd.CurrentPlatform)
	platSubdir := fmt.Sprintf("%s-%s", fuchsiaPlat.OS, fuchsiaPlat.Arch)
	cipdPlatStr := cipd.CurrentPlatform.String()

	const (
		inSourceIID   = "1111111111111111111111111111111111111111111"
		buildOnlyIID  = "2222222222222222222222222222222222222222222"
		buildOnlyIID2 = "2222222222222222222222222222222222222222223"
		qemuIID       = "3333333333333333333333333333333333333333333"
		parentIID     = "4444444444444444444444444444444444444444444"
		childIID      = "5555555555555555555555555555555555555555555"
	)

	makeSnapshot := func(buildIID string) string {
		return fmt.Sprintf(`<manifest version="1.1">
  <packages>
    <package name="fuchsia/third_party/in_source" version="git_revision:1" path="prebuilt/third_party/in_source" platforms="%s">
      <instance name="fuchsia/third_party/in_source" id="%s"></instance>
    </package>
    <package name="fuchsia/third_party/build_only" version="git_revision:2" path="prebuilt/third_party/build_only" platforms="%s" materialize-in-source="false">
      <instance name="fuchsia/third_party/build_only" id="%s"></instance>
    </package>
    <package name="fuchsia/third_party/qemu/${platform}" version="git_revision:3" path="prebuilt/third_party/qemu/{{.OS}}-{{.Arch}}" platforms="%s" materialize-in-source="false">
      <instance name="fuchsia/third_party/qemu/%s" id="%s"></instance>
    </package>
    <package name="fuchsia/nested/parent" version="git_revision:4" path="prebuilt/nested/parent" platforms="%s" materialize-in-source="false">
      <instance name="fuchsia/nested/parent" id="%s"></instance>
    </package>
    <package name="fuchsia/nested/child" version="git_revision:5" path="prebuilt/nested/parent/child" platforms="%s" materialize-in-source="false">
      <instance name="fuchsia/nested/child" id="%s"></instance>
    </package>
  </packages>
</manifest>
`, cipdPlatStr, inSourceIID, cipdPlatStr, buildIID, cipdPlatStr, cipdPlatStr, qemuIID, cipdPlatStr, parentIID, cipdPlatStr, childIID)
	}

	var fetchCalls atomic.Int32
	mockFetcher := func(_ context.Context, inst project.PackageCacheInstance, destDir string, _ uint) error {
		fetchCalls.Add(1)
		switch inst.InstanceID {
		case inSourceIID:
			if err := os.MkdirAll(destDir, 0755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(destDir, "in_source.txt"), []byte("in-source"), 0644)
		case buildOnlyIID:
			binDir := filepath.Join(destDir, "bin")
			if err := os.MkdirAll(binDir, 0755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(binDir, "tool"), []byte("#!/bin/sh\necho tool-v1\n"), 0755)
		case buildOnlyIID2:
			binDir := filepath.Join(destDir, "bin")
			if err := os.MkdirAll(binDir, 0755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(binDir, "tool"), []byte("#!/bin/sh\necho tool-v2\n"), 0755)
		case qemuIID:
			binDir := filepath.Join(destDir, "bin")
			if err := os.MkdirAll(binDir, 0755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(binDir, "qemu-system-x86_64"), []byte("#!/bin/sh\necho qemu\n"), 0755)
		case parentIID:
			if err := os.MkdirAll(filepath.Join(destDir, "child"), 0755); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(destDir, "parent.txt"), []byte("parent"), 0644); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(destDir, "child", "placeholder.txt"), []byte("parent-placeholder"), 0644)
		case childIID:
			if err := os.MkdirAll(destDir, 0755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(destDir, "child.txt"), []byte("child"), 0644)
		default:
			return fmt.Errorf("unexpected instance %+v", inst)
		}
	}

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	updateHistoryDir := filepath.Join(checkout.Root, jiri.RootMetaDir, "update_history")
	if err := os.MkdirAll(updateHistoryDir, 0755); err != nil {
		t.Fatal(err)
	}
	snapshotPath := filepath.Join(updateHistoryDir, "latest")
	if err := os.WriteFile(snapshotPath, []byte(makeSnapshot(buildOnlyIID)), 0644); err != nil {
		t.Fatal(err)
	}

	// 1. Without OutputDir, fetching a materialize-in-source="false" package fails and suggests -output-dir.
	err := project.FetchPackagePaths(ctx, []string{"prebuilt/third_party/build_only/bin/tool"}, 5, project.PrebuiltProviderOptions{
		InstanceFetcher: mockFetcher,
	})
	if err == nil || !strings.Contains(err.Error(), `materialize-in-source="false"`) || !strings.Contains(err.Error(), "-output-dir") {
		t.Fatalf("expected materialize-in-source=\"false\" + -output-dir error without OutputDir, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(checkout.Root, "prebuilt", "third_party", "build_only")); !os.IsNotExist(statErr) {
		t.Fatalf("expected source tree prebuilt/third_party/build_only not to exist, got %v", statErr)
	}

	// 2. With OutputDir, extracting a file subpath mirrors checkout-relative paths under OutputDir
	// (<OutputDir>/<path>) without touching the source tree.
	outDir := filepath.Join(t.TempDir(), "bazel-out-root")
	fetchCalls.Store(0)
	err = project.FetchPackagePaths(ctx, []string{"prebuilt/third_party/build_only/bin/tool"}, 5, project.PrebuiltProviderOptions{
		InstanceFetcher: mockFetcher,
		OutputDir:       outDir,
	})
	if err != nil {
		t.Fatalf("FetchPackagePaths with OutputDir failed: %v", err)
	}
	if got := fetchCalls.Load(); got != 1 {
		t.Fatalf("expected 1 fetch call on cold miss, got %d", got)
	}
	toolPath := filepath.Join(outDir, "prebuilt", "third_party", "build_only", "bin", "tool")
	if got, readErr := os.ReadFile(toolPath); readErr != nil || string(got) != "#!/bin/sh\necho tool-v1\n" {
		t.Errorf("expected tool-v1 at %s, got %q (err=%v)", toolPath, string(got), readErr)
	}
	if _, statErr := os.Stat(filepath.Join(checkout.Root, "prebuilt", "third_party", "build_only")); !os.IsNotExist(statErr) {
		t.Errorf("expected source tree prebuilt/third_party/build_only to remain untouched, got %v", statErr)
	}

	// 3. Second call with same OutputDir hits warm stamp without re-fetching.
	err = project.FetchPackagePaths(ctx, []string{"prebuilt/third_party/build_only/bin/tool"}, 5, project.PrebuiltProviderOptions{
		InstanceFetcher: mockFetcher,
		OutputDir:       outDir,
	})
	if err != nil {
		t.Fatalf("warm FetchPackagePaths with OutputDir failed: %v", err)
	}
	if got := fetchCalls.Load(); got != 1 {
		t.Errorf("expected warm OutputDir hit not to invoke fetcher, got %d calls", got)
	}

	// 4. Stamped OutputDir re-materializes when a required file is missing or when
	// the package version rolls.
	if err := os.Remove(toolPath); err != nil {
		t.Fatal(err)
	}
	if err := project.FetchPackagePaths(ctx, []string{"prebuilt/third_party/build_only/bin/tool"}, 5, project.PrebuiltProviderOptions{
		InstanceFetcher: mockFetcher,
		OutputDir:       outDir,
	}); err != nil {
		t.Fatalf("missing-file recovery in stamped OutputDir failed: %v", err)
	}
	if got, readErr := os.ReadFile(toolPath); readErr != nil || string(got) != "#!/bin/sh\necho tool-v1\n" {
		t.Errorf("expected recovered tool-v1 at %s, got %q (err=%v)", toolPath, string(got), readErr)
	}
	if err := os.WriteFile(snapshotPath, []byte(makeSnapshot(buildOnlyIID2)), 0644); err != nil {
		t.Fatal(err)
	}
	if err := project.FetchPackagePaths(ctx, []string{"prebuilt/third_party/build_only/bin/tool"}, 5, project.PrebuiltProviderOptions{
		InstanceFetcher: mockFetcher,
		OutputDir:       outDir,
	}); err != nil {
		t.Fatalf("version-roll re-materialization in stamped OutputDir failed: %v", err)
	}
	if got, readErr := os.ReadFile(toolPath); readErr != nil || string(got) != "#!/bin/sh\necho tool-v2\n" {
		t.Errorf("expected rolled tool-v2 at %s, got %q (err=%v)", toolPath, string(got), readErr)
	}
	// Restore original snapshot for remaining subtests.
	if err := os.WriteFile(snapshotPath, []byte(makeSnapshot(buildOnlyIID)), 0644); err != nil {
		t.Fatal(err)
	}

	// 5. Umbrella and multi-path requests with OutputDir mirror every matched destination
	// at <OutputDir>/<dest.RelPath>.
	umbrellaOut := filepath.Join(t.TempDir(), "multi-mirror")
	err = project.FetchPackagePaths(ctx, []string{"prebuilt/third_party/qemu", "prebuilt/third_party/in_source/in_source.txt"}, 5, project.PrebuiltProviderOptions{
		InstanceFetcher: mockFetcher,
		OutputDir:       umbrellaOut,
	})
	if err != nil {
		t.Fatalf("multi-path umbrella FetchPackagePaths with OutputDir failed: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(umbrellaOut, "prebuilt", "third_party", "qemu", platSubdir, "bin", "qemu-system-x86_64")); statErr != nil {
		t.Errorf("expected qemu binary under mirrored OutputDir: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(umbrellaOut, "prebuilt", "third_party", "in_source", "in_source.txt")); statErr != nil {
		t.Errorf("expected in_source.txt under mirrored OutputDir: %v", statErr)
	}

	// 6. Nested parent + child destinations under OutputDir succeed in one umbrella call
	// (even when parent places files under child/) and preserve the stamped child when
	// re-materializing the parent.
	t.Run("nested parent and child destinations under OutputDir", func(t *testing.T) {
		nestedOut := filepath.Join(t.TempDir(), "nested-mirror")
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/nested"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
			OutputDir:       nestedOut,
		}); err != nil {
			t.Fatalf("nested umbrella FetchPackagePaths with OutputDir failed: %v", err)
		}
		parentFile := filepath.Join(nestedOut, "prebuilt", "nested", "parent", "parent.txt")
		childFile := filepath.Join(nestedOut, "prebuilt", "nested", "parent", "child", "child.txt")
		if _, err := os.Stat(parentFile); err != nil {
			t.Errorf("expected parent.txt: %v", err)
		}
		if _, err := os.Stat(childFile); err != nil {
			t.Errorf("expected child.txt: %v", err)
		}
		// Deleting parent.txt and re-fetching parent must restore parent.txt and preserve child.txt.
		if err := os.Remove(parentFile); err != nil {
			t.Fatal(err)
		}
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/nested/parent/parent.txt"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
			OutputDir:       nestedOut,
		}); err != nil {
			t.Fatalf("re-fetch parent in nested OutputDir failed: %v", err)
		}
		if _, err := os.Stat(parentFile); err != nil {
			t.Errorf("expected restored parent.txt: %v", err)
		}
		if _, err := os.Stat(childFile); err != nil {
			t.Errorf("expected preserved child.txt after parent re-fetch: %v", err)
		}

		// Interrupted Wave 0 parent leaving .jiri_cache_in_progress + child/placeholder.txt
		// (without .jiri_cache_hash on parent) must recover cleanly on retry rather than
		// failing pre-download validation on the Wave 1 child.
		retryNestedOut := filepath.Join(t.TempDir(), "nested-retry-mirror")
		retryParentDir := filepath.Join(retryNestedOut, "prebuilt", "nested", "parent")
		retryChildDir := filepath.Join(retryParentDir, "child")
		if err := os.MkdirAll(retryChildDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(retryParentDir, ".jiri_cache_in_progress"), nil, 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(retryChildDir, "placeholder.txt"), []byte("interrupted-parent"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := project.FetchPackagePaths(ctx, []string{"prebuilt/nested"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
			OutputDir:       retryNestedOut,
		}); err != nil {
			t.Fatalf("interrupted nested umbrella retry failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(retryParentDir, "parent.txt")); err != nil {
			t.Errorf("expected parent.txt after nested retry: %v", err)
		}
		if _, err := os.Stat(filepath.Join(retryChildDir, "child.txt")); err != nil {
			t.Errorf("expected child.txt after nested retry: %v", err)
		}
		if _, err := os.Stat(filepath.Join(retryChildDir, "placeholder.txt")); !os.IsNotExist(err) {
			t.Errorf("expected placeholder.txt to be cleaned on nested retry, got %v", err)
		}
		if _, err := os.Stat(filepath.Join(retryParentDir, ".jiri_cache_in_progress")); !os.IsNotExist(err) {
			t.Errorf("expected .jiri_cache_in_progress to be removed on nested retry, got %v", err)
		}
	})

	// 7. OutputDir works in an rbe-casfs checkout by materializing real physical files
	// via CIPDPrebuiltProvider, and subsequent rbe-casfs FetchPackages (including its
	// fast path) leaves absent caches uncreated, handles lock contention non-fatally,
	// prunes stale rolled instances + read-only .cipd/pkgs slots, retains instances
	// referenced by sibling worktrees, and resets when all cached instances are stale.
	t.Run("rbe-casfs checkout materializes physical files into OutputDir and prunes rolled cache", func(t *testing.T) {
		rbeCtx := xtest.NewContext(t)
		rbeCheckout := jiri.CheckoutFromContext(rbeCtx)
		rbeCheckout.PrebuiltProvider = "rbe-casfs"
		rbeCheckout.ABFSCacheDir = t.TempDir()
		rbeCheckout.RBEInstance = "projects/test-rbe/instances/default"
		rbeCheckout.RBEService = "127.0.0.1:1"
		uhDir := filepath.Join(rbeCheckout.Root, jiri.RootMetaDir, "update_history")
		if err := os.MkdirAll(uhDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(uhDir, "latest"), []byte(makeSnapshot(buildOnlyIID)), 0644); err != nil {
			t.Fatal(err)
		}

		falseVal := false
		rolledBuildOnly := project.Package{
			Name:                "fuchsia/third_party/build_only",
			Version:             "git_revision:2-new",
			Path:                "prebuilt/third_party/build_only",
			Platforms:           cipdPlatStr,
			MaterializeInSource: &falseVal,
			Instances:           []project.PackageInstance{{Name: "fuchsia/third_party/build_only", ID: buildOnlyIID2}},
		}
		activePkgs := project.Packages{
			rolledBuildOnly.Key(): rolledBuildOnly,
		}

		// A pure rbe-casfs checkout with no prior -output-dir cache data must not
		// create .jiri_root/packages or .cache.lock during FetchPackages.
		if err := project.FetchPackages(rbeCtx, activePkgs, 5); err != nil {
			t.Fatalf("FetchPackages on fresh rbe-casfs checkout failed: %v", err)
		}
		if _, err := os.Stat(rbeCheckout.PackageCacheDir()); !os.IsNotExist(err) {
			t.Errorf("expected fresh rbe-casfs checkout not to create %s, got err=%v", rbeCheckout.PackageCacheDir(), err)
		}

		rbeOut := filepath.Join(t.TempDir(), "rbe-output-mirror")
		if err := project.FetchPackagePaths(rbeCtx, []string{"prebuilt/third_party/build_only/bin/tool", "prebuilt/nested/parent/child/child.txt"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
			OutputDir:       rbeOut,
		}); err != nil {
			t.Fatalf("FetchPackagePaths with OutputDir on rbe-casfs checkout failed: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(rbeOut, "prebuilt", "third_party", "build_only", "bin", "tool"))
		if err != nil || string(got) != "#!/bin/sh\necho tool-v1\n" {
			t.Errorf("expected physical file contents in rbe-casfs OutputDir, got %q (err=%v)", string(got), err)
		}

		// Simulate a CIPD symlink-mode .cipd/pkgs slot with a 0555 subdirectory
		// for buildOnlyIID to ensure partial pruning cleans it without EACCES leaks.
		cipdSlotDir := filepath.Join(rbeCheckout.PackageCacheDir(), ".cipd", "pkgs", "0")
		cipdRODir := filepath.Join(cipdSlotDir, buildOnlyIID, "ro_sub")
		if err := os.MkdirAll(cipdRODir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cipdSlotDir, "description.json"), []byte(`{"package_name":"fuchsia/third_party/build_only"}`), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cipdRODir, "payload.txt"), []byte("payload"), 0444); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(cipdRODir, 0555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(cipdRODir, 0755) })

		// Register a sibling worktree that still references childIID (while the
		// active checkout's activePkgs only has rolledBuildOnly).
		wtKeepRoot := filepath.Join(rbeCheckout.WorktreesDir(), "wt_keep")
		if err := os.MkdirAll(filepath.Join(wtKeepRoot, jiri.RootMetaDir), 0755); err != nil {
			t.Fatal(err)
		}
		wtKeepManifest := fmt.Sprintf(`<manifest version="1.1">
  <packages>
    <package name="fuchsia/nested/child" version="git_revision:5" path="prebuilt/nested/parent/child" platforms="%s" materialize-in-source="false">
      <instance name="fuchsia/nested/child" id="%s"></instance>
    </package>
  </packages>
</manifest>
`, cipdPlatStr, childIID)
		if err := os.WriteFile(filepath.Join(wtKeepRoot, jiri.JiriManifestFile), []byte(wtKeepManifest), 0644); err != nil {
			t.Fatal(err)
		}

		// While .cache.lock is held by a concurrent fetch-package -output-dir,
		// FetchPackages must treat pruning lock contention as non-fatal.
		unlock, err := project.AcquireCacheLock(rbeCheckout.PackageCacheDir())
		if err != nil {
			t.Fatalf("AcquireCacheLock failed: %v", err)
		}
		if err := project.FetchPackages(rbeCtx, activePkgs, 5); err != nil {
			unlock()
			t.Fatalf("FetchPackages(rbe-casfs) with held cache lock should succeed, got: %v", err)
		}
		rbeCache := project.NewPackageCache(rbeCheckout.PackageCacheDir())
		if !rbeCache.InstanceExists(project.PackageCacheInstance{InstanceID: buildOnlyIID}) {
			unlock()
			t.Errorf("expected locked cache not to be modified during contention")
		}
		unlock()

		// FetchPackages hits the rbe-casfs fast path (all packages are build-only),
		// prunes rolled buildOnlyIID and its read-only .cipd/pkgs slot, and retains
		// childIID referenced by the sibling worktree.
		if err := project.FetchPackages(rbeCtx, activePkgs, 5); err != nil {
			t.Fatalf("FetchPackages(rbe-casfs) pruning failed: %v", err)
		}
		if rbeCache.InstanceExists(project.PackageCacheInstance{InstanceID: buildOnlyIID}) {
			t.Errorf("expected rolled instance %s to be pruned from rbe-casfs local cache", buildOnlyIID)
		}
		if _, err := os.Stat(cipdSlotDir); !os.IsNotExist(err) {
			t.Errorf("expected read-only .cipd/pkgs slot %s to be removed, got err=%v", cipdSlotDir, err)
		}
		if !rbeCache.InstanceExists(project.PackageCacheInstance{InstanceID: childIID}) {
			t.Errorf("expected sibling-worktree instance %s to be retained in rbe-casfs local cache", childIID)
		}

		// Once the sibling worktree no longer references childIID (len(keepIDs) == 0),
		// FetchPackages resets the local cache while keeping the format version file.
		if err := os.RemoveAll(wtKeepRoot); err != nil {
			t.Fatal(err)
		}
		if err := project.FetchPackages(rbeCtx, activePkgs, 5); err != nil {
			t.Fatalf("FetchPackages(rbe-casfs) full cache reset failed: %v", err)
		}
		if rbeCache.InstanceExists(project.PackageCacheInstance{InstanceID: childIID}) {
			t.Errorf("expected unreferenced instance %s to be pruned on full cache reset", childIID)
		}
		if _, err := os.Stat(filepath.Join(rbeCache.Root(), project.PackageCacheFormatVersionFileName)); err != nil {
			t.Errorf("expected format version file to remain after rbe-casfs cache reset, got %v", err)
		}
	})

	// 8. OutputDir validation rejects checkout root (even through symlinks), ancestors,
	// protected checkout directories (.jiri_root, .git, prebuilt), worktree parent
	// protected dirs, external package cache, dangling symlinks, whitespace-only values,
	// non-directory paths, symlink escapes on warm hits, and non-empty unstamped dirs
	// (failing before downloading on a cold cache).
	t.Run("validates OutputDir safety boundaries and fails before downloading on dirty dirs", func(t *testing.T) {
		coldCtx := xtest.NewContext(t)
		coldCheckout := jiri.CheckoutFromContext(coldCtx)
		extCacheDir := filepath.Join(t.TempDir(), "ext_pkg_cache")
		wtParentRoot := t.TempDir()
		coldCheckout.WorktreeParentRoot = wtParentRoot
		if err := coldCheckout.ApplyConfig(&jiri.Config{
			PackageCachePath: extCacheDir,
		}); err != nil {
			t.Fatal(err)
		}
		uhDir := filepath.Join(coldCheckout.Root, jiri.RootMetaDir, "update_history")
		if err := os.MkdirAll(uhDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(uhDir, "latest"), []byte(makeSnapshot(buildOnlyIID)), 0644); err != nil {
			t.Fatal(err)
		}

		symlinkParent := t.TempDir()
		symlinkWsRoot := filepath.Join(symlinkParent, "ws-link")
		if err := os.Symlink(coldCheckout.Root, symlinkWsRoot); err != nil {
			t.Fatal(err)
		}
		regFile := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(regFile, []byte("file"), 0644); err != nil {
			t.Fatal(err)
		}
		danglingLink := filepath.Join(t.TempDir(), "dangling-out")
		if err := os.Symlink(filepath.Join(t.TempDir(), "missing-target"), danglingLink); err != nil {
			t.Fatal(err)
		}

		badDirs := []string{
			"   ",
			coldCheckout.Root,
			symlinkWsRoot,
			filepath.Dir(coldCheckout.Root),
			filepath.Join(coldCheckout.Root, jiri.RootMetaDir),
			filepath.Join(coldCheckout.Root, jiri.RootMetaDir, "tmp_stage"),
			filepath.Join(symlinkWsRoot, jiri.RootMetaDir, "tmp_stage"),
			filepath.Join(coldCheckout.Root, ".git"),
			filepath.Join(coldCheckout.Root, "prebuilt"),
			filepath.Join(coldCheckout.Root, "prebuilt", "third_party", "build_only"),
			filepath.Join(symlinkWsRoot, "prebuilt", "third_party", "build_only"),
			extCacheDir,
			filepath.Join(extCacheDir, "sub"),
			filepath.Join(wtParentRoot, jiri.RootMetaDir),
			filepath.Join(wtParentRoot, ".git"),
			filepath.Join(wtParentRoot, "prebuilt"),
			regFile,
			danglingLink,
		}
		fetchCalls.Store(0)
		for _, bad := range badDirs {
			err := project.FetchPackagePaths(coldCtx, []string{"prebuilt/third_party/build_only/bin/tool"}, 5, project.PrebuiltProviderOptions{
				InstanceFetcher: mockFetcher,
				OutputDir:       bad,
			})
			if err == nil {
				t.Errorf("expected OutputDir %q to be rejected, got nil", bad)
			}
		}

		// Non-empty unstamped destination directory must fail BEFORE downloading on a cold cache.
		dirtyStage := t.TempDir()
		dirtyDest := filepath.Join(dirtyStage, "prebuilt", "third_party", "build_only")
		if err := os.MkdirAll(dirtyDest, 0755); err != nil {
			t.Fatal(err)
		}
		userFile := filepath.Join(dirtyDest, "precious.txt")
		if err := os.WriteFile(userFile, []byte("keep-me"), 0644); err != nil {
			t.Fatal(err)
		}
		err := project.FetchPackagePaths(coldCtx, []string{"prebuilt/third_party/build_only/bin/tool"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
			OutputDir:       dirtyStage,
		})
		if err == nil || !strings.Contains(err.Error(), "non-empty unstamped") {
			t.Fatalf("expected non-empty unstamped error, got %v", err)
		}
		if got := fetchCalls.Load(); got != 0 {
			t.Errorf("expected dirty destination rejection before CIPD download (0 fetch calls), got %d", got)
		}
		if got, readErr := os.ReadFile(userFile); readErr != nil || string(got) != "keep-me" {
			t.Errorf("expected user file %s to remain untouched, got %q (err=%v)", userFile, string(got), readErr)
		}

		// Pre-existing regular file at <outputDir>/<dest.RelPath> is rejected before download.
		fileDestStage := t.TempDir()
		fileDestPath := filepath.Join(fileDestStage, "prebuilt", "third_party", "build_only")
		if err := os.MkdirAll(filepath.Dir(fileDestPath), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fileDestPath, []byte("blocker"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := project.FetchPackagePaths(coldCtx, []string{"prebuilt/third_party/build_only/bin/tool"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
			OutputDir:       fileDestStage,
		}); err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("expected non-directory destination error, got %v", err)
		}
		if got := fetchCalls.Load(); got != 0 {
			t.Errorf("expected non-directory destination rejection before CIPD download, got %d calls", got)
		}

		// Intermediate symlink <outputDir>/prebuilt -> <wsRoot>/prebuilt is rejected even when
		// <wsRoot>/prebuilt already contains an up-to-date stamped destination.
		if err := project.FetchPackagePaths(coldCtx, []string{"prebuilt/third_party/in_source/in_source.txt"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
		}); err != nil {
			t.Fatalf("setup in-source fetch failed: %v", err)
		}
		escapeStage := t.TempDir()
		if err := os.Symlink(filepath.Join(coldCheckout.Root, "prebuilt"), filepath.Join(escapeStage, "prebuilt")); err != nil {
			t.Fatal(err)
		}
		if err := project.FetchPackagePaths(coldCtx, []string{"prebuilt/third_party/in_source/in_source.txt"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
			OutputDir:       escapeStage,
		}); err == nil {
			t.Errorf("expected symlink escape <outputDir>/prebuilt -> <wsRoot>/prebuilt to be rejected even on warm hit")
		}

		// Pre-created empty destination directory and checkout-internal out/ staging dir are allowed.
		outStage := filepath.Join(coldCheckout.Root, "out", "default", "cipd_stage")
		if err := os.MkdirAll(filepath.Join(outStage, "prebuilt", "third_party", "build_only"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := project.FetchPackagePaths(coldCtx, []string{"prebuilt/third_party/build_only/bin/tool"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
			OutputDir:       outStage,
		}); err != nil {
			t.Fatalf("expected checkout/out staging dir with empty dest to succeed, got %v", err)
		}

		// Default Jiri worktree rooted under <parent>/.jiri_root/worktrees/wt1 must
		// allow staging under <wt1>/out/... while still rejecting parent .jiri_root,
		// sibling worktrees, parent .git/prebuilt, and wt1's own protected dirs.
		defaultWtParent := t.TempDir()
		wt1Root := filepath.Join(defaultWtParent, jiri.DefaultWorktreesDir, "wt1")
		if err := os.MkdirAll(filepath.Join(wt1Root, jiri.RootMetaDir, "update_history"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt1Root, jiri.RootMetaDir, "update_history", "latest"), []byte(makeSnapshot(buildOnlyIID)), 0644); err != nil {
			t.Fatal(err)
		}
		wt1Checkout := &jiri.Checkout{
			Root:               wt1Root,
			Cwd:                wt1Root,
			WorktreeParentRoot: defaultWtParent,
			Jobs:               jiri.DefaultJobs,
			Attempts:           1,
		}
		wt1Ctx := jiri.WithCheckout(coldCtx, wt1Checkout)

		wt1OutStage := filepath.Join(wt1Root, "out", "default", "cipd_stage")
		if err := project.FetchPackagePaths(wt1Ctx, []string{"prebuilt/third_party/build_only/bin/tool"}, 5, project.PrebuiltProviderOptions{
			InstanceFetcher: mockFetcher,
			OutputDir:       wt1OutStage,
		}); err != nil {
			t.Fatalf("expected default worktree out/ staging dir %q to succeed, got %v", wt1OutStage, err)
		}
		if _, err := os.Stat(filepath.Join(wt1OutStage, "prebuilt", "third_party", "build_only", "bin", "tool")); err != nil {
			t.Errorf("expected tool in default worktree out/ stage: %v", err)
		}
		wt1BadDirs := []string{
			defaultWtParent,
			filepath.Join(defaultWtParent, jiri.RootMetaDir),
			filepath.Join(defaultWtParent, jiri.RootMetaDir, "packages"),
			filepath.Join(defaultWtParent, jiri.RootMetaDir, "tmp_stage"),
			filepath.Join(defaultWtParent, jiri.DefaultWorktreesDir, "wt2", "out"),
			filepath.Join(defaultWtParent, ".git"),
			filepath.Join(defaultWtParent, "prebuilt"),
			wt1Root,
			filepath.Join(wt1Root, jiri.RootMetaDir),
			filepath.Join(wt1Root, ".git"),
			filepath.Join(wt1Root, "prebuilt"),
		}
		for _, bad := range wt1BadDirs {
			if err := project.FetchPackagePaths(wt1Ctx, []string{"prebuilt/third_party/build_only/bin/tool"}, 5, project.PrebuiltProviderOptions{
				InstanceFetcher: mockFetcher,
				OutputDir:       bad,
			}); err == nil {
				t.Errorf("expected worktree OutputDir %q to be rejected, got nil", bad)
			}
		}
	})
}
