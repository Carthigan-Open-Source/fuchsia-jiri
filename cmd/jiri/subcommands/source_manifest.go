// Copyright 2017 The Fuchsia Authors. All rights reserved.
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

type sourceManifestCmd struct {
	cmdBase
}

func (c *sourceManifestCmd) Name() string { return "source-manifest" }
func (c *sourceManifestCmd) Synopsis() string {
	return "Create a new source-manifest from current checkout"
}
func (c *sourceManifestCmd) Usage() string {
	return `This command captures the current project state in a source-manifest format.

Usage:
  jiri source-manifest <source-manifest>

<source-manifest> is the source-manifest file.
`
}

func (c *sourceManifestCmd) SetFlags(f *flag.FlagSet) {}

func (c *sourceManifestCmd) Execute(ctx context.Context, f *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	return executeWrapper(ctx, c.run, c.topLevelFlags, f.Args())
}

func (c *sourceManifestCmd) run(ctx context.Context, args []string) error {
	jiri.TimerPush(ctx, "create source manifest")
	defer jiri.TimerPop(ctx)

	if len(args) != 1 {
		return jiri.UsageErrorf(ctx, "unexpected number of arguments")
	}

	localProjects, err := project.LocalProjects(ctx, project.FullScan)
	if err != nil {
		return err
	}

	sm, err := project.NewSourceManifest(ctx, localProjects)
	if err != nil {
		return err
	}
	return sm.ToFile(ctx, args[0])
}
