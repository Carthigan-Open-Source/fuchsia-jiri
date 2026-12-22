// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cmdline"
)

func TestInitPartial(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		flags             []string
		wantPartialFilter string
		wantErr           bool
	}{
		{
			name:              "default init",
			flags:             []string{},
			wantPartialFilter: "",
		},
		{
			name:              "partial boolean flag without value",
			flags:             []string{"-partial"},
			wantPartialFilter: "blob:none",
		},
		{
			name:              "partial true default filter",
			flags:             []string{"-partial=true"},
			wantPartialFilter: "blob:none",
		},
		{
			name:              "partial-filter flag tree:0",
			flags:             []string{"-partial-filter=tree:0"},
			wantPartialFilter: "tree:0",
		},
		{
			name:              "partial-filter flag blob:none",
			flags:             []string{"-partial-filter=blob:none"},
			wantPartialFilter: "blob:none",
		},
		{
			name:              "partial-filter flag blob:limit=1m",
			flags:             []string{"-partial-filter=blob:limit=1m"},
			wantPartialFilter: "blob:limit=1m",
		},
		{
			name:    "disallow setting both -partial and -partial-filter",
			flags:   []string{"-partial=true", "-partial-filter=tree:0"},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()

			cmd := &initCmd{}
			fs := flag.NewFlagSet("init", flag.ContinueOnError)
			cmd.SetFlags(fs)
			if err := fs.Parse(append(tc.flags, dir)); err != nil {
				t.Fatalf("Parse failed: %v", err)
			}

			err := cmd.run(context.Background(), fs.Args())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("run failed: %v", err)
			}

			// Read back config
			cfg, err := jiri.ConfigFromFile(filepath.Join(dir, jiri.RootMetaDir, jiri.ConfigFile))
			if err != nil {
				t.Fatalf("ConfigFromFile failed: %v", err)
			}

			if cfg.PartialFilter != tc.wantPartialFilter {
				t.Errorf("PartialFilter = %q, want %q", cfg.PartialFilter, tc.wantPartialFilter)
			}
		})
	}
}

func TestInitWorktreesDir(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		inits [][]string
		want  string
	}{
		{
			name:  "default init",
			inits: [][]string{{}},
		},
		{
			name:  "relative path is stored as given",
			inits: [][]string{{"-worktrees-dir=../fuchsia-worktrees"}},
			want:  "../fuchsia-worktrees",
		},
		{
			name:  "reinit without the flag keeps it",
			inits: [][]string{{"-worktrees-dir=/abs/worktrees"}, {}},
			want:  "/abs/worktrees",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for _, flags := range tc.inits {
				cmd := &initCmd{}
				fs := flag.NewFlagSet("init", flag.ContinueOnError)
				cmd.SetFlags(fs)
				if err := fs.Parse(append(flags, dir)); err != nil {
					t.Fatalf("Parse failed: %v", err)
				}
				if err := cmd.run(context.Background(), fs.Args()); err != nil {
					t.Fatalf("run failed: %v", err)
				}
			}
			cfg, err := jiri.ConfigFromFile(filepath.Join(dir, jiri.RootMetaDir, jiri.ConfigFile))
			if err != nil {
				t.Fatalf("ConfigFromFile failed: %v", err)
			}
			if cfg.WorktreesDir != tc.want {
				t.Errorf("WorktreesDir = %q, want %q", cfg.WorktreesDir, tc.want)
			}
		})
	}
}

func TestInitDissociate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		inits [][]string
		want  bool
	}{
		{
			name:  "default init",
			inits: [][]string{{}},
			want:  false,
		},
		{
			name:  "dissociate enabled",
			inits: [][]string{{"-dissociate"}},
			want:  true,
		},
		{
			name:  "reinit without dissociate clears it",
			inits: [][]string{{"-dissociate"}, {}},
			want:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for _, flags := range tc.inits {
				cmd := &initCmd{}
				fs := flag.NewFlagSet("init", flag.ContinueOnError)
				cmd.SetFlags(fs)
				if err := fs.Parse(append(flags, dir)); err != nil {
					t.Fatalf("Parse failed: %s", err)
				}
				if err := cmd.run(t.Context(), fs.Args()); err != nil {
					t.Fatalf("run failed: %s", err)
				}
			}
			cfg, err := jiri.ConfigFromFile(filepath.Join(dir, jiri.RootMetaDir, jiri.ConfigFile))
			if err != nil {
				t.Fatalf("ConfigFromFile failed: %s", err)
			}
			if cfg.Dissociate != tc.want {
				t.Errorf("Dissociate = %v, want %v", cfg.Dissociate, tc.want)
			}
		})
	}
}

func TestInitPackageCache(t *testing.T) {
	t.Parallel()

	customPkgCacheDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name             string
		initialConfigXML string
		inits            [][]string
		wantPkgCachePath string
		wantErr          bool
	}{
		{
			name:  "default init",
			inits: [][]string{{}},
		},
		{
			name:  "explicit package-cache=true is no-op",
			inits: [][]string{{"-package-cache=true"}},
		},
		{
			name:  "explicit package-cache=false is no-op",
			inits: [][]string{{"-package-cache=false"}},
		},
		{
			name:    "invalid package-cache",
			inits:   [][]string{{"-package-cache=invalid"}},
			wantErr: true,
		},
		{
			name:             "init purges legacy enabled=false",
			initialConfigXML: `<config><package_cache><enabled>false</enabled></package_cache></config>`,
			inits:            [][]string{{}},
		},
		{
			name:             "init purges legacy enabled=true",
			initialConfigXML: `<config><package_cache><enabled>true</enabled></package_cache></config>`,
			inits:            [][]string{{"-package-cache=false"}},
		},
		{
			name:             "init purges legacy enabled while preserving package-cache-path",
			initialConfigXML: fmt.Sprintf(`<config><package_cache><enabled>false</enabled><path>%s</path></package_cache></config>`, customPkgCacheDir),
			inits:            [][]string{{"-package-cache=false", "-package-cache-path=" + customPkgCacheDir}},
			wantPkgCachePath: customPkgCacheDir,
		},
		{
			name:             "reinit without package-cache-path preserves existing package-cache-path",
			inits:            [][]string{{"-package-cache-path=" + customPkgCacheDir}, {"-keep-git-hooks=true"}},
			wantPkgCachePath: customPkgCacheDir,
		},
		{
			name:             "explicit empty package-cache-path clears existing package-cache-path",
			inits:            [][]string{{"-package-cache-path=" + customPkgCacheDir}, {"-package-cache-path="}},
			wantPkgCachePath: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			configPath := filepath.Join(dir, jiri.RootMetaDir, jiri.ConfigFile)

			if tc.initialConfigXML != "" {
				if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(configPath, []byte(tc.initialConfigXML), 0644); err != nil {
					t.Fatal(err)
				}
			}

			for _, flags := range tc.inits {
				cmd := &initCmd{}
				fs := flag.NewFlagSet("init", flag.ContinueOnError)
				cmd.SetFlags(fs)
				if err := fs.Parse(append(flags, dir)); err != nil {
					t.Fatalf("Parse failed: %v", err)
				}

				err := cmd.run(context.Background(), fs.Args())
				if tc.wantErr {
					if err == nil {
						t.Fatalf("expected error, got nil")
					}
					return
				}
				if err != nil {
					t.Fatalf("run failed: %v", err)
				}
			}

			writtenBytes, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatalf("ReadFile failed: %v", err)
			}
			written := string(writtenBytes)
			if strings.Contains(written, "<enabled>") {
				t.Errorf("expected <enabled> not to be written to config XML, got:\n%s", written)
			}

			cfg, err := jiri.ConfigFromFile(configPath)
			if err != nil {
				t.Fatalf("ConfigFromFile failed: %v", err)
			}
			if cfg.PackageCachePath != tc.wantPkgCachePath {
				t.Errorf("PackageCachePath in config = %q, want %q", cfg.PackageCachePath, tc.wantPkgCachePath)
			}

			env := cmdline.EnvFromOS()
			env.Stdout = io.Discard
			env.Stderr = io.Discard
			if _, err := jiri.NewContext(cmdline.AddEnvToContext(t.Context(), env), jiri.TopLevelFlags{Root: dir, Jobs: jiri.DefaultJobs, Color: "never"}); err != nil {
				t.Fatalf("NewContext failed: %s", err)
			}
		})
	}
}

func TestInitPrebuiltTreeIndex(t *testing.T) {
	t.Parallel()

	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name                      string
		inits                     [][]string
		wantConfigABFSCacheDir    string
		wantConfigPrebuiltIndex   string
		wantCheckoutABFSCache     string
		wantCheckoutPrebuiltIndex string
		wantErr                   bool
	}{
		{
			name:                   "default init has no hardcoded abfs or prebuilt tree index defaults",
			inits:                  [][]string{{}},
			wantConfigABFSCacheDir: "",
			wantCheckoutABFSCache:  "",
		},
		{
			name: "enable prebuilt tree index with abfs-cache-dir",
			inits: [][]string{{
				"-abfs-cache-dir=/tmp/abfs-cache",
				"-prebuilt-tree-index=gs://example-bucket/tbi/prebuilt",
			}},
			wantConfigABFSCacheDir:    "/tmp/abfs-cache",
			wantConfigPrebuiltIndex:   "gs://example-bucket/tbi/prebuilt",
			wantCheckoutABFSCache:     "/tmp/abfs-cache",
			wantCheckoutPrebuiltIndex: "gs://example-bucket/tbi/prebuilt",
		},
		{
			name: "reinit preserves abfs-cache-dir and prebuilt-tree-index",
			inits: [][]string{
				{
					"-abfs-cache-dir=/tmp/abfs-cache",
					"-prebuilt-tree-index=gs://example-bucket/tbi/prebuilt",
				},
				{},
			},
			wantConfigABFSCacheDir:    "/tmp/abfs-cache",
			wantConfigPrebuiltIndex:   "gs://example-bucket/tbi/prebuilt",
			wantCheckoutABFSCache:     "/tmp/abfs-cache",
			wantCheckoutPrebuiltIndex: "gs://example-bucket/tbi/prebuilt",
		},
		{
			name:    "prebuilt-tree-index without abfs-cache-dir fails",
			inits:   [][]string{{"-prebuilt-tree-index=gs://example-bucket/tbi/prebuilt"}},
			wantErr: true,
		},
		{
			name:    "invalid prebuilt-tree-index URL is rejected",
			inits:   [][]string{{"-abfs-cache-dir=/tmp/abfs-cache", "-prebuilt-tree-index=gs:///prefix"}},
			wantErr: true,
		},
		{
			name:    "removed -prebuilt-provider flag is rejected",
			inits:   [][]string{{"-prebuilt-provider=rbe-casfs"}},
			wantErr: true,
		},
		{
			name:    "removed -rbe-instance flag is rejected",
			inits:   [][]string{{"-rbe-instance=projects/p/instances/default"}},
			wantErr: true,
		},
		{
			name:    "removed -rbe-service flag is rejected",
			inits:   [][]string{{"-rbe-service=rbe.example.com:443"}},
			wantErr: true,
		},
		{
			name:    "removed -prebuilt-ttl-refresh flag is rejected",
			inits:   [][]string{{"-prebuilt-ttl-refresh=72h"}},
			wantErr: true,
		},
		{
			name:    "removed -rbe-local-cas-dir flag is rejected",
			inits:   [][]string{{"-rbe-local-cas-dir=/tmp/cas"}},
			wantErr: true,
		},
		{
			name:    "removed -on-demand-packages flag is rejected",
			inits:   [][]string{{"-on-demand-packages=true"}},
			wantErr: true,
		},
		{
			name: "clearing prebuilt-tree-index back to empty string and expanding tilde in abfs-cache-dir",
			inits: [][]string{
				{
					"-abfs-cache-dir=/tmp/abfs-cache",
					"-prebuilt-tree-index=gs://example-bucket/tbi/prebuilt",
				},
				{
					"-prebuilt-tree-index=",
					"-abfs-cache-dir=~/.cache/abfs-test",
				},
			},
			wantConfigABFSCacheDir: filepath.Join(homeDir, ".cache", "abfs-test"),
			wantCheckoutABFSCache:  filepath.Join(homeDir, ".cache", "abfs-test"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for i, flags := range tc.inits {
				isLast := i == len(tc.inits)-1
				cmd := &initCmd{}
				fs := flag.NewFlagSet("init", flag.ContinueOnError)
				fs.SetOutput(io.Discard)
				cmd.SetFlags(fs)
				if err := fs.Parse(append(flags, dir)); err != nil {
					if tc.wantErr && isLast {
						return
					}
					t.Fatalf("Parse failed: %v", err)
				}
				err := cmd.run(context.Background(), fs.Args())
				if tc.wantErr && isLast {
					if err == nil {
						t.Fatalf("expected error, got nil")
					}
					return
				}
				if err != nil {
					t.Fatalf("run failed: %v", err)
				}
			}

			configPath := filepath.Join(dir, jiri.RootMetaDir, jiri.ConfigFile)
			cfg, err := jiri.ConfigFromFile(configPath)
			if err != nil {
				t.Fatalf("ConfigFromFile failed: %v", err)
			}
			if cfg.ABFSCacheDir != tc.wantConfigABFSCacheDir {
				t.Errorf("cfg.ABFSCacheDir = %q, want %q", cfg.ABFSCacheDir, tc.wantConfigABFSCacheDir)
			}
			if cfg.PrebuiltTreeIndex != tc.wantConfigPrebuiltIndex {
				t.Errorf("cfg.PrebuiltTreeIndex = %q, want %q", cfg.PrebuiltTreeIndex, tc.wantConfigPrebuiltIndex)
			}

			env := cmdline.EnvFromOS()
			env.Stdout = io.Discard
			env.Stderr = io.Discard
			ctx, err := jiri.NewContext(cmdline.AddEnvToContext(t.Context(), env), jiri.TopLevelFlags{Root: dir, Jobs: jiri.DefaultJobs, Color: "never"})
			if err != nil {
				t.Fatalf("NewContext failed: %v", err)
			}
			checkout := jiri.CheckoutFromContext(ctx)
			if checkout.ABFSCacheDir != tc.wantCheckoutABFSCache {
				t.Errorf("checkout.ABFSCacheDir = %q, want %q", checkout.ABFSCacheDir, tc.wantCheckoutABFSCache)
			}
			if checkout.PrebuiltTreeIndex != tc.wantCheckoutPrebuiltIndex {
				t.Errorf("checkout.PrebuiltTreeIndex = %q, want %q", checkout.PrebuiltTreeIndex, tc.wantCheckoutPrebuiltIndex)
			}
			if checkout.UsePrebuiltTreeIndex() != (tc.wantCheckoutPrebuiltIndex != "") {
				t.Errorf("checkout.UsePrebuiltTreeIndex() = %v, want %v", checkout.UsePrebuiltTreeIndex(), tc.wantCheckoutPrebuiltIndex != "")
			}
		})
	}
}
