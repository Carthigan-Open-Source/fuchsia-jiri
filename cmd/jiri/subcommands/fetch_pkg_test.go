// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/subcommands"
	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cipd"
	"go.fuchsia.dev/jiri/cmdline"
	"go.fuchsia.dev/jiri/project"
)

func TestFetchPackage(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	cmd := &fetchPkgCmd{
		cmdBase: cmdBase{
			topLevelFlags: jiri.TopLevelFlags{Root: rootDir},
		},
	}

	runExecuteWithVars := func(args []string, extraVars map[string]string) (subcommands.ExitStatus, string, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		vars := map[string]string{
			"PATH":               os.Getenv("PATH"),
			jiri.PreservePathEnv: "1",
		}
		maps.Copy(vars, extraVars)
		env := &cmdline.Env{
			Stdout: &stdout,
			Stderr: &stderr,
			Vars:   vars,
		}
		ctx := cmdline.AddEnvToContext(context.Background(), env)
		fs := flag.NewFlagSet("fetch-package", flag.ContinueOnError)
		cmd.SetFlags(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatalf("fs.Parse(%v) failed: %v", args, err)
		}
		status := cmd.Execute(ctx, fs)
		return status, stdout.String(), stderr.String()
	}

	runExecute := func(args []string) (subcommands.ExitStatus, string, string) {
		t.Helper()
		return runExecuteWithVars(args, nil)
	}

	t.Run("no args fails", func(t *testing.T) {
		status, _, stderr := runExecute(nil)
		if status == subcommands.ExitSuccess {
			t.Fatalf("expected non-zero exit status when no arguments are passed, got %v", status)
		}
		if stderr == "" {
			t.Errorf("expected error message on stderr when no arguments are passed")
		}
	})

	t.Run("empty arg fails", func(t *testing.T) {
		status, _, _ := runExecute([]string{""})
		if status == subcommands.ExitSuccess {
			t.Fatalf("expected non-zero exit status for empty path argument, got %v", status)
		}
	})

	t.Run("non-prebuilt path fails", func(t *testing.T) {
		invalid := [][]string{
			{"tools/devshell/jq.fx"},
			{"//tools/devshell/jq.fx"},
			{"prebuilt/../tools/devshell/jq.fx"},
			{"prebuilts/third_party/jq/linux-x64/bin/jq"},
			{filepath.Join(rootDir, "tools", "devshell", "jq.fx")},
			{"/tmp/outside/prebuilt/jq"},
		}
		for _, args := range invalid {
			status, _, _ := runExecute(args)
			if status == subcommands.ExitSuccess {
				t.Errorf("Execute(%v) succeeded, expected failure", args)
			}
		}
	})

	t.Run("missing prebuilt path without manifest or snapshot fails when on-demand packages enabled", func(t *testing.T) {
		status, _, stderr := runExecuteWithVars([]string{"prebuilt/third_party/jq/linux-x64/bin/jq"}, map[string]string{
			"JIRI_ON_DEMAND_PACKAGES": "1",
		})
		if status == subcommands.ExitSuccess {
			t.Fatalf("expected non-zero exit status when prebuilt path is missing and no manifest exists")
		}
		if stderr == "" {
			t.Errorf("expected error message on stderr when manifest is missing")
		}
	})

	t.Run("single and multiple valid prebuilt paths succeed on fast path when on-demand packages disabled", func(t *testing.T) {
		valid := [][]string{
			{"prebuilt/third_party/jq/linux-x64/bin/jq"},
			{"//prebuilt/third_party/jq/linux-x64/bin/jq"},
			{filepath.Join(rootDir, "prebuilt", "third_party", "jq", "linux-x64", "bin", "jq")},
			{
				"prebuilt/third_party/jq/linux-x64/bin/jq",
				"//prebuilt/third_party/shac/linux-x64/shac",
				filepath.Join(rootDir, "prebuilt", "third_party", "python3", "linux-x64", "bin", "python3"),
			},
		}
		for _, args := range valid {
			status, stdout, stderr := runExecute(args)
			if status != subcommands.ExitSuccess {
				t.Errorf("Execute(%v) returned status %v (stderr=%q), want ExitSuccess", args, status, stderr)
			}
			if stdout != "" || stderr != "" {
				t.Errorf("Execute(%v) produced unexpected output: stdout=%q stderr=%q", args, stdout, stderr)
			}
		}
	})

	t.Run("fails outside jiri checkout without -root even when on-demand packages disabled", func(t *testing.T) {
		outsideDir := t.TempDir()
		noRootCmd := &fetchPkgCmd{}
		var stdout, stderr bytes.Buffer
		env := &cmdline.Env{
			Stdout:     &stdout,
			Stderr:     &stderr,
			WorkingDir: outsideDir,
			Vars: map[string]string{
				"PATH":               os.Getenv("PATH"),
				jiri.PreservePathEnv: "1",
			},
		}
		ctx := cmdline.AddEnvToContext(context.Background(), env)
		fs := flag.NewFlagSet("fetch-package", flag.ContinueOnError)
		noRootCmd.SetFlags(fs)
		if err := fs.Parse([]string{"prebuilt/third_party/jq/linux-x64/bin/jq"}); err != nil {
			t.Fatalf("fs.Parse failed: %v", err)
		}
		if status := noRootCmd.Execute(ctx, fs); status == subcommands.ExitSuccess {
			t.Fatalf("expected non-zero exit status outside jiri checkout without -root, got ExitSuccess")
		}
		if !strings.Contains(stderr.String(), jiri.RootMetaDir) {
			t.Errorf("expected stderr to mention %q, got %q", jiri.RootMetaDir, stderr.String())
		}
	})
}

func TestFetchPackageMaterialization(t *testing.T) {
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

	setupCheckoutWithSnapshot := func(t *testing.T) string {
		t.Helper()
		root := t.TempDir()
		updateHistoryDir := filepath.Join(root, jiri.RootMetaDir, "update_history")
		if err := os.MkdirAll(updateHistoryDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(updateHistoryDir, "latest"), []byte(snapshotXML), 0644); err != nil {
			t.Fatal(err)
		}
		return root
	}

	var fetchCalls atomic.Int32
	mockFetcher := func(_ context.Context, inst project.PackageCacheInstance, destDir string, _ uint) error {
		fetchCalls.Add(1)
		switch inst.InstanceID {
		case edk2IID:
			sub := filepath.Join(destDir, "qemu-x64")
			if err := os.MkdirAll(sub, 0755); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(sub, "OVMF_CODE.fd"), []byte("ovmf-code"), 0644); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(sub, "OVMF_VARS.fd"), []byte("ovmf-vars"), 0644)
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

	runFetchPkgWithVars := func(t *testing.T, root, workingDir string, args []string, extraVars map[string]string) (subcommands.ExitStatus, string, string) {
		t.Helper()
		cmd := &fetchPkgCmd{
			cmdBase: cmdBase{
				topLevelFlags: jiri.TopLevelFlags{Root: root},
			},
			providerOpts: project.PrebuiltProviderOptions{
				InstanceFetcher: mockFetcher,
			},
		}
		vars := map[string]string{
			"PATH":                    os.Getenv("PATH"),
			jiri.PreservePathEnv:      "1",
			"JIRI_ON_DEMAND_PACKAGES": "1",
		}
		maps.Copy(vars, extraVars)
		var stdout, stderr bytes.Buffer
		env := &cmdline.Env{
			Stdout:     &stdout,
			Stderr:     &stderr,
			WorkingDir: workingDir,
			Vars:       vars,
		}
		ctx := cmdline.AddEnvToContext(context.Background(), env)
		fs := flag.NewFlagSet("fetch-package", flag.ContinueOnError)
		cmd.SetFlags(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatalf("fs.Parse(%v) failed: %v", args, err)
		}
		status := cmd.Execute(ctx, fs)
		return status, stdout.String(), stderr.String()
	}

	runFetchPkg := func(t *testing.T, root, workingDir string, args []string) (subcommands.ExitStatus, string, string) {
		t.Helper()
		return runFetchPkgWithVars(t, root, workingDir, args, nil)
	}

	t.Run("fetches file inside package from out/default cwd and fast-paths on second call", func(t *testing.T) {
		root := setupCheckoutWithSnapshot(t)
		outDir := filepath.Join(root, "out", "default")
		if err := os.MkdirAll(outDir, 0755); err != nil {
			t.Fatal(err)
		}

		fetchCalls.Store(0)
		reqFile := "prebuilt/third_party/edk2/qemu-x64/OVMF_CODE.fd"
		status, stdout, stderr := runFetchPkg(t, root, outDir, []string{reqFile})
		if status != subcommands.ExitSuccess {
			t.Fatalf("fetch-package(%s) failed: status=%v stderr=%s", reqFile, status, stderr)
		}
		if stdout != "" || stderr != "" {
			t.Errorf("unexpected output: stdout=%q stderr=%q", stdout, stderr)
		}
		if got := fetchCalls.Load(); got != 1 {
			t.Fatalf("expected 1 instance fetch call on cold miss, got %d", got)
		}

		gotBytes, err := os.ReadFile(filepath.Join(root, reqFile))
		if err != nil || string(gotBytes) != "ovmf-code" {
			t.Fatalf("ReadFile(%s) = %q, err=%v; want 'ovmf-code'", reqFile, string(gotBytes), err)
		}

		// Second call when file already exists must fast-path without invoking fetcher.
		status, _, stderr = runFetchPkg(t, root, outDir, []string{reqFile})
		if status != subcommands.ExitSuccess {
			t.Fatalf("second fetch-package(%s) failed: status=%v stderr=%s", reqFile, status, stderr)
		}
		if got := fetchCalls.Load(); got != 1 {
			t.Errorf("expected fetcher not to be called on warm hit, got %d calls", got)
		}

		// Deleting just the single file inside the package directory while keeping
		// .jiri_cache_hash must re-link the package from the local instance cache
		// without re-downloading from CIPD.
		if err := os.Remove(filepath.Join(root, reqFile)); err != nil {
			t.Fatal(err)
		}
		status, _, stderr = runFetchPkg(t, root, outDir, []string{reqFile})
		if status != subcommands.ExitSuccess {
			t.Fatalf("re-link fetch-package(%s) failed: status=%v stderr=%s", reqFile, status, stderr)
		}
		if got := fetchCalls.Load(); got != 1 {
			t.Errorf("expected re-link from local cache not to invoke remote fetcher, got %d calls", got)
		}
		if _, err := os.Stat(filepath.Join(root, reqFile)); err != nil {
			t.Errorf("expected %s to be restored on disk, got err=%v", reqFile, err)
		}
	})

	t.Run("fetches templated directory path and fails on nonexistent file inside package or unknown package", func(t *testing.T) {
		root := setupCheckoutWithSnapshot(t)
		qemuRel := filepath.Join("prebuilt", "third_party", "qemu", platSubdir)

		status, _, stderr := runFetchPkg(t, root, root, []string{"//" + filepath.ToSlash(qemuRel)})
		if status != subcommands.ExitSuccess {
			t.Fatalf("fetch-package(%s) failed: status=%v stderr=%s", qemuRel, status, stderr)
		}
		if _, err := os.Stat(filepath.Join(root, qemuRel, "bin", "qemu-system-x86_64")); err != nil {
			t.Errorf("expected qemu binary to exist after fetch-package, got err=%v", err)
		}

		// Nonexistent file inside a valid package destination must fail.
		status, _, stderr = runFetchPkg(t, root, root, []string{"prebuilt/third_party/edk2/qemu-x64/DOES_NOT_EXIST.fd"})
		if status == subcommands.ExitSuccess {
			t.Fatalf("expected failure when requesting nonexistent file inside package, got ExitSuccess")
		}
		if !strings.Contains(stderr, "does not exist after fetching") {
			t.Errorf("expected missing-file error message, got stderr=%q", stderr)
		}

		// Unknown package path not in manifest must fail.
		status, _, stderr = runFetchPkg(t, root, root, []string{"prebuilt/unknown/nonexistent/tool"})
		if status == subcommands.ExitSuccess {
			t.Fatalf("expected failure for unknown package path, got ExitSuccess")
		}
		if !strings.Contains(stderr, "no prebuilt package found in manifest") {
			t.Errorf("expected 'no prebuilt package found in manifest' in stderr, got %q", stderr)
		}
	})

	t.Run("concurrent fetch-package waits for cache lock instead of failing fast", func(t *testing.T) {
		root := setupCheckoutWithSnapshot(t)
		cacheDir := filepath.Join(root, jiri.RootMetaDir, "packages")
		unlock, err := project.AcquireCacheLock(cacheDir)
		if err != nil {
			t.Fatal(err)
		}

		released := make(chan struct{})
		go func() {
			time.Sleep(60 * time.Millisecond)
			unlock()
			close(released)
		}()

		reqFile := "prebuilt/third_party/edk2/qemu-x64/OVMF_CODE.fd"
		status, _, stderr := runFetchPkg(t, root, root, []string{reqFile})
		<-released
		if status != subcommands.ExitSuccess {
			t.Fatalf("concurrent fetch-package failed while waiting for lock: status=%v stderr=%s", status, stderr)
		}
		if _, err := os.Stat(filepath.Join(root, reqFile)); err != nil {
			t.Errorf("expected %s to exist after concurrent fetch-package, got %v", reqFile, err)
		}
	})

	t.Run("resolves symlinked root, symlinked cwd, empty root, and relative root", func(t *testing.T) {
		realRoot := setupCheckoutWithSnapshot(t)
		symlinkParent := t.TempDir()
		symlinkRoot := filepath.Join(symlinkParent, "fuchsia-link")
		if err := os.Symlink(realRoot, symlinkRoot); err != nil {
			t.Fatal(err)
		}
		outDirViaSymlink := filepath.Join(symlinkRoot, "out", "default")
		if err := os.MkdirAll(outDirViaSymlink, 0755); err != nil {
			t.Fatal(err)
		}

		// 1. Absolute path via symlinked root when -root is empty (found from WorkingDir).
		absViaSymlink := filepath.Join(symlinkRoot, "prebuilt", "third_party", "edk2", "qemu-x64", "OVMF_CODE.fd")
		status, _, stderr := runFetchPkg(t, "", outDirViaSymlink, []string{absViaSymlink})
		if status != subcommands.ExitSuccess {
			t.Fatalf("fetch-package via symlinked abs path failed: status=%v stderr=%s", status, stderr)
		}

		// 2. Relative path "../../prebuilt/..." from symlinked cwd with relative -root "../..".
		relFromOut := filepath.Join("..", "..", "prebuilt", "third_party", "edk2", "qemu-x64", "OVMF_VARS.fd")
		status, _, stderr = runFetchPkg(t, filepath.Join("..", ".."), outDirViaSymlink, []string{relFromOut})
		if status != subcommands.ExitSuccess {
			t.Fatalf("fetch-package via relative -root and symlinked cwd failed: status=%v stderr=%s", status, stderr)
		}

		// 3. Symlinked build directory inside checkout targeting external directory (<realRoot>/out/ext -> <externalDir>).
		externalOut := t.TempDir()
		symlinkOutInCheckout := filepath.Join(realRoot, "out", "ext")
		if err := os.Symlink(externalOut, symlinkOutInCheckout); err != nil {
			t.Fatal(err)
		}
		status, _, stderr = runFetchPkg(t, "", symlinkOutInCheckout, []string{"//prebuilt/third_party/edk2/qemu-x64/OVMF_CODE.fd"})
		if status != subcommands.ExitSuccess {
			t.Fatalf("fetch-package from symlinked build dir failed: status=%v stderr=%s", status, stderr)
		}
	})

	t.Run("strict flag gate returns early when JIRI_ON_DEMAND_PACKAGES is disabled and re-materializes when enabled", func(t *testing.T) {
		root := setupCheckoutWithSnapshot(t)
		reqFile := "prebuilt/third_party/edk2/qemu-x64/OVMF_CODE.fd"
		fullFile := filepath.Join(root, reqFile)

		fetchCalls.Store(0)
		// When JIRI_ON_DEMAND_PACKAGES is disabled, fetch-package must exit 0
		// without fetching even when the target does not exist on disk.
		status, _, stderr := runFetchPkgWithVars(t, root, root, []string{reqFile}, map[string]string{
			"JIRI_ON_DEMAND_PACKAGES": "0",
		})
		if status != subcommands.ExitSuccess {
			t.Fatalf("fetch-package with JIRI_ON_DEMAND_PACKAGES=0 failed: status=%v stderr=%s", status, stderr)
		}
		if got := fetchCalls.Load(); got != 0 {
			t.Fatalf("expected 0 fetch calls when JIRI_ON_DEMAND_PACKAGES=0, got %d", got)
		}
		if _, err := os.Stat(fullFile); !os.IsNotExist(err) {
			t.Fatalf("expected %s not to be materialized when JIRI_ON_DEMAND_PACKAGES=0, got err=%v", reqFile, err)
		}

		// With JIRI_ON_DEMAND_PACKAGES=1, a stale stamp is detected and re-materialized.
		pkgDir := filepath.Join(root, "prebuilt", "third_party", "edk2")
		if err := os.MkdirAll(filepath.Dir(fullFile), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullFile, []byte("stale-content"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pkgDir, project.CacheStampFileName), []byte("stale-stamp"), 0644); err != nil {
			t.Fatal(err)
		}

		status, _, stderr = runFetchPkgWithVars(t, root, root, []string{reqFile}, map[string]string{
			"JIRI_ON_DEMAND_PACKAGES": "1",
		})
		if status != subcommands.ExitSuccess {
			t.Fatalf("fetch-package with JIRI_ON_DEMAND_PACKAGES=1 failed: status=%v stderr=%s", status, stderr)
		}
		gotBytes, err := os.ReadFile(fullFile)
		if err != nil || string(gotBytes) != "ovmf-code" {
			t.Fatalf("ReadFile(%s) = %q, err=%v; want 'ovmf-code'", reqFile, string(gotBytes), err)
		}
	})

	t.Run("nested parent and child package destinations do not clobber each other", func(t *testing.T) {
		root := setupCheckoutWithSnapshot(t)
		parentFile := "prebuilt/third_party/parent/parent.txt"
		childFile := "prebuilt/third_party/parent/child/child.txt"

		// An unstamped directory at child's path must not cause fetching parent to also fetch child.
		if err := os.MkdirAll(filepath.Join(root, "prebuilt", "third_party", "parent", "child"), 0755); err != nil {
			t.Fatal(err)
		}

		fetchCalls.Store(0)
		// Materialize parent first.
		if status, _, stderr := runFetchPkg(t, root, root, []string{parentFile}); status != subcommands.ExitSuccess {
			t.Fatalf("fetch parent failed: status=%v stderr=%s", status, stderr)
		}
		if got := fetchCalls.Load(); got != 1 {
			t.Fatalf("expected 1 fetch call for parent, got %d", got)
		}

		// Requesting the unstamped child directory path when parent is already stamped must NOT
		// false-positive on the parent's .jiri_cache_hash stamp; it must fetch child (without
		// re-fetching parent) and keep parent.txt intact.
		childDir := "prebuilt/third_party/parent/child"
		if status, _, stderr := runFetchPkg(t, root, root, []string{childDir}); status != subcommands.ExitSuccess {
			t.Fatalf("fetch child directory failed: status=%v stderr=%s", status, stderr)
		}
		if got := fetchCalls.Load(); got != 2 {
			t.Fatalf("expected only child to be fetched (total 2 calls), got %d", got)
		}
		if _, err := os.Stat(filepath.Join(root, parentFile)); err != nil {
			t.Errorf("expected parent file %s to remain intact after child fetch: %v", parentFile, err)
		}
		if _, err := os.Stat(filepath.Join(root, childFile)); err != nil {
			t.Errorf("expected child file %s to exist: %v", childFile, err)
		}

		// Re-materializing parent when parent.txt is removed must preserve child/.
		if err := os.Remove(filepath.Join(root, parentFile)); err != nil {
			t.Fatal(err)
		}
		if status, _, stderr := runFetchPkg(t, root, root, []string{parentFile}); status != subcommands.ExitSuccess {
			t.Fatalf("re-fetch parent failed: status=%v stderr=%s", status, stderr)
		}
		if _, err := os.Stat(filepath.Join(root, parentFile)); err != nil {
			t.Errorf("expected parent file %s to be restored: %v", parentFile, err)
		}
		if _, err := os.Stat(filepath.Join(root, childFile)); err != nil {
			t.Errorf("expected child file %s to be preserved when parent is re-materialized: %v", childFile, err)
		}
	})

	t.Run("respects optional package attributes on snapshot path", func(t *testing.T) {
		root := setupCheckoutWithSnapshot(t)
		optFile := "prebuilt/third_party/opt_pkg/qemu-x64/OVMF_CODE.fd"

		// Without enabling the "opt" attribute, opt_pkg is filtered out.
		status, _, stderr := runFetchPkg(t, root, root, []string{optFile})
		if status == subcommands.ExitSuccess {
			t.Fatalf("expected failure when requesting unselected optional package, got ExitSuccess")
		}
		if !strings.Contains(stderr, "no prebuilt package found in manifest") {
			t.Errorf("expected 'no prebuilt package found in manifest' for unselected optional package, got %q", stderr)
		}

		// Enabling the "opt" attribute in .jiri_root/config allows opt_pkg to be fetched.
		cfg := &jiri.Config{
			FetchingAttrs: "opt",
		}
		if err := cfg.Write(filepath.Join(root, jiri.RootMetaDir, jiri.ConfigFile)); err != nil {
			t.Fatal(err)
		}
		status, _, stderr = runFetchPkg(t, root, root, []string{optFile})
		if status != subcommands.ExitSuccess {
			t.Fatalf("expected optional package fetch to succeed when attribute is enabled: status=%v stderr=%s", status, stderr)
		}
	})

	t.Run("falls back to WorktreeParentRoot update_history/latest", func(t *testing.T) {
		parentRoot := setupCheckoutWithSnapshot(t)
		worktreeRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(worktreeRoot, jiri.RootMetaDir), 0755); err != nil {
			t.Fatal(err)
		}
		cfg := &jiri.Config{
			WorktreeParentRoot: parentRoot,
		}
		if err := cfg.Write(filepath.Join(worktreeRoot, jiri.RootMetaDir, jiri.ConfigFile)); err != nil {
			t.Fatal(err)
		}

		reqFile := "prebuilt/third_party/edk2/qemu-x64/OVMF_CODE.fd"
		status, _, stderr := runFetchPkg(t, worktreeRoot, worktreeRoot, []string{reqFile})
		if status != subcommands.ExitSuccess {
			t.Fatalf("worktree fetch-package failed: status=%v stderr=%s", status, stderr)
		}
		if _, err := os.Stat(filepath.Join(worktreeRoot, reqFile)); err != nil {
			t.Errorf("expected %s to exist in worktree root, got %v", reqFile, err)
		}
	})

	t.Run("fetches descendant packages under umbrella directory and falls back to .jiri_manifest", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, jiri.RootMetaDir), 0755); err != nil {
			t.Fatal(err)
		}
		cfg := &jiri.Config{
			LockfileEnabled: "false",
		}
		if err := cfg.Write(filepath.Join(root, jiri.RootMetaDir, jiri.ConfigFile)); err != nil {
			t.Fatal(err)
		}
		manifestXML := fmt.Sprintf(`<manifest>
  <packages>
    <package name="fuchsia/third_party/qemu/${platform}" version="%s" path="prebuilt/third_party/qemu/{{.OS}}-{{.Arch}}" platforms="%s"/>
  </packages>
</manifest>
`, qemuIID, cipdPlatStr)
		if err := os.WriteFile(filepath.Join(root, jiri.JiriManifestFile), []byte(manifestXML), 0644); err != nil {
			t.Fatal(err)
		}

		// Requesting the umbrella directory "prebuilt/third_party/qemu" must match and materialize
		// the descendant platform package "prebuilt/third_party/qemu/<platSubdir>" via .jiri_manifest.
		status, _, stderr := runFetchPkg(t, root, root, []string{"prebuilt/third_party/qemu"})
		if status != subcommands.ExitSuccess {
			t.Fatalf("umbrella fetch-package via .jiri_manifest failed: status=%v stderr=%s", status, stderr)
		}
		qemuBin := filepath.Join(root, "prebuilt", "third_party", "qemu", platSubdir, "bin", "qemu-system-x86_64")
		if _, err := os.Stat(qemuBin); err != nil {
			t.Errorf("expected %s to exist after umbrella fetch-package, got %v", qemuBin, err)
		}
	})

	t.Run("supports -output-dir as checkout-mirror root and enforces materialize-in-source=false", func(t *testing.T) {
		root := t.TempDir()
		updateHistoryDir := filepath.Join(root, jiri.RootMetaDir, "update_history")
		if err := os.MkdirAll(updateHistoryDir, 0755); err != nil {
			t.Fatal(err)
		}
		buildOnlySnapshot := fmt.Sprintf(`<manifest version="1.1">
  <packages>
    <package name="fuchsia/third_party/edk2" version="git_revision:edk2" path="prebuilt/third_party/edk2" platforms="%s" materialize-in-source="false">
      <instance name="fuchsia/third_party/edk2" id="%s"></instance>
    </package>
    <package name="fuchsia/third_party/qemu/${platform}" version="git_revision:qemu" path="prebuilt/third_party/qemu/{{.OS}}-{{.Arch}}" platforms="%s" materialize-in-source="false">
      <instance name="fuchsia/third_party/qemu/%s" id="%s"></instance>
    </package>
  </packages>
</manifest>
`, cipdPlatStr, edk2IID, cipdPlatStr, cipdPlatStr, qemuIID)
		if err := os.WriteFile(filepath.Join(updateHistoryDir, "latest"), []byte(buildOnlySnapshot), 0644); err != nil {
			t.Fatal(err)
		}

		reqPkg := "prebuilt/third_party/edk2"
		// 1. Calling fetch-package without -output-dir on a materialize-in-source="false" package fails.
		status, _, stderr := runFetchPkg(t, root, root, []string{reqPkg})
		if status == subcommands.ExitSuccess {
			t.Fatalf("expected failure when fetching materialize-in-source=false package without -output-dir")
		}
		if !strings.Contains(stderr, `materialize-in-source="false"`) {
			t.Errorf("expected materialize-in-source=\"false\" error on stderr, got %q", stderr)
		}

		// 2. Explicitly passing an empty or whitespace-only -output-dir fails even when
		// JIRI_ON_DEMAND_PACKAGES is disabled.
		for _, badOut := range []string{"", "   "} {
			status, _, stderr = runFetchPkgWithVars(t, root, root, []string{"-output-dir", badOut, reqPkg}, map[string]string{
				"JIRI_ON_DEMAND_PACKAGES": "0",
			})
			if status == subcommands.ExitSuccess {
				t.Fatalf("expected failure for explicit -output-dir=%q, got ExitSuccess", badOut)
			}
			if !strings.Contains(stderr, "invalid output directory") {
				t.Errorf("expected invalid output directory error for -output-dir=%q, got %q", badOut, stderr)
			}
		}

		// 3. Calling fetch-package with -output-dir works even when JIRI_ON_DEMAND_PACKAGES is disabled/unset,
		// and mirrors checkout-relative paths under outDir (<outDir>/<path>) without touching root/prebuilt.
		for _, envVal := range []string{"", "0"} {
			outDir := filepath.Join(t.TempDir(), "stage-mirror")
			status, _, stderr = runFetchPkgWithVars(t, root, root, []string{"-output-dir", outDir, reqPkg}, map[string]string{
				"JIRI_ON_DEMAND_PACKAGES": envVal,
			})
			if status != subcommands.ExitSuccess {
				t.Fatalf("fetch-package -output-dir with JIRI_ON_DEMAND_PACKAGES=%q failed: status=%v stderr=%s", envVal, status, stderr)
			}
			expectedFile := filepath.Join(outDir, "prebuilt", "third_party", "edk2", "qemu-x64", "OVMF_CODE.fd")
			if _, err := os.Stat(expectedFile); err != nil {
				t.Errorf("expected %s inside -output-dir: %v", expectedFile, err)
			}
			if _, err := os.Stat(filepath.Join(root, reqPkg)); !os.IsNotExist(err) {
				t.Errorf("expected source tree %s not to exist when -output-dir is used, got %v", reqPkg, err)
			}
		}

		// 4. Relative -output-dir resolves against workingDir (e.g. out/default).
		buildDir := filepath.Join(root, "out", "default")
		if err := os.MkdirAll(buildDir, 0755); err != nil {
			t.Fatal(err)
		}
		status, _, stderr = runFetchPkgWithVars(t, root, buildDir, []string{"-output-dir", "./rel-stage", reqPkg}, map[string]string{
			"JIRI_ON_DEMAND_PACKAGES": "",
		})
		if status != subcommands.ExitSuccess {
			t.Fatalf("relative -output-dir fetch-package failed: status=%v stderr=%s", status, stderr)
		}
		if _, err := os.Stat(filepath.Join(buildDir, "rel-stage", "prebuilt", "third_party", "edk2", "qemu-x64", "OVMF_CODE.fd")); err != nil {
			t.Errorf("expected file under relative -output-dir: %v", err)
		}

		// 5. Calling fetch-package with -output-dir and multiple prebuilt paths materializes each at <outDir>/<path>.
		multiOutDir := filepath.Join(t.TempDir(), "multi-stage")
		edk2File := "prebuilt/third_party/edk2/qemu-x64/OVMF_CODE.fd"
		qemuFile := filepath.Join("prebuilt", "third_party", "qemu", platSubdir, "bin", "qemu-system-x86_64")
		status, _, stderr = runFetchPkgWithVars(t, root, root, []string{"-output-dir", multiOutDir, edk2File, qemuFile}, map[string]string{
			"JIRI_ON_DEMAND_PACKAGES": "",
		})
		if status != subcommands.ExitSuccess {
			t.Fatalf("multi-path fetch-package -output-dir failed: status=%v stderr=%s", status, stderr)
		}
		for _, rel := range []string{edk2File, qemuFile} {
			if _, err := os.Stat(filepath.Join(multiOutDir, rel)); err != nil {
				t.Errorf("expected %s inside multi-path -output-dir: %v", rel, err)
			}
		}
		if _, err := os.Stat(filepath.Join(root, "prebuilt")); !os.IsNotExist(err) {
			t.Errorf("expected source tree prebuilt/ not to exist when -output-dir is used, got %v", err)
		}
	})
}
