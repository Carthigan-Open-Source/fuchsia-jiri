// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/subcommands"
	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cmdline"
	"go.fuchsia.dev/jiri/project"
)

type fetchPkgCmd struct {
	cmdBase
	fetchPkgTimeout uint
	outputDir       string
	outputDirSet    bool
	providerOpts    project.PrebuiltProviderOptions
}

func (c *fetchPkgCmd) Name() string { return "fetch-package" }
func (c *fetchPkgCmd) Synopsis() string {
	return "Ensure one or more CIPD prebuilt paths under prebuilt/ are fetched"
}
func (c *fetchPkgCmd) Usage() string {
	return `Ensure that the CIPD package(s) providing the given prebuilt path(s) are
downloaded and available in the checkout.

When on-demand packages are disabled (the current default) and -output-dir is
not set, this command validates its arguments and exits 0 immediately, assuming
that 'jiri update' has already downloaded all prebuilt packages.

When on-demand packages are enabled via JIRI_ON_DEMAND_PACKAGES=1 (see
b/566304584) or when -output-dir is specified, this command resolves the
enclosing package(s) from the Jiri manifest and materializes them into
prebuilt/ (or into -output-dir when specified).

When -output-dir <dir> is set, <dir> acts as a checkout-mirror root: each
requested <path> is materialized at <dir>/<path> (for example, fetching
'prebuilt/third_party/jq/linux-x64/bin/jq' with '-output-dir /tmp/stage'
materializes the package at '/tmp/stage/prebuilt/third_party/jq/linux-x64').
Packages marked materialize-in-source="false" require -output-dir.

Usage:
  jiri fetch-package [flags] <path> [<path>...]

<path> is a checkout-relative path under 'prebuilt/' (e.g.
'prebuilt/third_party/jq/linux-x64/bin/jq'), a '//prebuilt/...' path, or an
absolute path inside '<jiri-root>/prebuilt/'.
`
}

func (c *fetchPkgCmd) SetFlags(f *flag.FlagSet) {
	f.UintVar(&c.fetchPkgTimeout, "fetch-packages-timeout", project.DefaultPackageTimeout, "Timeout in minutes for fetching prebuilt packages.")
	f.StringVar(&c.outputDir, "output-dir", "", "Checkout-mirror root directory to materialize fetched package(s) into instead of the source tree (each <path> lands at <output-dir>/<path>).")
}

func (c *fetchPkgCmd) Execute(ctx context.Context, f *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	c.outputDirSet = false
	f.Visit(func(fl *flag.Flag) {
		if fl.Name == "output-dir" {
			c.outputDirSet = true
		}
	})
	return errToExitStatus(ctx, c.run(ctx, f.Args()))
}

func (c *fetchPkgCmd) run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("at least one prebuilt path is required")
	}

	var workingDir string
	if env := cmdline.EnvFromContext(ctx); env != nil {
		workingDir = env.WorkingDir
	}
	if workingDir == "" {
		workingDir, _ = os.Getwd()
	}

	root, err := resolveCheckoutRoot(workingDir, c.topLevelFlags)
	if err != nil {
		return err
	}

	normPaths := make([]string, 0, len(args))
	for _, arg := range args {
		norm, err := normalizePrebuiltPath(root, workingDir, arg)
		if err != nil {
			return err
		}
		normPaths = append(normPaths, norm)
	}

	outputDir := strings.TrimSpace(c.outputDir)
	if (c.outputDirSet || c.outputDir != "") && outputDir == "" {
		return fmt.Errorf("invalid output directory %q: path must not be empty", c.outputDir)
	}
	if outputDir != "" {
		if !filepath.IsAbs(outputDir) {
			if workingDir != "" {
				outputDir = filepath.Join(workingDir, outputDir)
			} else if absOut, err := filepath.Abs(outputDir); err == nil {
				outputDir = absOut
			}
		}
		outputDir = filepath.Clean(outputDir)
	}

	// Fast path: This command runs on the hot path of every `fx` subcommand
	// and build action that declares prebuilt dependencies. When -output-dir
	// is not set and on-demand packages are disabled (the current default),
	// return immediately after validating arguments without initializing
	// jiri.NewContext or parsing manifests.
	if outputDir == "" && !isOnDemandPackagesEnabled(ctx) {
		return nil
	}

	flags := c.topLevelFlags
	flags.Root = root
	if flags.Jobs == 0 {
		flags.Jobs = jiri.DefaultJobs
	}
	if flags.Color == "" {
		flags.Color = "auto"
	}
	if !flags.DebugVerbose && !flags.TraceVerbose {
		flags.QuietVerbose = true
		flags.ShowProgress = false
	}

	jiriCtx, err := jiri.NewContext(ctx, flags)
	if err != nil {
		return err
	}
	defer jiri.RunCleanup(jiriCtx)

	opts := c.providerOpts
	opts.OutputDir = outputDir
	return project.FetchPackagePaths(jiriCtx, normPaths, c.fetchPkgTimeout, opts)
}

func resolveCheckoutRoot(workingDir string, flags jiri.TopLevelFlags) (string, error) {
	if root := flags.Root; root != "" {
		if !filepath.IsAbs(root) {
			if workingDir != "" {
				root = filepath.Join(workingDir, root)
			} else if absRoot, err := filepath.Abs(root); err == nil {
				root = absRoot
			}
		}
		if resolved, err := filepath.EvalSymlinks(root); err == nil {
			return filepath.Clean(resolved), nil
		}
		return filepath.Clean(root), nil
	}

	if workingDir != "" {
		dir := workingDir
		if !filepath.IsAbs(dir) {
			if absDir, err := filepath.Abs(dir); err == nil {
				dir = absDir
			}
		}
		if root, ok := findRootFromDir(dir); ok {
			return root, nil
		}
		if resolved, err := filepath.EvalSymlinks(dir); err == nil && resolved != dir {
			if root, ok := findRootFromDir(resolved); ok {
				return root, nil
			}
		}
		return "", fmt.Errorf("cannot find %v", jiri.RootMetaDir)
	}

	return jiri.FindRoot(flags, nil)
}

func findRootFromDir(startDir string) (string, bool) {
	for cur := filepath.Clean(startDir); ; {
		if fi, err := os.Stat(filepath.Join(cur, jiri.RootMetaDir)); err == nil && fi.IsDir() {
			if resolved, err := filepath.EvalSymlinks(cur); err == nil {
				return filepath.Clean(resolved), true
			}
			return cur, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		cur = parent
	}
}

func isOnDemandPackagesEnabled(ctx context.Context) bool {
	val, err := strconv.ParseBool(strings.TrimSpace(jiri.EnvVars(ctx)["JIRI_ON_DEMAND_PACKAGES"]))
	return err == nil && val
}

// normalizePrebuiltPath validates that rawPath refers to a location inside the
// checkout's prebuilt/ directory and returns its cleaned checkout-relative path
// (e.g. "prebuilt/third_party/jq/linux-x64/bin/jq").
func normalizePrebuiltPath(root, cwd, rawPath string) (string, error) {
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
		rel, ok := relPathUnderPrebuilt(root, p)
		if !ok {
			return "", fmt.Errorf("invalid prebuilt path %q: path must be under prebuilt/", rawPath)
		}
		p = rel
	} else {
		cleaned := filepath.Clean(p)
		if !isUnderPrebuilt(cleaned) && cwd != "" && root != "" {
			if rel, ok := relPathUnderPrebuilt(root, filepath.Join(cwd, p)); ok {
				p = rel
			} else if evalCwd, err := filepath.EvalSymlinks(cwd); err == nil {
				if rel, ok := relPathUnderPrebuilt(root, filepath.Join(evalCwd, p)); ok {
					p = rel
				}
			}
		}
	}

	cleaned := filepath.Clean(p)
	if !isUnderPrebuilt(cleaned) {
		return "", fmt.Errorf("invalid prebuilt path %q: path must be under prebuilt/", rawPath)
	}
	return cleaned, nil
}

func isUnderPrebuilt(rel string) bool {
	prebuiltPrefix := "prebuilt" + string(filepath.Separator)
	return rel == "prebuilt" || strings.HasPrefix(rel, prebuiltPrefix)
}

func relPathUnderPrebuilt(root, absTarget string) (string, bool) {
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(absTarget)
	if rel, err := filepath.Rel(cleanRoot, cleanTarget); err == nil && isUnderPrebuilt(rel) {
		return rel, true
	}
	for dir := cleanTarget; ; {
		if resolvedDir, err := filepath.EvalSymlinks(dir); err == nil && filepath.Clean(resolvedDir) == cleanRoot {
			if rel, err := filepath.Rel(dir, cleanTarget); err == nil && isUnderPrebuilt(rel) {
				return rel, true
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", false
}
