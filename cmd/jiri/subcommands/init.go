// Copyright 2016 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"context"
	"crypto/rand"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/google/subcommands"
	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/analytics_util"
)

const (
	optionalAttrsNotSet = "[ATTRIBUTES_NOT_SET]"
)

type initCmd struct {
	cmdBase

	cache             string
	dissociate        bool
	shared            bool
	showAnalyticsData bool
	analyticsOpt      string
	rewriteSsoToHttps string
	ssoCookie         string
	keepGitHooks      string
	enableLockfile    string
	lockfileName      string
	prebuiltJSON      string
	optionalAttrs     string
	partial           bool
	partialFilter     string
	partialSkip       arrayFlag
	offloadPackfiles  bool
	cipdParanoid      string
	cipdMaxThreads    int
	packageCache      string
	packageCachePath  string
	excludeDirs       arrayFlag
}

func (c *initCmd) Name() string     { return "init" }
func (c *initCmd) Synopsis() string { return "Create a new jiri root" }
func (c *initCmd) Usage() string {
	return `The "init" command creates new jiri "root" - basically a [root]/.jiri_root
directory and template files.

Running "init" in existing jiri [root] is safe.

Usage:
  jiri init [flags] [directory]

If you provide a directory, the command is run inside it. If this directory
does not exists, it will be created.
`
}

func (c *initCmd) SetFlags(f *flag.FlagSet) {
	f.StringVar(&c.cache, "cache", "", "Jiri cache directory.")
	f.BoolVar(&c.shared, "shared", false, "[DEPRECATED] All caches are shared.")
	f.BoolVar(&c.dissociate, "dissociate", false, "Dissociate the git cache after a clone or fetch.")
	f.BoolVar(&c.showAnalyticsData, "show-analytics-data", false, "Show analytics data that jiri collect when you opt-in and exits.")
	f.StringVar(&c.analyticsOpt, "analytics-opt", "", "Opt in/out of analytics collection. Takes true/false")
	f.StringVar(&c.rewriteSsoToHttps, "rewrite-sso-to-https", "", "Rewrites sso fetches, clones, etc to https. Takes true/false.")
	f.StringVar(&c.ssoCookie, "sso-cookie-path", "", "Path to master SSO cookie file.")
	f.StringVar(&c.keepGitHooks, "keep-git-hooks", "", "Whether to keep current git hooks in '.git/hooks' when doing 'jiri update'. Takes true/false.")
	f.StringVar(&c.enableLockfile, "enable-lockfile", "", "Enable lockfile enforcement")
	f.StringVar(&c.lockfileName, "lockfile-name", "", "Set up filename of lockfile")
	f.StringVar(&c.prebuiltJSON, "prebuilt-json", "", "Set up filename for prebuilt json file")
	// Empty string is not used as default value for optionalAttrs as we
	// use empty string to clear existing saved attributes.
	f.StringVar(&c.optionalAttrs, "fetch-optional", optionalAttrsNotSet, "Set up attributes of optional projects and packages that should be fetched by jiri.")
	f.BoolVar(&c.partial, "partial", false, "[DEPRECATED] Whether to use a partial checkout. Use -partial-filter instead.")
	f.StringVar(&c.partialFilter, "partial-filter", "", "Filter spec passed directly to git clone --filter.")
	f.Var(&c.partialSkip, "skip-partial", "Skip using partial checkouts for these remotes.")
	f.BoolVar(&c.offloadPackfiles, "offload-packfiles", true, "Whether to use a CDN for packfiles if available.")
	f.StringVar(&c.cipdParanoid, "cipd-paranoid-mode", "", "Whether to use paranoid mode in cipd.")
	// Default (0) causes CIPD to use as many threads as there are CPUs.
	f.IntVar(&c.cipdMaxThreads, "cipd-max-threads", 0, "Number of threads to use for unpacking CIPD packages. If zero, uses all CPUs.")
	f.StringVar(&c.packageCache, "package-cache", "", "Enable package cache. Takes true/false. Defaults to true if unset.")
	f.StringVar(&c.packageCachePath, "package-cache-path", "", "Jiri package cache directory.")
	f.Var(&c.excludeDirs, "exclude-dirs", "Directories to skip when searching for local projects (Default: out).")
}

func (c *initCmd) Execute(ctx context.Context, f *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	return errToExitStatus(ctx, c.run(ctx, f.Args()))
}

func (c *initCmd) run(_ context.Context, args []string) error {
	if len(args) > 1 {
		return fmt.Errorf("wrong number of arguments")
	}

	if c.showAnalyticsData {
		fmt.Printf("%s\n", analytics_util.CollectedData)
		return nil
	}

	var dir string
	var err error
	if len(args) == 1 {
		dir, err = filepath.Abs(args[0])
		if err != nil {
			return err
		}
		if _, err := os.Stat(dir); err != nil {
			if !os.IsNotExist(err) {
				return err
			}
			if err := os.Mkdir(dir, 0755); err != nil {
				return err
			}
		}
	} else if c.topLevelFlags.Root != "" {
		dir = c.topLevelFlags.Root
	} else {
		dir, err = os.Getwd()
		if err != nil {
			return err
		}
	}

	d := filepath.Join(dir, jiri.RootMetaDir)
	if _, err := os.Stat(d); err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		if err := os.Mkdir(d, 0755); err != nil {
			return err
		}
	}

	if c.cache != "" {
		cache, err := filepath.Abs(c.cache)
		if err != nil {
			return err
		}
		if _, err := os.Stat(cache); os.IsNotExist(err) {
			if err := os.MkdirAll(cache, 0755); err != nil {
				return err
			}
		}
	}

	config := &jiri.Config{}
	configPath := filepath.Join(d, jiri.ConfigFile)
	if _, err := os.Stat(configPath); err == nil {
		config, err = jiri.ConfigFromFile(configPath)
		if err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	if c.cache != "" {
		config.CachePath = c.cache
	}

	if c.dissociate {
		config.Dissociate = true
	}

	if c.keepGitHooks != "" {
		if val, err := strconv.ParseBool(c.keepGitHooks); err != nil {
			return fmt.Errorf("'keep-git-hooks' should be true or false")
		} else {
			config.KeepGitHooks = val
		}
	}

	if c.rewriteSsoToHttps != "" {
		if val, err := strconv.ParseBool(c.rewriteSsoToHttps); err != nil {
			return fmt.Errorf("'rewrite-sso-to-https' should be true or false")
		} else {
			config.RewriteSsoToHttps = val
		}
	}

	if c.optionalAttrs != optionalAttrsNotSet {
		config.FetchingAttrs = c.optionalAttrs
	}

	if c.partial {
		if c.partialFilter != "" {
			return fmt.Errorf("cannot set both -partial and -partial-filter")
		}

		c.partialFilter = "blob:none"
	}

	if c.partialFilter != "" {
		config.PartialFilter = c.partialFilter
	}

	for _, r := range c.partialSkip {
		config.PartialSkip = append(config.PartialSkip, r)
	}

	if c.offloadPackfiles {
		config.OffloadPackfiles = c.offloadPackfiles
	}

	if c.ssoCookie != "" {
		config.SsoCookiePath = c.ssoCookie
	}

	if c.lockfileName != "" {
		config.LockfileName = c.lockfileName
	}

	if c.prebuiltJSON != "" {
		config.PrebuiltJSON = c.prebuiltJSON
	}

	if c.enableLockfile != "" {
		if _, err := strconv.ParseBool(c.enableLockfile); err != nil {
			return fmt.Errorf("'enable-lockfile' should be true or false")
		}
		config.LockfileEnabled = c.enableLockfile
	}

	if c.cipdParanoid != "" {
		if _, err := strconv.ParseBool(c.cipdParanoid); err != nil {
			return fmt.Errorf("'cipd-paranoid-mode' should be true or false")
		}
		config.CipdParanoidMode = c.cipdParanoid
	}

	config.CipdMaxThreads = c.cipdMaxThreads

	if c.analyticsOpt != "" {
		if val, err := strconv.ParseBool(c.analyticsOpt); err != nil {
			return fmt.Errorf("'analytics-opt' should be true or false")
		} else {
			if val {
				config.AnalyticsOptIn = "yes"
				config.AnalyticsVersion = analytics_util.Version

				bytes := make([]byte, 16)
				_, err = io.ReadFull(rand.Reader, bytes)
				if err != nil {
					return err
				}
				bytes[6] = (bytes[6] & 0x0f) | 0x40
				bytes[8] = (bytes[8] & 0x3f) | 0x80

				config.AnalyticsUserId = fmt.Sprintf("%x-%x-%x-%x-%x", bytes[0:4], bytes[4:6], bytes[6:8], bytes[8:10], bytes[10:])
			} else {
				config.AnalyticsOptIn = "no"
				config.AnalyticsVersion = ""
				config.AnalyticsUserId = ""
			}
		}
	}

	if len(c.excludeDirs) != 0 {
		config.ExcludeDirs = []string{}
	}

	for _, r := range c.excludeDirs {
		config.ExcludeDirs = append(config.ExcludeDirs, r)
	}

	if c.packageCache != "" {
		val, err := strconv.ParseBool(c.packageCache)
		if err != nil {
			return fmt.Errorf("'package-cache' should be true or false")
		}
		config.PackageCacheEnabled = &val
	}

	if c.packageCachePath != "" {
		packageCachePath, err := filepath.Abs(c.packageCachePath)
		if err != nil {
			return err
		}
		if _, err := os.Stat(packageCachePath); os.IsNotExist(err) {
			if err := os.MkdirAll(packageCachePath, 0755); err != nil {
				return err
			}
		}
		config.PackageCachePath = packageCachePath
	} else {
		config.PackageCachePath = ""
	}

	if err := config.Write(configPath); err != nil {
		return err
	}
	// TODO(phosek): also create an empty manifest

	return nil
}
