// Copyright 2018 The Fuchsia Authors. All rights reserved.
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

type fetchPkgsCmd struct {
	cmdBase

	localManifest         bool
	fetchPkgsTimeout      uint
	attempts              uint
	skipLocalProjects     bool
	packagesToSkip        arrayFlag
	localManifestProjects arrayFlag
}

func (c *fetchPkgsCmd) Name() string { return "fetch-packages" }
func (c *fetchPkgsCmd) Synopsis() string {
	return "Fetch cipd packages using JIRI_HEAD version manifest"
}
func (c *fetchPkgsCmd) Usage() string {
	return `Fetch cipd packages using local manifest JIRI_HEAD version if -local-manifest flag is
false, otherwise it fetches cipd packages using current manifest checkout version.

Usage:
  jiri fetch-packages [flags]
`
}

func (c *fetchPkgsCmd) SetFlags(f *flag.FlagSet) {
	f.BoolVar(&c.localManifest, "local-manifest", false, "Use local checked out manifest.")
	f.UintVar(&c.fetchPkgsTimeout, "fetch-packages-timeout", project.DefaultPackageTimeout, "Timeout in minutes for fetching prebuilt packages using cipd.")
	f.UintVar(&c.attempts, "attempts", 1, "Number of attempts before failing.")
	f.BoolVar(&c.skipLocalProjects, "skip-local-projects", false, "Skip checking local project state.")
	f.Var(&c.packagesToSkip, "package-to-skip", "Skip fetching this package. Repeatable.")
	f.Var(&c.localManifestProjects, "local-manifest-project", "Import projects whose local manifests should be respected. Repeatable.")
}

func (c *fetchPkgsCmd) Execute(ctx context.Context, f *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	return executeWrapper(ctx, c.run, c.topLevelFlags, f.Args())
}

func (c *fetchPkgsCmd) run(ctx context.Context, args []string) (err error) {
	checkout := jiri.CheckoutFromContext(ctx)
	localProjects := project.Projects{}
	if !c.skipLocalProjects {
		localProjects, err = project.LocalProjects(ctx, project.FastScan)
		if err != nil {
			return err
		}
	}
	if c.attempts < 1 {
		return jiri.UsageErrorf(ctx, "Number of attempts should be >= 1")
	}
	checkout.Attempts = c.attempts

	// Get pkgs.
	var pkgs project.Packages
	if c.localManifest && len(c.localManifestProjects) == 0 {
		c.localManifestProjects, err = getDefaultLocalManifestProjects(ctx)
		if err != nil {
			return err
		}
	}
	_, _, pkgs, err = project.LoadManifestFile(ctx, checkout.JiriManifestFile(), localProjects, c.localManifestProjects)
	if err != nil {
		return err
	}
	if err := project.FilterOptionalProjectsPackages(ctx, checkout.FetchingAttrs, nil, pkgs); err != nil {
		return err
	}

	project.FilterPackagesByName(ctx, pkgs, c.packagesToSkip)
	if len(pkgs) > 0 {
		return project.FetchPackages(ctx, pkgs, c.fetchPkgsTimeout)
	}
	return nil
}
