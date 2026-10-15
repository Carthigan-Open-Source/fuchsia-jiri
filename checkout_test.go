// Copyright 2015 The Vanadium Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package jiri

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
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

	customPkgCacheDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name             string
		configContent    string
		wantKeepGitHooks bool
		wantPkgCachePath string
	}{
		{
			name:          "empty config",
			configContent: `<config></config>`,
		},
		{
			name:          "legacy package_cache enabled true",
			configContent: `<config><package_cache><enabled>true</enabled></package_cache></config>`,
		},
		{
			name:          "legacy package_cache enabled false",
			configContent: `<config><package_cache><enabled>false</enabled></package_cache></config>`,
		},
		{
			name:             "legacy package_cache enabled with path and other fields",
			configContent:    fmt.Sprintf(`<config><keepGitHooks>true</keepGitHooks><package_cache><enabled>false</enabled><path>%s</path></package_cache></config>`, customPkgCacheDir),
			wantKeepGitHooks: true,
			wantPkgCachePath: customPkgCacheDir,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			configPath := filepath.Join(jiriRootDir, ConfigFile)
			if err := os.WriteFile(configPath, []byte(tc.configContent), 0644); err != nil {
				t.Fatal(err)
			}

			env := cmdline.EnvFromOS()
			env.Stdout = io.Discard
			env.Stderr = io.Discard

			flags := TopLevelFlags{Root: tmpDir, Jobs: DefaultJobs, Color: "never"}
			ctx, err := NewContext(cmdline.AddEnvToContext(t.Context(), env), flags)
			if err != nil {
				t.Fatalf("NewContext failed: %s", err)
			}
			checkout := CheckoutFromContext(ctx)
			if checkout.KeepGitHooks != tc.wantKeepGitHooks {
				t.Errorf("KeepGitHooks: got %t, want %t", checkout.KeepGitHooks, tc.wantKeepGitHooks)
			}

			cfg, err := ConfigFromFile(configPath)
			if err != nil {
				t.Fatalf("ConfigFromFile failed: %v", err)
			}
			if err := cfg.Write(configPath); err != nil {
				t.Fatalf("Config.Write failed: %v", err)
			}

			writtenBytes, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatalf("ReadFile failed: %v", err)
			}
			written := string(writtenBytes)
			if strings.Contains(written, "<enabled>") {
				t.Errorf("expected <enabled> to be purged from config XML, got:\n%s", written)
			}

			reloadedCfg, err := ConfigFromFile(configPath)
			if err != nil {
				t.Fatalf("ConfigFromFile after Write failed: %v", err)
			}
			if reloadedCfg.KeepGitHooks != tc.wantKeepGitHooks {
				t.Errorf("reloaded KeepGitHooks = %t, want %t", reloadedCfg.KeepGitHooks, tc.wantKeepGitHooks)
			}
			if reloadedCfg.PackageCachePath != tc.wantPkgCachePath {
				t.Errorf("reloaded PackageCachePath = %q, want %q", reloadedCfg.PackageCachePath, tc.wantPkgCachePath)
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
		if _, err := NewContext(cmdline.AddEnvToContext(t.Context(), env), flags); err != nil {
			t.Fatalf("NewContext failed: %s", err)
		}
	})
}

func TestPackageCacheDir(t *testing.T) {
	tmpDir := t.TempDir()

	tests := []struct {
		name       string
		parentRoot string
		wantDir    string
	}{
		{
			name:    "no parent root",
			wantDir: filepath.Join(tmpDir, RootMetaDir, "packages"),
		},
		{
			name:       "with parent root",
			parentRoot: "/fake/parent/root",
			wantDir:    filepath.Join("/fake/parent/root", RootMetaDir, "packages"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			checkout := &Checkout{
				Root:               tmpDir,
				WorktreeParentRoot: tc.parentRoot,
			}
			got := checkout.PackageCacheDir()
			if got != tc.wantDir {
				t.Errorf("PackageCacheDir() = %q, want %q", got, tc.wantDir)
			}
		})
	}
}

func TestWorktreesDir(t *testing.T) {
	t.Parallel()
	mainRoot := t.TempDir()
	writeConfig := func(t *testing.T, worktreesDir string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(mainRoot, RootMetaDir), 0755); err != nil {
			t.Fatal(err)
		}
		if err := (&Config{WorktreesDir: worktreesDir}).Write(filepath.Join(mainRoot, RootMetaDir, ConfigFile)); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name         string
		worktreesDir string
		want         string
	}{
		{
			name: "default",
			want: filepath.Join(mainRoot, RootMetaDir, "worktrees"),
		},
		{
			name:         "relative to the checkout root",
			worktreesDir: "../fuchsia-worktrees",
			want:         filepath.Join(filepath.Dir(mainRoot), "fuchsia-worktrees"),
		},
		{
			name:         "absolute",
			worktreesDir: "/somewhere/else/",
			want:         "/somewhere/else",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Subtests share mainRoot's config, so they can't run in parallel.
			writeConfig(t, tc.worktreesDir)
			main := &Checkout{Root: mainRoot, config: &Config{WorktreesDir: tc.worktreesDir}}
			if got := main.WorktreesDir(); got != tc.want {
				t.Errorf("main checkout WorktreesDir() = %q, want %q", got, tc.want)
			}
			// A worktree reports the main checkout's current setting, not the
			// copy in its own config.
			wt := &Checkout{
				Root:               t.TempDir(),
				config:             &Config{WorktreesDir: "stale"},
				WorktreeParentRoot: mainRoot,
			}
			if got := wt.WorktreesDir(); got != tc.want {
				t.Errorf("worktree WorktreesDir() = %q, want %q", got, tc.want)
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
			var checkout *Checkout
			if err == nil {
				checkout = CheckoutFromContext(ctx)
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
			if checkout.PartialFilter != tc.wantPartialFilter {
				t.Errorf("PartialFilter: got %q, want %q", checkout.PartialFilter, tc.wantPartialFilter)
			}
			if got := checkout.PartialCloneFilter("https://example.com/repo"); got != tc.wantCloneFilter {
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
	checkout := CheckoutFromContext(ctx)
	log.FromContext(ctx)
	color.FromContext(ctx)
	if checkout.Root != "" {
		t.Errorf("expected empty Root, got %q", checkout.Root)
	}
	if checkout.Cwd == "" {
		t.Errorf("expected non-empty Cwd")
	}
}
