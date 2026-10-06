// Copyright 2015 The Vanadium Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package jiri

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.fuchsia.dev/jiri/cmdline"
	"go.fuchsia.dev/jiri/color"
	"go.fuchsia.dev/jiri/log"
)

// TestFindRootEnvSymlink checks that FindRoot interprets the value of the
// -root flag as a path, evaluates any symlinks the path might contain, and
// returns the result.
func TestFindRootEnvSymlink(t *testing.T) {
	t.Parallel()
	// Create a temporary directory.
	tmpDir := t.TempDir()

	// Make sure tmpDir is not a symlink itself.
	tmpDir, err := filepath.EvalSymlinks(tmpDir)
	if err != nil {
		t.Fatalf("EvalSymlinks(%v) failed: %v", tmpDir, err)
	}

	// Create a directory and a symlink to it.
	root, perm := filepath.Join(tmpDir, "root"), os.FileMode(0700)
	symRoot := filepath.Join(tmpDir, "sym_root")
	if err := os.MkdirAll(root, perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, symRoot); err != nil {
		t.Fatal(err)
	}

	// Set the -root flag to the symlink created above and check that
	// FindRoot() evaluates the symlink.
	flags := TopLevelFlags{Root: symRoot}
	got, err := FindRoot(flags, nil)
	if err != nil {
		t.Fatal(err)
	}

	want := root
	if got != want {
		t.Fatalf("unexpected output: got %v, want %v", got, want)
	}
}

func TestConfig(t *testing.T) {
	// Create a temporary directory.
	tmpDir := t.TempDir()

	// Create .jiri_root directory.
	jiriRootDir := filepath.Join(tmpDir, RootMetaDir)
	if err := os.Mkdir(jiriRootDir, 0755); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		configContent string
		wantEnabled   bool
		expectErr     bool
	}{
		{
			configContent: `<config></config>`,
			wantEnabled:   true,
		},
		{
			configContent: `<config><cache path="/foo"/></config>`,
			wantEnabled:   true,
		},
		{
			configContent: `<config><package_cache><enabled>true</enabled></package_cache></config>`,
			wantEnabled:   true,
		},
		{
			configContent: `<config><package_cache><enabled>false</enabled></package_cache></config>`,
			wantEnabled:   false,
		},
		{
			configContent: `<config><package_cache><enabled>invalid</enabled></package_cache></config>`,
			expectErr:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.configContent, func(t *testing.T) {
			configPath := filepath.Join(jiriRootDir, ConfigFile)
			if err := os.WriteFile(configPath, []byte(tc.configContent), 0644); err != nil {
				t.Fatal(err)
			}

			env := cmdline.EnvFromOS()
			env.Stdout = io.Discard
			env.Stderr = io.Discard

			flags := TopLevelFlags{Root: tmpDir, Jobs: DefaultJobs, Color: "never"}
			ctx, err := NewContext(cmdline.AddEnvToContext(t.Context(), env), flags)
			var x *X
			if err == nil {
				x = FromContext(ctx)
			}
			if tc.expectErr {
				if err == nil {
					t.Error("expected error, got nil")
				}
			} else {
				if err != nil {
					t.Fatalf("NewContext failed: %s", err)
				}
				if x.PackageCacheEnabled != tc.wantEnabled {
					t.Errorf("PackageCacheEnabled: got %t, want %t", x.PackageCacheEnabled, tc.wantEnabled)
				}
			}
		})
	}

	t.Run("missing_config_file", func(t *testing.T) {
		missingConfigDir := t.TempDir()
		if err := os.Mkdir(filepath.Join(missingConfigDir, RootMetaDir), 0755); err != nil {
			t.Fatal(err)
		}
		env := cmdline.EnvFromOS()
		env.Stdout = io.Discard
		env.Stderr = io.Discard
		flags := TopLevelFlags{Root: missingConfigDir, Jobs: DefaultJobs, Color: "never"}
		ctx, err := NewContext(cmdline.AddEnvToContext(t.Context(), env), flags)
		if err != nil {
			t.Fatalf("NewContext failed: %s", err)
		}
		if !FromContext(ctx).PackageCacheEnabled {
			t.Errorf("PackageCacheEnabled for missing config: got false, want true")
		}
	})
}

func TestPackageCacheDir(t *testing.T) {
	tmpDir := t.TempDir()

	tests := []struct {
		name       string
		enabled    bool
		parentRoot string
		wantDir    string
	}{
		{
			name:    "disabled",
			enabled: false,
			wantDir: filepath.Join(tmpDir, RootMetaDir, "packages"),
		},
		{
			name:    "enabled no parent root",
			enabled: true,
			wantDir: filepath.Join(tmpDir, RootMetaDir, "packages"),
		},
		{
			name:       "enabled with parent root",
			enabled:    true,
			parentRoot: "/fake/parent/root",
			wantDir:    filepath.Join("/fake/parent/root", RootMetaDir, "packages"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			x := &X{
				Root:                tmpDir,
				PackageCacheEnabled: tc.enabled,
				WorktreeParentRoot:  tc.parentRoot,
			}
			got := x.PackageCacheDir()
			if got != tc.wantDir {
				t.Errorf("PackageCacheDir() = %q, want %q", got, tc.wantDir)
			}
		})
	}
}

func TestConfigPartialFilter(t *testing.T) {
	tests := []struct {
		name              string
		configContent     string
		wantPartialFilter string
		wantCloneFilter   string
		expectErr         bool
	}{
		{
			name:              "empty config",
			configContent:     `<config></config>`,
			wantPartialFilter: "",
			wantCloneFilter:   "",
		},
		{
			name:              "partial",
			configContent:     `<config><partial>true</partial></config>`,
			wantPartialFilter: "blob:none",
			wantCloneFilter:   "blob:none",
		},
		{
			name:              "partial with partialFilter blob:none",
			configContent:     `<config><partial>true</partial><partialFilter>blob:none</partialFilter></config>`,
			wantPartialFilter: "blob:none",
			wantCloneFilter:   "blob:none",
		},
		{
			name:          "partial with partialFilter tree:0",
			configContent: `<config><partial>true</partial><partialFilter>tree:0</partialFilter></config>`,
			expectErr:     true,
		},
		{
			name:              "partialFilter blob:none",
			configContent:     `<config><partialFilter>blob:none</partialFilter></config>`,
			wantPartialFilter: "blob:none",
			wantCloneFilter:   "blob:none",
		},
		{
			name:              "partialFilter tree:0",
			configContent:     `<config><partialFilter>tree:0</partialFilter></config>`,
			wantPartialFilter: "tree:0",
			wantCloneFilter:   "tree:0",
		},
		{
			name:              "partialFilter with matching partialSkip",
			configContent:     `<config><partialFilter>blob:none</partialFilter><partialSkip>https://example.com/repo</partialSkip></config>`,
			wantPartialFilter: "blob:none",
			wantCloneFilter:   "",
		},
		{
			name:              "partialFilter with non-matching partialSkip",
			configContent:     `<config><partialFilter>blob:none</partialFilter><partialSkip>https://example.com/other</partialSkip></config>`,
			wantPartialFilter: "blob:none",
			wantCloneFilter:   "blob:none",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			jiriRootDir := filepath.Join(tmpDir, RootMetaDir)
			if err := os.Mkdir(jiriRootDir, 0755); err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(jiriRootDir, ConfigFile)
			if err := os.WriteFile(configPath, []byte(tc.configContent), 0644); err != nil {
				t.Fatal(err)
			}

			env := cmdline.EnvFromOS()
			env.Stdout = io.Discard
			env.Stderr = io.Discard

			flags := TopLevelFlags{Root: tmpDir, Jobs: DefaultJobs, Color: "never"}
			ctx, err := NewContext(cmdline.AddEnvToContext(t.Context(), env), flags)
			var x *X
			if err == nil {
				x = FromContext(ctx)
			}
			if tc.expectErr {
				if err == nil {
					t.Error("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("NewContext failed: %s", err)
			}
			if x.PartialFilter != tc.wantPartialFilter {
				t.Errorf("PartialFilter: got %q, want %q", x.PartialFilter, tc.wantPartialFilter)
			}
			if got := x.PartialCloneFilter("https://example.com/repo"); got != tc.wantCloneFilter {
				t.Errorf("PartialCloneFilter: got %q, want %q", got, tc.wantCloneFilter)
			}
		})
	}
}

func TestNewContextWithoutRoot(t *testing.T) {
	t.Parallel()
	env := cmdline.EnvFromOS()
	env.Stdout = io.Discard
	env.Stderr = io.Discard
	ctx := cmdline.AddEnvToContext(t.Context(), env)

	flags := TopLevelFlags{Jobs: DefaultJobs, Color: "never"}
	ctx, err := NewContextWithoutRoot(ctx, flags)
	if err != nil {
		t.Fatalf("NewContextWithoutRoot failed: %s", err)
	}
	x := FromContext(ctx)
	log.FromContext(ctx)
	color.FromContext(ctx)
	if x.Root != "" {
		t.Errorf("expected empty Root, got %q", x.Root)
	}
	if x.Cwd == "" {
		t.Errorf("expected non-empty Cwd")
	}
}

func TestCopiesShareRunState(t *testing.T) {
	x := &X{Root: "/root", OffloadPackfiles: true}
	var ran []string
	x.AddCleanupFunc(func() { ran = append(ran, "original") })

	clone := x.Clone(ContextOpts{})
	if !clone.OffloadPackfiles {
		t.Errorf("Clone() dropped OffloadPackfiles")
	}
	clone.IncrementFailures()
	clone.AddCleanupFunc(func() { ran = append(ran, "clone") })

	copied := *x
	copied.Root = "/other"
	copied.IncrementFailures()
	copied.AddCleanupFunc(func() { ran = append(ran, "copy") })

	if got := x.Failures(); got != 2 {
		t.Errorf("Failures() = %d, want 2", got)
	}
	x.RunCleanup()
	want := []string{"copy", "clone", "original"}
	if !slices.Equal(ran, want) {
		t.Errorf("cleanups ran in order %q, want %q", ran, want)
	}
}

func TestCleanupCanAddCleanup(t *testing.T) {
	x := &X{}
	var ran []string
	x.AddCleanupFunc(func() { ran = append(ran, "first") })
	x.AddCleanupFunc(func() {
		ran = append(ran, "outer")
		x.AddCleanupFunc(func() { ran = append(ran, "inner") })
	})
	x.RunCleanup()
	want := []string{"outer", "inner", "first"}
	if !slices.Equal(ran, want) {
		t.Errorf("cleanups ran in order %q, want %q", ran, want)
	}
}

func TestStdioDefaultsToOS(t *testing.T) {
	x := &X{}
	if x.Stdin() != os.Stdin {
		t.Errorf("Stdin() = %v, want os.Stdin", x.Stdin())
	}
	if x.Stdout() != os.Stdout {
		t.Errorf("Stdout() = %v, want os.Stdout", x.Stdout())
	}
	if x.Stderr() != os.Stderr {
		t.Errorf("Stderr() = %v, want os.Stderr", x.Stderr())
	}
}

func TestCloneOverridesWithoutMutatingOriginal(t *testing.T) {
	var origOut, cloneOut strings.Builder
	orig := (&X{}).Clone(ContextOpts{
		Env:    map[string]string{"FOO": "orig"},
		Stdout: &origOut,
	})
	clone := orig.Clone(ContextOpts{
		Env:    map[string]string{"FOO": "clone"},
		Stdout: &cloneOut,
	})

	if got := orig.Env()["FOO"]; got != "orig" {
		t.Errorf("original Env()[FOO] = %q, want %q", got, "orig")
	}
	if got := clone.Env()["FOO"]; got != "clone" {
		t.Errorf("clone Env()[FOO] = %q, want %q", got, "clone")
	}
	if orig.Stdout() != &origOut {
		t.Errorf("original Stdout() was changed by Clone")
	}
	if clone.Stdout() != &cloneOut {
		t.Errorf("clone Stdout() = %v, want the override", clone.Stdout())
	}
	// Unset options should be inherited from the original.
	if clone.Stdin() != orig.Stdin() {
		t.Errorf("clone Stdin() = %v, want the original's %v", clone.Stdin(), orig.Stdin())
	}
}
