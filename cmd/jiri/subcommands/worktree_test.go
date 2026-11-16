// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"strings"
	"testing"
)

func TestWorktreeUsageListsSubcommands(t *testing.T) {
	usage := (&worktreeCmd{}).Usage()
	for _, name := range []string{"add", "list", "prune", "remove", "sync"} {
		if !strings.Contains(usage, "\t"+name+" ") {
			t.Errorf("Usage() doesn't list subcommand %q:\n%s", name, usage)
		}
	}
}
