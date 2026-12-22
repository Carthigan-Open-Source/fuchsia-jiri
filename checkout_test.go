// Copyright 2015 The Vanadium Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package jiri

import (
	"fmt"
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

func TestApplyConfig(t *testing.T) {
	t.Parallel()

	cacheDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	testCases := []struct {
		name                  string
		cfg                   *Config
		wantErr               bool
		wantKeepGitHooks      bool
		wantRewriteSsoToHttps bool
		wantLockfileEnabled   bool
		wantCipdParanoidMode  bool
		wantCipdMaxThreads    int
		wantLockfileName      string
		wantPrebuiltJSON      string
		wantFetchingAttrs     string
		wantShared            bool
		wantPartialFilter     string
		wantPartialSkip       []string
		wantOffloadPackfiles  bool
		wantDissociate        bool
		wantExcludeDirs       []string
		wantABFSCacheDir      string
		wantPrebuiltTreeIndex string
		wantCache             string
	}{
		{
			name:                 "empty config applies defaults and preserves worktree identity",
			cfg:                  &Config{},
			wantLockfileEnabled:  true,
			wantCipdParanoidMode: true,
			wantLockfileName:     "jiri.lock",
			wantPrebuiltJSON:     "prebuilt.json",
			wantExcludeDirs:      []string{"out", "prebuilt"},
		},
		{
			name: "custom settings clone slices without pointer aliasing",
			cfg: &Config{
				CachePath:               cacheDir,
				KeepGitHooks:            true,
				RewriteSsoToHttps:       true,
				LockfileEnabled:         "false",
				CipdParanoidMode:        "false",
				CipdMaxThreads:          8,
				LockfileName:            "custom.lock",
				PrebuiltJSON:            "custom_prebuilt.json",
				FetchingAttrs:           "internal,extra",
				Shared:                  true,
				PartialFilter:           "blob:none",
				PartialSkip:             []string{"https://example.com/a", "https://example.com/b"},
				OffloadPackfiles:        true,
				Dissociate:              true,
				ExcludeDirs:             []string{"custom_out"},
				ABFSCacheDir:            "/var/cache/abfs",
				PrebuiltTreeIndex:       "gs://example-bucket/tbi/prebuilt",
				WorktreeParentRoot:      "/other/parent",
				WorktreeCurrentUpdateID: "other-id",
			},
			wantKeepGitHooks:      true,
			wantRewriteSsoToHttps: true,
			wantLockfileEnabled:   false,
			wantCipdParanoidMode:  false,
			wantCipdMaxThreads:    8,
			wantLockfileName:      "custom.lock",
			wantPrebuiltJSON:      "custom_prebuilt.json",
			wantFetchingAttrs:     "internal,extra",
			wantShared:            true,
			wantPartialFilter:     "blob:none",
			wantPartialSkip:       []string{"https://example.com/a", "https://example.com/b"},
			wantOffloadPackfiles:  true,
			wantDissociate:        true,
			wantExcludeDirs:       []string{"custom_out"},
			wantABFSCacheDir:      "/var/cache/abfs",
			wantPrebuiltTreeIndex: "gs://example-bucket/tbi/prebuilt",
			wantCache:             cacheDir,
		},
		{
			name:                 "deprecated partial true defaults to blob:none",
			cfg:                  &Config{Partial: true},
			wantLockfileEnabled:  true,
			wantCipdParanoidMode: true,
			wantLockfileName:     "jiri.lock",
			wantPrebuiltJSON:     "prebuilt.json",
			wantPartialFilter:    "blob:none",
			wantExcludeDirs:      []string{"out", "prebuilt"},
		},
		{
			name:    "deprecated partial true with conflicting partialFilter fails",
			cfg:     &Config{Partial: true, PartialFilter: "tree:0"},
			wantErr: true,
		},
		{
			name:    "invalid lockfile enabled bool fails",
			cfg:     &Config{LockfileEnabled: "invalid"},
			wantErr: true,
		},
		{
			name:    "invalid cipd paranoid mode bool fails",
			cfg:     &Config{CipdParanoidMode: "invalid"},
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const (
				parentRoot = "/parent/checkout"
				updateID   = "snapshot-123"
			)
			initialCfg := &Config{
				WorktreeParentRoot:      parentRoot,
				WorktreeCurrentUpdateID: updateID,
			}
			c := &Checkout{
				Root:                    "/wt/checkout",
				config:                  initialCfg,
				WorktreeParentRoot:      parentRoot,
				WorktreeCurrentUpdateID: updateID,
			}

			inputCfg := *tc.cfg
			inputCfg.PartialSkip = slices.Clone(tc.cfg.PartialSkip)
			inputCfg.ExcludeDirs = slices.Clone(tc.cfg.ExcludeDirs)

			err := c.ApplyConfig(&inputCfg)
			if tc.wantErr {
				if err == nil {
					t.Fatal("ApplyConfig() succeeded, want error")
				}
				if c.config != initialCfg {
					t.Errorf("failed ApplyConfig() mutated c.config")
				}
				return
			}
			if err != nil {
				t.Fatalf("ApplyConfig() failed: %v", err)
			}

			if c.config == &inputCfg {
				t.Error("ApplyConfig() aliased caller *Config pointer")
			}

			// Mutating caller slices after ApplyConfig must not mutate c or c.config.
			if len(inputCfg.PartialSkip) > 0 {
				inputCfg.PartialSkip[0] = "mutated"
			}
			if len(inputCfg.ExcludeDirs) > 0 {
				inputCfg.ExcludeDirs[0] = "mutated"
			}

			if c.WorktreeParentRoot != parentRoot || c.config.WorktreeParentRoot != parentRoot {
				t.Errorf("WorktreeParentRoot = (%q, %q), want %q", c.WorktreeParentRoot, c.config.WorktreeParentRoot, parentRoot)
			}
			if c.WorktreeCurrentUpdateID != updateID || c.config.WorktreeCurrentUpdateID != updateID {
				t.Errorf("WorktreeCurrentUpdateID = (%q, %q), want %q", c.WorktreeCurrentUpdateID, c.config.WorktreeCurrentUpdateID, updateID)
			}
			if c.KeepGitHooks != tc.wantKeepGitHooks {
				t.Errorf("KeepGitHooks = %v, want %v", c.KeepGitHooks, tc.wantKeepGitHooks)
			}
			if c.RewriteSsoToHttps != tc.wantRewriteSsoToHttps {
				t.Errorf("RewriteSsoToHttps = %v, want %v", c.RewriteSsoToHttps, tc.wantRewriteSsoToHttps)
			}
			if c.LockfileEnabled != tc.wantLockfileEnabled {
				t.Errorf("LockfileEnabled = %v, want %v", c.LockfileEnabled, tc.wantLockfileEnabled)
			}
			if c.CipdParanoidMode != tc.wantCipdParanoidMode {
				t.Errorf("CipdParanoidMode = %v, want %v", c.CipdParanoidMode, tc.wantCipdParanoidMode)
			}
			if c.CipdMaxThreads != tc.wantCipdMaxThreads {
				t.Errorf("CipdMaxThreads = %d, want %d", c.CipdMaxThreads, tc.wantCipdMaxThreads)
			}
			if c.LockfileName != tc.wantLockfileName {
				t.Errorf("LockfileName = %q, want %q", c.LockfileName, tc.wantLockfileName)
			}
			if c.PrebuiltJSON != tc.wantPrebuiltJSON {
				t.Errorf("PrebuiltJSON = %q, want %q", c.PrebuiltJSON, tc.wantPrebuiltJSON)
			}
			if c.FetchingAttrs != tc.wantFetchingAttrs {
				t.Errorf("FetchingAttrs = %q, want %q", c.FetchingAttrs, tc.wantFetchingAttrs)
			}
			if c.Shared != tc.wantShared {
				t.Errorf("Shared = %v, want %v", c.Shared, tc.wantShared)
			}
			if c.PartialFilter != tc.wantPartialFilter {
				t.Errorf("PartialFilter = %q, want %q", c.PartialFilter, tc.wantPartialFilter)
			}
			if !slices.Equal(c.PartialSkip, tc.wantPartialSkip) || !slices.Equal(c.config.PartialSkip, tc.wantPartialSkip) {
				t.Errorf("PartialSkip = (%v, %v), want %v", c.PartialSkip, c.config.PartialSkip, tc.wantPartialSkip)
			}
			if c.OffloadPackfiles != tc.wantOffloadPackfiles {
				t.Errorf("OffloadPackfiles = %v, want %v", c.OffloadPackfiles, tc.wantOffloadPackfiles)
			}
			if c.Dissociate != tc.wantDissociate {
				t.Errorf("Dissociate = %v, want %v", c.Dissociate, tc.wantDissociate)
			}
			if !slices.Equal(c.ExcludeDirs, tc.wantExcludeDirs) {
				t.Errorf("ExcludeDirs = %v, want %v", c.ExcludeDirs, tc.wantExcludeDirs)
			}
			if c.ABFSCacheDir != tc.wantABFSCacheDir || c.PrebuiltTreeIndex != tc.wantPrebuiltTreeIndex {
				t.Errorf("ABFS/PrebuiltTreeIndex = (%q, %q), want (%q, %q)",
					c.ABFSCacheDir, c.PrebuiltTreeIndex,
					tc.wantABFSCacheDir, tc.wantPrebuiltTreeIndex)
			}
			if c.UsePrebuiltTreeIndex() != (tc.wantPrebuiltTreeIndex != "") {
				t.Errorf("UsePrebuiltTreeIndex() = %v, want %v", c.UsePrebuiltTreeIndex(), tc.wantPrebuiltTreeIndex != "")
			}
			if c.Cache != tc.wantCache {
				t.Errorf("Cache = %q, want %q", c.Cache, tc.wantCache)
			}
		})
	}

	t.Run("nil config is a no-op", func(t *testing.T) {
		t.Parallel()
		c := &Checkout{
			KeepGitHooks:            true,
			WorktreeParentRoot:      "/parent",
			WorktreeCurrentUpdateID: "u1",
		}
		if err := c.ApplyConfig(nil); err != nil {
			t.Fatalf("ApplyConfig(nil) failed: %v", err)
		}
		if !c.KeepGitHooks || c.WorktreeParentRoot != "/parent" || c.WorktreeCurrentUpdateID != "u1" {
			t.Errorf("ApplyConfig(nil) unexpectedly mutated Checkout: %+v", c)
		}
	})

	t.Run("legacy XML tags ignored and prebuilt_tree_index activates without prebuilt_provider", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

		// 1. Legacy XML with <prebuilt_provider>rbe-casfs</prebuilt_provider> and NO <prebuilt_tree_index>
		// loads cleanly and leaves UsePrebuiltTreeIndex() false (plain CIPD).
		legacyOnly := filepath.Join(dir, "legacy_only.xml")
		if err := os.WriteFile(legacyOnly, []byte(`<config>
  <prebuilt_provider>rbe-casfs</prebuilt_provider>
  <rbe_instance>projects/old/instances/default</rbe_instance>
  <rbe_service>old.example:443</rbe_service>
  <prebuilt_ttl_refresh>not-even-a-duration</prebuilt_ttl_refresh>
  <abfs_cache_dir>/var/cache/abfs</abfs_cache_dir>
</config>`), 0644); err != nil {
			t.Fatal(err)
		}
		cfgLegacy, err := ConfigFromFile(legacyOnly)
		if err != nil {
			t.Fatalf("ConfigFromFile(legacyOnly) failed: %v", err)
		}
		cLegacy := &Checkout{}
		if err := cLegacy.ApplyConfig(cfgLegacy); err != nil {
			t.Fatalf("ApplyConfig(legacyOnly) failed: %v", err)
		}
		if cLegacy.UsePrebuiltTreeIndex() {
			t.Errorf("UsePrebuiltTreeIndex() = true when <prebuilt_tree_index> is omitted, want false")
		}

		// 2. XML with <prebuilt_tree_index> and NO <prebuilt_provider> activates UsePrebuiltTreeIndex().
		indexOnly := filepath.Join(dir, "index_only.xml")
		if err := os.WriteFile(indexOnly, []byte(`<config>
  <abfs_cache_dir>/var/cache/abfs</abfs_cache_dir>
  <prebuilt_tree_index>gs://example-bucket/tbi/prebuilt</prebuilt_tree_index>
</config>`), 0644); err != nil {
			t.Fatal(err)
		}
		cfgIndex, err := ConfigFromFile(indexOnly)
		if err != nil {
			t.Fatalf("ConfigFromFile(indexOnly) failed: %v", err)
		}
		cIndex := &Checkout{}
		if err := cIndex.ApplyConfig(cfgIndex); err != nil {
			t.Fatalf("ApplyConfig(indexOnly) failed: %v", err)
		}
		if !cIndex.UsePrebuiltTreeIndex() {
			t.Errorf("UsePrebuiltTreeIndex() = false when <prebuilt_tree_index> is set without <prebuilt_provider>, want true")
		}
		if cIndex.ABFSCacheDir != "/var/cache/abfs" || cIndex.PrebuiltTreeIndex != "gs://example-bucket/tbi/prebuilt" {
			t.Errorf("got (%q, %q), want (/var/cache/abfs, gs://example-bucket/tbi/prebuilt)", cIndex.ABFSCacheDir, cIndex.PrebuiltTreeIndex)
		}
	})
}

func TestDelegatedCommandsConfig(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, ConfigFile)

	xmlContent := `<config>
  <delegated_commands>
    <command name="update" destination="fuchsia-workspace sync"/>
    <command name="status" destination="custom-status --verbose"/>
  </delegated_commands>
</config>`
	if err := os.WriteFile(configPath, []byte(xmlContent), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := ConfigFromFile(configPath)
	if err != nil {
		t.Fatalf("ConfigFromFile failed: %v", err)
	}
	if len(cfg.DelegatedCommands) != 2 {
		t.Fatalf("expected 2 delegated commands, got %d", len(cfg.DelegatedCommands))
	}

	if dest, ok := cfg.DelegatedDestination("update"); !ok || dest != "fuchsia-workspace sync" {
		t.Errorf("DelegatedDestination(update) = (%q, %v), want (%q, true)", dest, ok, "fuchsia-workspace sync")
	}
	if dest, ok := cfg.DelegatedDestination("status"); !ok || dest != "custom-status --verbose" {
		t.Errorf("DelegatedDestination(status) = (%q, %v), want (%q, true)", dest, ok, "custom-status --verbose")
	}
	if dest, ok := cfg.DelegatedDestination("patch"); ok || dest != "" {
		t.Errorf("DelegatedDestination(patch) = (%q, %v), want (\"\", false)", dest, ok)
	}

	var nilCfg *Config
	if dest, ok := nilCfg.DelegatedDestination("update"); ok || dest != "" {
		t.Errorf("nilCfg.DelegatedDestination(update) = (%q, %v), want (\"\", false)", dest, ok)
	}

	roundTripPath := filepath.Join(tmpDir, "roundtrip_config")
	if err := cfg.Write(roundTripPath); err != nil {
		t.Fatalf("cfg.Write failed: %v", err)
	}
	reloaded, err := ConfigFromFile(roundTripPath)
	if err != nil {
		t.Fatalf("ConfigFromFile(roundTripPath) failed: %v", err)
	}
	if dest, ok := reloaded.DelegatedDestination("update"); !ok || dest != "fuchsia-workspace sync" {
		t.Errorf("reloaded DelegatedDestination(update) = (%q, %v), want (%q, true)", dest, ok, "fuchsia-workspace sync")
	}
}
