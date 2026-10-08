// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"context"
	"flag"
	"io"
	"path/filepath"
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

func TestInitPackageCache(t *testing.T) {
	t.Parallel()

	boolPtr := func(b bool) *bool { return &b }

	tests := []struct {
		name        string
		inits       [][]string
		wantConfig  *bool
		wantEnabled bool
		wantErr     bool
	}{
		{
			name:        "default init",
			inits:       [][]string{{}},
			wantConfig:  nil,
			wantEnabled: true,
		},
		{
			name:        "explicit package-cache=true",
			inits:       [][]string{{"-package-cache=true"}},
			wantConfig:  boolPtr(true),
			wantEnabled: true,
		},
		{
			name:        "explicit package-cache=false",
			inits:       [][]string{{"-package-cache=false"}},
			wantConfig:  boolPtr(false),
			wantEnabled: false,
		},
		{
			name:    "invalid package-cache",
			inits:   [][]string{{"-package-cache=invalid"}},
			wantErr: true,
		},
		{
			name:        "subsequent init preserves explicit false",
			inits:       [][]string{{"-package-cache=false"}, {}},
			wantConfig:  boolPtr(false),
			wantEnabled: false,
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

			cfg, err := jiri.ConfigFromFile(filepath.Join(dir, jiri.RootMetaDir, jiri.ConfigFile))
			if err != nil {
				t.Fatalf("ConfigFromFile failed: %v", err)
			}
			if tc.wantConfig == nil {
				if cfg.PackageCacheEnabled != nil {
					t.Errorf("PackageCacheEnabled should be nil in config, got %v", *cfg.PackageCacheEnabled)
				}
			} else {
				if cfg.PackageCacheEnabled == nil || *cfg.PackageCacheEnabled != *tc.wantConfig {
					t.Errorf("PackageCacheEnabled in config should be %v, got %v", *tc.wantConfig, cfg.PackageCacheEnabled)
				}
			}

			env := cmdline.EnvFromOS()
			env.Stdout = io.Discard
			env.Stderr = io.Discard
			ctx, err := jiri.NewContext(cmdline.AddEnvToContext(t.Context(), env), jiri.TopLevelFlags{Root: dir, Jobs: jiri.DefaultJobs, Color: "never"})
			if err != nil {
				t.Fatalf("NewContext failed: %s", err)
			}
			checkout := jiri.CheckoutFromContext(ctx)
			if checkout.PackageCacheEnabled != tc.wantEnabled {
				t.Errorf("PackageCacheEnabled on jiri.Checkout = %v, want %v", checkout.PackageCacheEnabled, tc.wantEnabled)
			}
		})
	}
}
