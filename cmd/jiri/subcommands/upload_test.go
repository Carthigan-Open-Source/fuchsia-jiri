// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"flag"
	"strings"
	"testing"
)

func TestUploadDeprecatedFlagUsage(t *testing.T) {
	t.Parallel()

	const wantBugURL = "https://fxbug.dev/593488083"

	var cmd uploadCmd
	fs := flag.NewFlagSet("upload", flag.ContinueOnError)
	cmd.SetFlags(fs)

	for _, name := range []string{"multipart", "branch"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := fs.Lookup(name)
			if f == nil {
				t.Fatalf("flag -%s not registered", name)
			}
			if !strings.Contains(f.Usage, "[DEPRECATED]") || !strings.Contains(f.Usage, wantBugURL) {
				t.Fatalf("flag -%s usage = %q, want [DEPRECATED] and %s", name, f.Usage, wantBugURL)
			}
		})
	}
}
