// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"context"
	"flag"
	"fmt"
	"strings"

	"github.com/google/subcommands"
	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/project"
)

type worktreeCmd struct {
	cmdBase
}

func (c *worktreeCmd) Name() string     { return "worktree" }
func (c *worktreeCmd) Synopsis() string { return "Manage Jiri worktrees" }

// Usage lists the subcommands so that `jiri worktree -h` and `jiri help
// worktree` are as helpful as running `jiri worktree` with no arguments.
func (c *worktreeCmd) Usage() string {
	var buf strings.Builder
	c.commander(flag.NewFlagSet(c.Name(), flag.ContinueOnError)).Explain(&buf)
	return buf.String()
}

func (c *worktreeCmd) SetFlags(f *flag.FlagSet) {}

func (c *worktreeCmd) Execute(ctx context.Context, f *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	return c.commander(f).Execute(ctx)
}

func (c *worktreeCmd) commander(f *flag.FlagSet) *subcommands.Commander {
	cdr := subcommands.NewCommander(f, "jiri worktree")
	cdr.Register(cdr.HelpCommand(), "")
	cdr.Register(&worktreeAddCmd{cmdBase: c.cmdBase}, "")
	cdr.Register(&worktreeListCmd{cmdBase: c.cmdBase}, "")
	cdr.Register(&worktreeSyncCmd{cmdBase: c.cmdBase}, "")
	cdr.Register(&worktreeRemoveCmd{cmdBase: c.cmdBase}, "")
	cdr.Register(&worktreePruneCmd{cmdBase: c.cmdBase}, "")
	return cdr
}

type worktreeAddCmd struct {
	cmdBase
}

func (c *worktreeAddCmd) Name() string     { return "add" }
func (c *worktreeAddCmd) Synopsis() string { return "Add a new Jiri worktree" }
func (c *worktreeAddCmd) Usage() string {
	return `Usage: jiri worktree add <path>

Provisions a new Jiri worktree at the specified path.
`
}

func (c *worktreeAddCmd) SetFlags(f *flag.FlagSet) {}

func (c *worktreeAddCmd) Execute(ctx context.Context, f *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	return executeWrapper(ctx, c.run, c.topLevelFlags, f.Args())
}

func (c *worktreeAddCmd) run(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return jiri.UsageErrorf(ctx, "Exactly one argument <path> is required")
	}
	path := args[0]
	return project.WorktreeAdd(ctx, path)
}

type worktreeSyncCmd struct {
	cmdBase
	force bool
}

func (c *worktreeSyncCmd) Name() string     { return "sync" }
func (c *worktreeSyncCmd) Synopsis() string { return "Sync Jiri worktree" }
func (c *worktreeSyncCmd) Usage() string {
	return `Usage: jiri worktree sync [flags] [path]

Synchronizes the Jiri worktree with the parent's manifest.
If path is not provided, it defaults to the current Jiri root.
`
}

func (c *worktreeSyncCmd) SetFlags(f *flag.FlagSet) {
	f.BoolVar(&c.force, "force", false, "Convert worktree projects in place between git worktrees and Jujutsu workspaces to match the main checkout")
}

func (c *worktreeSyncCmd) Execute(ctx context.Context, f *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	return executeWrapper(ctx, c.run, c.topLevelFlags, f.Args())
}

func (c *worktreeSyncCmd) run(ctx context.Context, args []string) error {
	if len(args) > 1 {
		return jiri.UsageErrorf(ctx, "Too many arguments")
	}
	path := ""
	if len(args) == 1 {
		path = args[0]
	}
	return project.WorktreeSync(ctx, path, c.force)
}

type worktreeRemoveCmd struct {
	cmdBase
	force bool
}

func (c *worktreeRemoveCmd) Name() string     { return "remove" }
func (c *worktreeRemoveCmd) Synopsis() string { return "Remove a Jiri worktree" }
func (c *worktreeRemoveCmd) Usage() string {
	return `Usage: jiri worktree remove [flags] <path>

Safely removes a Jiri worktree at the given path.
`
}

func (c *worktreeRemoveCmd) SetFlags(f *flag.FlagSet) {
	f.BoolVar(&c.force, "force", false, "Force removal of worktree even if it contains uncommitted changes")
	f.BoolVar(&c.force, "f", false, "Force removal of worktree even if it contains uncommitted changes (alias)")
}

func (c *worktreeRemoveCmd) Execute(ctx context.Context, f *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	return executeWrapper(ctx, c.run, c.topLevelFlags, f.Args())
}

func (c *worktreeRemoveCmd) run(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return jiri.UsageErrorf(ctx, "Exactly one argument <path> is required")
	}
	path := args[0]
	return project.WorktreeRemove(ctx, path, c.force)
}

type worktreeListCmd struct {
	cmdBase
	status bool
}

func (c *worktreeListCmd) Name() string     { return "list" }
func (c *worktreeListCmd) Synopsis() string { return "List Jiri worktrees" }
func (c *worktreeListCmd) Usage() string {
	return `Usage: jiri worktree list

Lists all Jiri worktrees created in the default directory.
`
}

func (c *worktreeListCmd) SetFlags(f *flag.FlagSet) {
	f.BoolVar(&c.status, "status", false, "Show sync status for each worktree")
}

func (c *worktreeListCmd) Execute(ctx context.Context, f *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	return executeWrapper(ctx, c.run, c.topLevelFlags, f.Args())
}

func (c *worktreeListCmd) run(ctx context.Context, args []string) error {
	if len(args) > 0 {
		return jiri.UsageErrorf(ctx, "Too many arguments")
	}
	if c.status {
		list, err := project.WorktreeListWithStatus(ctx)
		if err != nil {
			return err
		}
		for _, wt := range list {
			statusStr := "[Needs Sync]"
			if wt.Synced {
				statusStr = "[Synced]"
			}
			if wt.Missing {
				statusStr = "[Missing]"
			}
			fmt.Fprintf(jiri.Stdout(ctx), "%s\t%s\n", wt.Path, statusStr)
		}
	} else {
		list, err := project.WorktreeList(ctx)
		if err != nil {
			return err
		}
		for _, wt := range list {
			fmt.Fprintf(jiri.Stdout(ctx), "%s\n", wt)
		}
	}
	return nil
}

type worktreePruneCmd struct {
	cmdBase
}

func (c *worktreePruneCmd) Name() string     { return "prune" }
func (c *worktreePruneCmd) Synopsis() string { return "Prune Jiri worktrees" }
func (c *worktreePruneCmd) Usage() string {
	return `Usage: jiri worktree prune

Prunes stale Jiri worktrees from the registry and cleans up Git worktree metadata.
`
}

func (c *worktreePruneCmd) SetFlags(f *flag.FlagSet) {}

func (c *worktreePruneCmd) Execute(ctx context.Context, f *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	return executeWrapper(ctx, c.run, c.topLevelFlags, f.Args())
}

func (c *worktreePruneCmd) run(ctx context.Context, args []string) error {
	if len(args) > 0 {
		return jiri.UsageErrorf(ctx, "Too many arguments")
	}
	return project.WorktreePrune(ctx)
}
