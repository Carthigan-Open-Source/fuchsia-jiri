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
	"time"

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

func TestInitPrebuiltProvider(t *testing.T) {
	t.Parallel()

	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name                   string
		inits                  [][]string
		wantConfigProvider     string
		wantConfigTTLRefresh   string
		wantConfigRBEInstance  string
		wantConfigRBEService   string
		wantConfigABFSCacheDir string
		wantCheckoutProvider   string
		wantCheckoutTTL        time.Duration
		wantCheckoutInstance   string
		wantCheckoutService    string
		wantCheckoutABFSCache  string
		wantErr                bool
	}{
		{
			name:                   "default init has no hardcoded rbe or abfs defaults",
			inits:                  [][]string{{}},
			wantConfigProvider:     "",
			wantConfigTTLRefresh:   "",
			wantConfigRBEInstance:  "",
			wantConfigRBEService:   "",
			wantConfigABFSCacheDir: "",
			wantCheckoutProvider:   "cipd",
			wantCheckoutTTL:        jiri.DefaultPrebuiltTTLRefresh,
			wantCheckoutInstance:   "",
			wantCheckoutService:    "",
			wantCheckoutABFSCache:  "",
		},
		{
			name: "enable rbe-casfs provider with only abfs-cache-dir",
			inits: [][]string{{
				"-prebuilt-provider=rbe-casfs",
				"-abfs-cache-dir=/tmp/abfs-cache",
			}},
			wantConfigProvider:     "rbe-casfs",
			wantConfigTTLRefresh:   "",
			wantConfigRBEInstance:  "",
			wantConfigRBEService:   "",
			wantConfigABFSCacheDir: "/tmp/abfs-cache",
			wantCheckoutProvider:   "rbe-casfs",
			wantCheckoutTTL:        jiri.DefaultPrebuiltTTLRefresh,
			wantCheckoutInstance:   "",
			wantCheckoutService:    "",
			wantCheckoutABFSCache:  "/tmp/abfs-cache",
		},
		{
			name: "enable rbe-casfs provider with explicit rbe and abfs flags",
			inits: [][]string{{
				"-prebuilt-provider=rbe-casfs",
				"-prebuilt-ttl-refresh=72h",
				"-rbe-instance=projects/example-rbe/instances/default",
				"-rbe-service=rbe.example.com:443",
				"-abfs-cache-dir=/tmp/abfs-cache",
			}},
			wantConfigProvider:     "rbe-casfs",
			wantConfigTTLRefresh:   "72h",
			wantConfigRBEInstance:  "projects/example-rbe/instances/default",
			wantConfigRBEService:   "rbe.example.com:443",
			wantConfigABFSCacheDir: "/tmp/abfs-cache",
			wantCheckoutProvider:   "rbe-casfs",
			wantCheckoutTTL:        72 * time.Hour,
			wantCheckoutInstance:   "projects/example-rbe/instances/default",
			wantCheckoutService:    "rbe.example.com:443",
			wantCheckoutABFSCache:  "/tmp/abfs-cache",
		},
		{
			name: "reinit preserves prebuilt-provider, rbe settings, and ttl",
			inits: [][]string{
				{
					"-prebuilt-provider=rbe-casfs",
					"-prebuilt-ttl-refresh=168h",
					"-rbe-instance=projects/example-rbe/instances/default",
					"-rbe-service=rbe.example.com:443",
					"-abfs-cache-dir=/tmp/abfs-cache",
				},
				{},
			},
			wantConfigProvider:     "rbe-casfs",
			wantConfigTTLRefresh:   "168h",
			wantConfigRBEInstance:  "projects/example-rbe/instances/default",
			wantConfigRBEService:   "rbe.example.com:443",
			wantConfigABFSCacheDir: "/tmp/abfs-cache",
			wantCheckoutProvider:   "rbe-casfs",
			wantCheckoutTTL:        168 * time.Hour,
			wantCheckoutInstance:   "projects/example-rbe/instances/default",
			wantCheckoutService:    "rbe.example.com:443",
			wantCheckoutABFSCache:  "/tmp/abfs-cache",
		},
		{
			name: "rbe provider is rejected as unsupported",
			inits: [][]string{{
				"-prebuilt-provider=rbe",
				"-rbe-instance=projects/example-rbe/instances/default",
				"-rbe-service=rbe.example.com:443",
				"-abfs-cache-dir=/tmp/abfs-cache",
			}},
			wantErr: true,
		},
		{
			name: "combining -package-cache-path with -prebuilt-provider=rbe-casfs fails",
			inits: [][]string{{
				"-prebuilt-provider=rbe-casfs",
				"-package-cache-path=" + t.TempDir(),
				"-rbe-instance=projects/example-rbe/instances/default",
				"-rbe-service=rbe.example.com:443",
				"-abfs-cache-dir=/tmp/abfs-cache",
			}},
			wantErr: true,
		},
		{
			name:    "rbe-casfs provider without abfs-cache-dir fails",
			inits:   [][]string{{"-prebuilt-provider=rbe-casfs"}},
			wantErr: true,
		},
		{
			name:    "rbe-casfs provider with rbe flags but missing abfs-cache-dir fails",
			inits:   [][]string{{"-prebuilt-provider=rbe-casfs", "-rbe-instance=projects/p/instances/default", "-rbe-service=rbe.example.com:443"}},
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
			name:    "invalid prebuilt-provider value",
			inits:   [][]string{{"-prebuilt-provider=unknown"}},
			wantErr: true,
		},
		{
			name:    "invalid prebuilt-ttl-refresh duration",
			inits:   [][]string{{"-prebuilt-ttl-refresh=notaduration"}},
			wantErr: true,
		},
		{
			name:    "zero prebuilt-ttl-refresh duration is rejected",
			inits:   [][]string{{"-prebuilt-ttl-refresh=0s"}},
			wantErr: true,
		},
		{
			name:    "negative prebuilt-ttl-refresh duration is rejected",
			inits:   [][]string{{"-prebuilt-ttl-refresh=-5h"}},
			wantErr: true,
		},
		{
			name: "clearing rbe-instance and rbe-service back to empty string and expanding tilde in abfs-cache-dir",
			inits: [][]string{
				{
					"-prebuilt-provider=rbe-casfs",
					"-rbe-instance=projects/example-rbe/instances/default",
					"-rbe-service=rbe.example.com:443",
					"-abfs-cache-dir=/tmp/abfs-cache",
				},
				{
					"-rbe-instance=",
					"-rbe-service=",
					"-abfs-cache-dir=~/.cache/abfs-test",
				},
			},
			wantConfigProvider:     "rbe-casfs",
			wantConfigTTLRefresh:   "",
			wantConfigRBEInstance:  "",
			wantConfigRBEService:   "",
			wantConfigABFSCacheDir: filepath.Join(homeDir, ".cache", "abfs-test"),
			wantCheckoutProvider:   "rbe-casfs",
			wantCheckoutTTL:        jiri.DefaultPrebuiltTTLRefresh,
			wantCheckoutInstance:   "",
			wantCheckoutService:    "",
			wantCheckoutABFSCache:  filepath.Join(homeDir, ".cache", "abfs-test"),
		},
		{
			name: "transitioning existing package-cache-path checkout to rbe-casfs clears persisted PackageCachePath",
			inits: [][]string{
				{"-package-cache-path=" + t.TempDir()},
				{"-prebuilt-provider=rbe-casfs", "-abfs-cache-dir=/tmp/abfs-cache"},
			},
			wantConfigProvider:     "rbe-casfs",
			wantConfigABFSCacheDir: "/tmp/abfs-cache",
			wantCheckoutProvider:   "rbe-casfs",
			wantCheckoutTTL:        jiri.DefaultPrebuiltTTLRefresh,
			wantCheckoutABFSCache:  "/tmp/abfs-cache",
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
			if cfg.PrebuiltProvider != tc.wantConfigProvider {
				t.Errorf("cfg.PrebuiltProvider = %q, want %q", cfg.PrebuiltProvider, tc.wantConfigProvider)
			}
			if cfg.PrebuiltTTLRefresh != tc.wantConfigTTLRefresh {
				t.Errorf("cfg.PrebuiltTTLRefresh = %q, want %q", cfg.PrebuiltTTLRefresh, tc.wantConfigTTLRefresh)
			}
			if cfg.RBEInstance != tc.wantConfigRBEInstance {
				t.Errorf("cfg.RBEInstance = %q, want %q", cfg.RBEInstance, tc.wantConfigRBEInstance)
			}
			if cfg.RBEService != tc.wantConfigRBEService {
				t.Errorf("cfg.RBEService = %q, want %q", cfg.RBEService, tc.wantConfigRBEService)
			}
			if cfg.ABFSCacheDir != tc.wantConfigABFSCacheDir {
				t.Errorf("cfg.ABFSCacheDir = %q, want %q", cfg.ABFSCacheDir, tc.wantConfigABFSCacheDir)
			}

			env := cmdline.EnvFromOS()
			env.Stdout = io.Discard
			env.Stderr = io.Discard
			ctx, err := jiri.NewContext(cmdline.AddEnvToContext(t.Context(), env), jiri.TopLevelFlags{Root: dir, Jobs: jiri.DefaultJobs, Color: "never"})
			if err != nil {
				t.Fatalf("NewContext failed: %v", err)
			}
			checkout := jiri.CheckoutFromContext(ctx)
			if checkout.PrebuiltProvider != tc.wantCheckoutProvider {
				t.Errorf("checkout.PrebuiltProvider = %q, want %q", checkout.PrebuiltProvider, tc.wantCheckoutProvider)
			}
			if checkout.PrebuiltTTLRefresh != tc.wantCheckoutTTL {
				t.Errorf("checkout.PrebuiltTTLRefresh = %v, want %v", checkout.PrebuiltTTLRefresh, tc.wantCheckoutTTL)
			}
			if checkout.RBEInstance != tc.wantCheckoutInstance {
				t.Errorf("checkout.RBEInstance = %q, want %q", checkout.RBEInstance, tc.wantCheckoutInstance)
			}
			if checkout.RBEService != tc.wantCheckoutService {
				t.Errorf("checkout.RBEService = %q, want %q", checkout.RBEService, tc.wantCheckoutService)
			}
			if checkout.ABFSCacheDir != tc.wantCheckoutABFSCache {
				t.Errorf("checkout.ABFSCacheDir = %q, want %q", checkout.ABFSCacheDir, tc.wantCheckoutABFSCache)
			}
		})
	}
}
