// Copyright 2015 The Vanadium Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package jiri provides utilities used by the jiri tool and related tools.
package jiri

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"go.fuchsia.dev/jiri/analytics_util"
	"go.fuchsia.dev/jiri/cmdline"
	"go.fuchsia.dev/jiri/color"
	"go.fuchsia.dev/jiri/log"
	"go.fuchsia.dev/jiri/timing"
)

const (
	AttrsJSON          = "attributes.json"
	RootMetaDir        = ".jiri_root"
	ProjectMetaDir     = "jiri"
	ConfigFile         = "config"
	DefaultCacheSubdir = "cache"
	ProjectMetaFile    = "metadata.v2"
	ProjectConfigFile  = "config"
	JiriManifestFile   = ".jiri_manifest"

	// PreservePathEnv is the name of the environment variable that, when set to a
	// non-empty value, causes jiri tools to use the existing PATH variable,
	// rather than mutating it.
	PreservePathEnv = "JIRI_PRESERVE_PATH"
)

// Config represents jiri global config
type Config struct {
	CachePath         string `xml:"cache>path,omitempty"`
	CipdParanoidMode  string `xml:"cipd_paranoid_mode,omitempty"`
	CipdMaxThreads    int    `xml:"cipd_max_threads,omitempty"`
	Dissociate        bool   `xml:"cache>dissociate,omitempty"`
	Shared            bool   `xml:"cache>shared,omitempty"`
	RewriteSsoToHttps bool   `xml:"rewriteSsoToHttps,omitempty"`
	SsoCookiePath     string `xml:"SsoCookiePath,omitempty"`
	LockfileEnabled   string `xml:"lockfile>enabled,omitempty"`
	LockfileName      string `xml:"lockfile>name,omitempty"`
	PrebuiltJSON      string `xml:"prebuilt>JSON,omitempty"`
	FetchingAttrs     string `xml:"fetchingAttrs,omitempty"`
	AnalyticsOptIn    string `xml:"analytics>optin,omitempty"`
	AnalyticsUserId   string `xml:"analytics>userId,omitempty"`
	// Deprecated: Partial is deprecated, use PartialFilter instead.
	Partial          bool     `xml:"partial,omitempty"`
	PartialFilter    string   `xml:"partialFilter,omitempty"`
	PartialSkip      []string `xml:"partialSkip,omitempty"`
	OffloadPackfiles bool     `xml:"offloadPackfiles,omitempty"`
	// version user has opted-in to
	AnalyticsVersion string   `xml:"analytics>version,omitempty"`
	KeepGitHooks     bool     `xml:"keepGitHooks,omitempty"`
	ExcludeDirs      []string `xml:"excludeDirs,omitempty"`
	// WorktreeParentRoot is the path to the root directory of the parent main checkout.
	// Only set when this environment is a Git worktree.
	WorktreeParentRoot string `xml:"worktree>parent_root,omitempty"`
	// WorktreeCurrentUpdateID is the parent's current update history ID (snapshot hash)
	// at the time this worktree was last synchronized.
	WorktreeCurrentUpdateID string `xml:"worktree>parent_update_id,omitempty"`
	// PackageCacheEnabled indicates whether the CIPD package cache is enabled.
	// Uses a pointer so nil distinguishes an unconfigured setting (which defaults
	// to true) from an explicitly configured false (*PackageCacheEnabled == false).
	PackageCacheEnabled *bool  `xml:"package_cache>enabled,omitempty"`
	PackageCachePath    string `xml:"package_cache>path,omitempty"`

	XMLName struct{} `xml:"config"`
}

func (c *Config) Write(filename string) error {
	if c.CachePath != "" {
		var err error
		c.CachePath, err = cleanPath(c.CachePath)
		if err != nil {
			return err
		}
	}
	if c.PackageCachePath != "" {
		var err error
		c.PackageCachePath, err = cleanPath(c.PackageCachePath)
		if err != nil {
			return err
		}
	}
	data, err := xml.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filename, data, 0644)
}

func ConfigFromFile(filename string) (*Config, error) {
	bytes, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	c := new(Config)
	if err := xml.Unmarshal(bytes, c); err != nil {
		return nil, err
	}
	return c, nil
}

func GitGetConfig(key string) (string, error) {
	cmd := exec.Command("git", "config", "--get", key)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	config := strings.Split(string(out), "\n")[0]
	return config, nil
}

// Checkout describes the jiri checkout that a command operates on: its root
// directory, its configuration, and options that affect how projects in it are
// synced.
//
// Code receives a Checkout through a context.Context; see WithCheckout and
// CheckoutFromContext.
type Checkout struct {
	Root                    string
	Cwd                     string
	config                  *Config
	Cache                   string
	CipdParanoidMode        bool
	CipdMaxThreads          int
	Dissociate              bool
	Shared                  bool
	Jobs                    uint
	KeepGitHooks            bool
	RewriteSsoToHttps       bool
	LockfileEnabled         bool
	LockfileName            string
	OffloadPackfiles        bool
	SsoCookiePath           string
	PartialFilter           string
	PartialSkip             []string
	PrebuiltJSON            string
	FetchingAttrs           string
	UsingSnapshot           bool
	OverrideOptional        bool
	IgnoreLockConflicts     bool
	Attempts                uint
	ExcludeDirs             []string
	PackageCacheEnabled     bool
	WorktreeParentRoot      string
	WorktreeCurrentUpdateID string
}

func (c *Checkout) PartialCloneFilter(remote string) string {
	if c.PartialFilter != "" {
		for _, r := range c.PartialSkip {
			if remote == r {
				return ""
			}
		}
		return c.PartialFilter
	}
	return ""
}

type TopLevelFlags struct {
	Root               string
	Jobs               uint
	Color              string
	QuietVerbose       bool
	DebugVerbose       bool
	TraceVerbose       bool
	ShowProgress       bool
	ProgressWindowSize uint
	TimeLogThreshold   time.Duration
	DumpTiming         bool
	TimeFile           string
}

func (t *TopLevelFlags) SetFlags(f *flag.FlagSet) {
	f.StringVar(&t.Root, "root", "", "Jiri root directory")
	f.UintVar(&t.Jobs, "j", DefaultJobs, "Number of jobs (commands) to run simultaneously")
	f.StringVar(&t.Color, "color", "auto", "Use color to format output. Values can be always, never and auto")
	f.BoolVar(&t.ShowProgress, "show-progress", true, "Show progress.")
	f.UintVar(&t.ProgressWindowSize, "progress-window", 5, "Number of progress messages to show simultaneously. Should be between 1 and 10")
	f.DurationVar(&t.TimeLogThreshold, "time-log-threshold", time.Second*10, "Log time taken by operations if more than the passed value (eg 5s). This only works with -v and -vv.")
	f.BoolVar(&t.QuietVerbose, "quiet", false, "Only print user actionable messages")
	f.BoolVar(&t.QuietVerbose, "q", false, "Same as -quiet")
	f.BoolVar(&t.DebugVerbose, "v", false, "Print debug level output")
	f.BoolVar(&t.TraceVerbose, "vv", false, "Print trace level output")
	f.BoolVar(&t.DumpTiming, "time", false, "Dump timing information to stderr before exiting the program.")
	f.StringVar(&t.TimeFile, "timefile", "", "File to dump timing information to, if not stderr.")
}

var DefaultJobs = uint(runtime.NumCPU() * 2)

func init() {
	// Cap jobs at 50 to avoid flooding Gerrit with too many requests
	if DefaultJobs > 50 {
		DefaultJobs = 50
	}
}

func newCheckout(ctx context.Context, flags TopLevelFlags, requiresRoot bool) (*Checkout, error) {
	env := cmdlineEnv(ctx)
	if flags.Jobs == 0 {
		return nil, fmt.Errorf("No of concurrent jobs should be more than zero")
	}

	var root string
	if requiresRoot {
		var err error
		root, err = FindRoot(flags, env.Timer)
		if err != nil {
			return nil, err
		}
	}

	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}

	c := &Checkout{
		Cwd:                 cwd,
		Root:                root,
		Jobs:                flags.Jobs,
		Attempts:            1,
		PackageCacheEnabled: true,
		config:              &Config{},
	}

	if root != "" {
		configPath := filepath.Join(c.RootMetaDir(), ConfigFile)
		if _, err := os.Stat(configPath); err == nil {
			c.config, err = ConfigFromFile(configPath)
			if err != nil {
				return nil, err
			}
		} else if os.IsNotExist(err) {
			c.config = &Config{}
		} else {
			return nil, err
		}
		if c.config != nil {
			c.KeepGitHooks = c.config.KeepGitHooks
			c.RewriteSsoToHttps = c.config.RewriteSsoToHttps
			c.SsoCookiePath = c.config.SsoCookiePath

			if c.config.LockfileEnabled == "" {
				c.LockfileEnabled = true
			} else {
				if val, err := strconv.ParseBool(c.config.LockfileEnabled); err != nil {
					return nil, fmt.Errorf("'config>lockfile>enable' flag should be true or false")
				} else {
					c.LockfileEnabled = val
				}
			}
			if c.config.CipdParanoidMode == "" {
				c.CipdParanoidMode = true
			} else {
				if val, err := strconv.ParseBool(c.config.CipdParanoidMode); err != nil {
					return nil, fmt.Errorf("'config>cipd_paranoid_mode' flag should be true or false")
				} else {
					c.CipdParanoidMode = val
				}
			}
			c.CipdMaxThreads = c.config.CipdMaxThreads
			c.LockfileName = c.config.LockfileName
			c.PrebuiltJSON = c.config.PrebuiltJSON
			c.FetchingAttrs = c.config.FetchingAttrs
			if c.LockfileName == "" {
				c.LockfileName = "jiri.lock"
			}
			if c.PrebuiltJSON == "" {
				c.PrebuiltJSON = "prebuilt.json"
			}
			c.Shared = c.config.Shared
			if c.config.Partial {
				if c.config.PartialFilter == "" || c.config.PartialFilter == "blob:none" {
					c.PartialFilter = "blob:none"
				} else {
					return nil, fmt.Errorf("'config>partial' flag has been deprecated, use 'config>partialFilter' instead")
				}
			} else {
				c.PartialFilter = c.config.PartialFilter
			}
			c.PartialSkip = c.config.PartialSkip
			c.OffloadPackfiles = c.config.OffloadPackfiles
			c.Dissociate = c.config.Dissociate
			c.ExcludeDirs = c.config.ExcludeDirs
			if len(c.ExcludeDirs) == 0 && c.ExcludeDirs == nil {
				c.ExcludeDirs = append(c.ExcludeDirs, "out")
				c.ExcludeDirs = append(c.ExcludeDirs, "prebuilt")
			}
			c.WorktreeParentRoot = c.config.WorktreeParentRoot
			c.WorktreeCurrentUpdateID = c.config.WorktreeCurrentUpdateID
			if c.config.PackageCacheEnabled != nil {
				c.PackageCacheEnabled = *c.config.PackageCacheEnabled
			}
		}
		c.Cache, err = findCache(c.config)
		if err != nil {
			return nil, err
		}
		setupAnalytics(ctx, c, env)
	}
	AddCleanup(ctx, func() {
		// When an error interrupts program execution, there may be lingering progress messages.
		// During cleanup, call the DisableProgress function to clear them in case they are present.
		log.FromContext(ctx).DisableProgress()
	})
	return c, nil
}

func cleanPath(path string) (string, error) {
	result, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("EvalSymlinks(%v) failed: %v", path, err)
	}
	if !filepath.IsAbs(result) {
		return "", fmt.Errorf("%v isn't an absolute path", result)
	}
	return filepath.Clean(result), nil
}

func findCache(config *Config) (string, error) {
	// Use flag variable if set.
	if config != nil && config.CachePath != "" {
		return cleanPath(config.CachePath)
	}

	return "", nil
}

func FindRoot(flags TopLevelFlags, timer *timing.Timer) (string, error) {
	if timer != nil {
		timer.Push("find .jiri_root")
		defer timer.Pop()
	}

	if flags.Root != "" {
		return cleanPath(flags.Root)
	}

	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}

	path, err := filepath.Abs(wd)
	if err != nil {
		return "", err
	}

	paths := []string{path}
	for i := len(path) - 1; i >= 0; i-- {
		if os.IsPathSeparator(path[i]) {
			path = path[:i]
			if path == "" {
				path = "/"
			}
			paths = append(paths, path)
		}
	}

	for _, path := range paths {
		fi, err := os.Stat(filepath.Join(path, RootMetaDir))
		if err == nil && fi.IsDir() {
			return cleanPath(path)
		}
	}

	return "", fmt.Errorf("cannot find %v", RootMetaDir)
}

// RootMetaDir returns the path to the root metadata directory.
func (c *Checkout) RootMetaDir() string {
	return filepath.Join(c.Root, RootMetaDir)
}

// CIPDPath returns the path to directory containing cipd.
func (c *Checkout) CIPDPath() string {
	return filepath.Join(c.RootMetaDir(), "bin", "cipd")
}

// JiriManifestFile returns the path to the .jiri_manifest file.
func (c *Checkout) JiriManifestFile() string {
	return filepath.Join(c.Root, JiriManifestFile)
}

// BinDir returns the path to the bin directory.
func (c *Checkout) BinDir() string {
	return filepath.Join(c.RootMetaDir(), "bin")
}

// ScriptsDir returns the path to the scripts directory.
func (c *Checkout) ScriptsDir() string {
	return filepath.Join(c.RootMetaDir(), "scripts")
}

// SwapDir returns the path to the swap directory. This is used
// to stage moves of direcories that may be moving into subdirectories
// of themselves or to handle unnesting of repositories.
//
// We use a directory in `.jiri_root` to prevent the complexities of an
// arbitrary $TMPDIR which can cross mountpoints/filesystems.
func (c *Checkout) SwapDir() string {
	return filepath.Join(c.RootMetaDir(), "swap")
}

// UpdateHistoryDir returns the path to the update history directory.
func (c *Checkout) UpdateHistoryDir() string {
	return filepath.Join(c.RootMetaDir(), "update_history")
}

// UpdateHistoryLatestLink returns the path to a hard link that points to the
// latest update in the update history directory.
func (c *Checkout) UpdateHistoryLatestLink() string {
	return filepath.Join(c.UpdateHistoryDir(), "latest")
}

// UpdateHistorySecondLatestLink returns the path to a hard link that points to
// the second latest update in the update history directory.
func (c *Checkout) UpdateHistorySecondLatestLink() string {
	return filepath.Join(c.UpdateHistoryDir(), "second-latest")
}

// UpdateHistoryLogDir returns the path to the update history directory.
func (c *Checkout) UpdateHistoryLogDir() string {
	return filepath.Join(c.RootMetaDir(), "update_history_log")
}

// UpdateHistoryLogLatestLink returns the path to a symlink that points to the
// latest update in the update history directory.
func (c *Checkout) UpdateHistoryLogLatestLink() string {
	return filepath.Join(c.UpdateHistoryLogDir(), "latest")
}

// UpdateHistoryLogSecondLatestLink returns the path to a symlink that points to
// the second latest update in the update history directory.
func (c *Checkout) UpdateHistoryLogSecondLatestLink() string {
	return filepath.Join(c.UpdateHistoryLogDir(), "second-latest")
}

func setupAnalytics(ctx context.Context, c *Checkout, env *cmdline.Env) {
	enabledAnalytics := false
	var userID string
	analyticsCommandMsg := fmt.Sprintf("To check what data we collect run: %s\n"+
		"To opt-in run: %s\n"+
		"To opt-out run: %s",
		color.FromContext(ctx).Yellow("jiri init -show-analytics-data"),
		color.FromContext(ctx).Yellow("jiri init -analytics-opt=true %q", c.Root),
		color.FromContext(ctx).Yellow("jiri init -analytics-opt=false %q", c.Root))
	if c.config == nil || c.config.AnalyticsOptIn == "" {
		log.Warningf(ctx, "Please opt in or out of analytics collection. You will receive this warning until an option is selected.\n%s\n\n", analyticsCommandMsg)
	} else if c.config.AnalyticsOptIn == "yes" {
		if c.config.AnalyticsUserId == "" || c.config.AnalyticsVersion == "" {
			log.Warningf(ctx, "Please opt in or out of analytics collection. You will receive this warning until an option is selected.\n%s\n\n", analyticsCommandMsg)
		} else if c.config.AnalyticsVersion != analytics_util.Version {
			log.Warningf(ctx, "You have opted in for old version of data collection. Please opt in/out again\n%s\n\n", analyticsCommandMsg)
		} else {
			userID = c.config.AnalyticsUserId
			enabledAnalytics = true
		}
	}
	as := analytics_util.NewAnalyticsSession(enabledAnalytics, "UA-101128147-1", userID)
	setAnalyticsSession(ctx, as)
	id := as.AddCommand(env.CommandName, env.CommandFlags)

	AddCleanup(ctx, func() {
		if enabledAnalytics {
			log.Tracef(ctx, "Finalizing analytics session")
		}
		as.Done(id)
		as.SendAllAndWaitToFinish()
	})
}

// PackageCacheDir returns the path to the unified package cache directory.
func (c *Checkout) PackageCacheDir() string {
	if c.config != nil && c.config.PackageCachePath != "" {
		return c.config.PackageCachePath
	}
	if c.IsWorktree() {
		return filepath.Join(c.WorktreeParentRoot, RootMetaDir, "packages")
	}
	return filepath.Join(c.Root, RootMetaDir, "packages")
}

func GetParentUpdateID(parentRoot string) (string, error) {
	parentLatest := filepath.Join(parentRoot, RootMetaDir, "update_history", "latest")
	data, err := os.ReadFile(parentLatest)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:]), nil
}

// WorktreeSynced returns true if this worktree is synced with its parent.
// It returns false if it is not a worktree, if the parent's update history cannot
// be read, or if the parent has been updated since the last sync.
func (c *Checkout) WorktreeSynced() bool {
	if !c.IsWorktree() {
		return false
	}
	currentParentID, err := GetParentUpdateID(c.WorktreeParentRoot)
	if err != nil || currentParentID == "" {
		return false
	}
	return c.WorktreeCurrentUpdateID == currentParentID
}

// IsWorktree returns true if the environment is a Git worktree.
func (c *Checkout) IsWorktree() bool {
	return c.WorktreeParentRoot != ""
}
