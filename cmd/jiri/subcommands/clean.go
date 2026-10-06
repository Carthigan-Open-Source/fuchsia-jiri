// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"context"
	"flag"

	"github.com/google/subcommands"
	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/project"
)

type cleanCmd struct {
	cmdBase
}

func (c *cleanCmd) Name() string     { return "clean" }
func (c *cleanCmd) Synopsis() string { return "Clean Jiri workspace (main tree or worktree)" }
func (c *cleanCmd) Usage() string {
	return `Usage: jiri clean [path]

Resets and cleans the Jiri workspace, preserving build cache and metadata.
If path is not provided, it defaults to the current Jiri root.
`
}

func (c *cleanCmd) SetFlags(f *flag.FlagSet) {}

func (c *cleanCmd) Execute(ctx context.Context, f *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	return executeWrapper(ctx, c.run, c.topLevelFlags, f.Args())
}

func (c *cleanCmd) run(ctx context.Context, args []string) error {
	jirix := jiri.FromContext(ctx)
	if len(args) > 1 {
		return jirix.UsageErrorf("Too many arguments")
	}
	path := ""
	if len(args) == 1 {
		path = args[0]
	}
	return project.Clean(ctx, path)
}
