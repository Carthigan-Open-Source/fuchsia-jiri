// Copyright 2015 The Vanadium Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/google/subcommands"
	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/log"
	"go.fuchsia.dev/jiri/project"
	"go.fuchsia.dev/jiri/retry"
	"go.fuchsia.dev/jiri/selfupdate"
)

const (
	minExecutionTimingThreshold time.Duration = time.Duration(30) * time.Minute        // 30 min
	maxExecutionTimingThreshold time.Duration = time.Duration(2) * time.Hour * 24 * 14 // 2 weeks
)

type updateCmd struct {
	cmdBase

	gc                    bool
	localManifest         bool
	attempts              uint
	autoupdate            bool
	forceAutoupdate       bool
	rebaseUntracked       bool
	hookTimeout           uint
	fetchPkgsTimeout      uint
	rebaseAll             bool
	rebaseCurrent         bool
	rebaseTracked         bool
	runHooks              bool
	fetchPkgs             bool
	overrideOptional      bool
	packagesToSkip        arrayFlag
	localManifestProjects arrayFlag
}

func (c *updateCmd) SetFlags(f *flag.FlagSet) {
	f.BoolVar(&c.gc, "gc", true, "Garbage collect obsolete repositories.")
	f.BoolVar(&c.localManifest, "local-manifest", false, "Use local manifest")
	f.UintVar(&c.attempts, "attempts", 3, "Number of attempts before failing.")
	f.BoolVar(&c.autoupdate, "autoupdate", true, "Automatically update to the new version.")
	f.BoolVar(&c.forceAutoupdate, "force-autoupdate", false, "Always update to the current version.")
	f.BoolVar(&c.rebaseUntracked, "rebase-untracked", false, "Rebase untracked branches onto HEAD.")
	f.UintVar(&c.hookTimeout, "hook-timeout", project.DefaultHookTimeout, "Timeout in minutes for running the hooks operation.")
	f.UintVar(&c.fetchPkgsTimeout, "fetch-packages-timeout", project.DefaultPackageTimeout, "Timeout in minutes for fetching prebuilt packages using cipd.")
	f.BoolVar(&c.rebaseAll, "rebase-all", false, "Rebase all tracked branches. Also rebase all untracked branches if -rebase-untracked is passed")
	f.BoolVar(&c.rebaseCurrent, "rebase-current", false, "Deprecated. Implies -rebase-tracked. Would be removed in future.")
	f.BoolVar(&c.rebaseTracked, "rebase-tracked", false, "Rebase current tracked branches instead of fast-forwarding them.")
	f.BoolVar(&c.runHooks, "run-hooks", true, "Run hooks after updating sources.")
	f.BoolVar(&c.fetchPkgs, "fetch-packages", true, "Use cipd to fetch packages.")
	f.BoolVar(&c.overrideOptional, "override-optional", false, "Override existing optional attributes in the snapshot file with current jiri settings")
	f.Var(&c.packagesToSkip, "package-to-skip", "Skip fetching this package. Repeatable.")
	f.Var(&c.localManifestProjects, "local-manifest-project", "Import projects whose local manifests should be respected. Repeatable.")
}

func (c *updateCmd) Name() string     { return "update" }
func (c *updateCmd) Synopsis() string { return "Update all jiri projects" }
func (c *updateCmd) Usage() string {
	return `Updates all projects. The sequence in which the individual updates happen
guarantees that we end up with a consistent workspace. The set of projects
to update is described in the manifest.

Run "jiri help manifest" for details on manifests.

Usage:
  jiri update [flags] <file or url>

<file or url> points to snapshot to checkout.
`
}

func (c *updateCmd) Execute(ctx context.Context, f *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	return executeWrapper(ctx, c.run, c.topLevelFlags, f.Args())
}

func (c *updateCmd) run(ctx context.Context, args []string) error {
	checkout := jiri.CheckoutFromContext(ctx)
	// When operating inside a git worktree, redirect all operations to the
	// parent repository root so that 'jiri update' updates the parent root's
	// state rather than mutating checkouts inside the worktree.
	if checkout.WorktreeParentRoot != "" {
		log.Infof(ctx, "Running inside a worktree; "+
			"updating parent checkout state. To update checkouts "+
			"in this worktree, run 'jiri worktree sync'.")
		parentCheckout := *checkout
		parentCheckout.Root = checkout.WorktreeParentRoot
		parentCheckout.Cwd = checkout.WorktreeParentRoot
		parentCheckout.WorktreeParentRoot = ""
		checkout = &parentCheckout
		ctx = jiri.WithCheckout(ctx, checkout)
	}
	if len(args) > 1 {
		return jiri.UsageErrorf(ctx, "unexpected number of arguments")
	}

	if c.localManifest && len(c.localManifestProjects) != 0 {
		return jiri.UsageErrorf(ctx, "Please specify either -local-manifest or -local-manifest-project")
	}

	if c.attempts < 1 {
		return jiri.UsageErrorf(ctx, "Number of attempts should be >= 1")
	}
	checkout.Attempts = c.attempts

	if c.autoupdate {
		// Try to update Jiri itself.
		if err := retry.Function(ctx, func() error {
			return selfupdate.UpdateAndExecute(ctx, c.forceAutoupdate)
		}, "download jiri binary", retry.AttemptsOpt(checkout.Attempts)); err != nil {
			fmt.Fprintf(jiri.Stdout(ctx), "warning: automatic update failed: %v\n", err)
		}
	}
	if c.rebaseCurrent {
		log.Warningf(ctx, "c. -rebase-current has been deprecated, please use -rebase-tracked.\n\n")
		c.rebaseTracked = true
	}

	if len(args) > 0 {
		checkout.OverrideOptional = c.overrideOptional
		if err := project.CheckoutSnapshot(ctx, args[0], c.gc, c.runHooks, c.fetchPkgs, c.hookTimeout, c.fetchPkgsTimeout, c.packagesToSkip); err != nil {
			return err
		}
	} else {
		lastSnapshot := checkout.UpdateHistoryLatestLink()
		duration := time.Duration(0)
		if info, err := os.Stat(lastSnapshot); err == nil {
			duration = time.Since(info.ModTime())
			if duration < minExecutionTimingThreshold || duration > maxExecutionTimingThreshold {
				duration = time.Duration(0)
			}
		}

		// Hacky workaround to reduce redundancy while maintaining compatibility
		// with legacy manifest loading logic and minimizing developer workflow
		// disruption. Previously, localManifest was a boolean value set by the
		// -local-manifest flag. To extend functionality for using the local
		// manifests of import projects, we are passing a list of projects to
		// use the local manifest for.
		if c.localManifest && len(c.localManifestProjects) == 0 {
			defaultLocalManifestProjects, err := getDefaultLocalManifestProjects(ctx)
			if err != nil {
				return err
			}
			c.localManifestProjects = defaultLocalManifestProjects
		}

		err := project.UpdateUniverse(ctx, project.UpdateUniverseParams{
			GC:                    c.gc,
			RebaseTracked:         c.rebaseTracked,
			RebaseUntracked:       c.rebaseUntracked,
			RebaseAll:             c.rebaseAll,
			RunHooks:              c.runHooks,
			FetchPackages:         c.fetchPkgs,
			RunHookTimeout:        c.hookTimeout,
			FetchPackagesTimeout:  c.fetchPkgsTimeout,
			PackagesToSkip:        c.packagesToSkip,
			LocalManifestProjects: c.localManifestProjects,
		})
		if err != nil {
			return err
		}

		// Only track on successful update
		if duration.Nanoseconds() > 0 {
			jiri.AnalyticsSession(ctx).AddCommandExecutionTiming("update", duration)
		}
	}

	if jiri.Failures(ctx) != 0 {
		return fmt.Errorf("Project update completed with non-fatal errors")
	}

	if err := project.WriteUpdateHistoryLog(ctx); err != nil {
		log.Errorf(ctx, "Failed to save jiri logs: %v", err)
	}
	return nil
}
