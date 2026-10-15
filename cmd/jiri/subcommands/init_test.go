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
