// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"context"
	"flag"
	"path/filepath"
	"testing"

	"go.fuchsia.dev/jiri"
)

func TestInitPartial(t *testing.T) {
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
			name:       "partial-filter flag tree:0",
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
