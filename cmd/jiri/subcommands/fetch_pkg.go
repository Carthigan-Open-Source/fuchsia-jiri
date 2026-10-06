// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"context"
	"flag"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/google/subcommands"
	"go.fuchsia.dev/jiri"
)

type fetchPkgCmd struct {
	cmdBase
}

func (c *fetchPkgCmd) Name() string { return "fetch-package" }
func (c *fetchPkgCmd) Synopsis() string {
	return "Ensure one or more CIPD prebuilt paths under prebuilt/ are fetched"
}
func (c *fetchPkgCmd) Usage() string {
	return `Ensure that the CIPD package(s) providing the given prebuilt path(s) are
downloaded and available in the checkout.

When on-demand packages are disabled (the current default), this command
validates its arguments and exits 0 immediately, assuming that 'jiri update'
has already downloaded all prebuilt packages.

When on-demand packages are enabled (see b/566304584), this command will
request the package(s) from a running 'jiri proxy' daemon or download them
in-process if no proxy is running.

Usage:
  jiri fetch-package <path> [<path>...]

<path> is a checkout-relative path under 'prebuilt/' (e.g.
'prebuilt/third_party/jq/linux-x64/bin/jq'), a '//prebuilt/...' path, or an
absolute path inside '<jiri-root>/prebuilt/'.
`
}

func (c *fetchPkgCmd) SetFlags(f *flag.FlagSet) {}

func (c *fetchPkgCmd) Execute(ctx context.Context, f *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	return errToExitStatus(ctx, c.run(ctx, f.Args()))
}

func (c *fetchPkgCmd) run(_ context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("at least one prebuilt path is required")
	}

	var root string
	for _, arg := range args {
		if filepath.IsAbs(arg) && root == "" {
			var err error
			root, err = jiri.FindRoot(c.topLevelFlags, nil)
			if err != nil {
				return err
			}
		}
		if _, err := normalizePrebuiltPath(root, arg); err != nil {
			return err
		}
	}

	// NOTE(b/567114481): This command runs on the hot path of every `fx`
	// subcommand and build action that declares prebuilt dependencies.
	// Keep the early-return path when on-demand packages are disabled cheap
	// and silent on stdout (avoiding jiri.NewContext / analytics initialization,
	// manifest loading, or lockfile parsing).
	return nil
}

// normalizePrebuiltPath validates that rawPath refers to a location inside the
// checkout's prebuilt/ directory and returns its cleaned checkout-relative path
// (e.g. "prebuilt/third_party/jq/linux-x64/bin/jq").
func normalizePrebuiltPath(root, rawPath string) (string, error) {
	if strings.TrimSpace(rawPath) == "" {
		return "", fmt.Errorf("invalid prebuilt path %q: path must not be empty", rawPath)
	}

	p := rawPath
	if strings.HasPrefix(p, "//prebuilt/") || p == "//prebuilt" {
		p = strings.TrimPrefix(p, "//")
	} else if filepath.IsAbs(p) {
		if root == "" {
			return "", fmt.Errorf("invalid prebuilt path %q: cannot resolve absolute path without jiri root", rawPath)
		}
		rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(p))
		if err != nil {
			return "", fmt.Errorf("invalid prebuilt path %q: %w", rawPath, err)
		}
		p = rel
	}

	cleaned := filepath.Clean(p)
	prebuiltPrefix := "prebuilt" + string(filepath.Separator)
	if cleaned != "prebuilt" && !strings.HasPrefix(cleaned, prebuiltPrefix) {
		return "", fmt.Errorf("invalid prebuilt path %q: path must be under prebuilt/", rawPath)
	}
	return cleaned, nil
}
