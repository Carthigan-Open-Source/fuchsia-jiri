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
	"slices"
	"strconv"
	"strings"
	"time"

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

	// DefaultPrebuiltProvider is the default backend provider for prebuilt packages.
	DefaultPrebuiltProvider = "cipd"

	// DefaultPrebuiltTTLRefresh is the default maximum age of a workspace prebuilt
	// .jiri_cache_hash stamp before jiri re-verifies and refreshes blob TTLs in
	// RBE CAS (7 days, safely inside RBE's 14-30 day blob retention).
	DefaultPrebuiltTTLRefresh = 7 * 24 * time.Hour

	// NoDelegateSubcommandsEnv is the name of the environment variable that,
	// when set to a non-empty value, disables subcommand delegation configured in
	// .jiri_root/config.
	NoDelegateSubcommandsEnv = "JIRI_NO_DELEGATE_SUBCOMMANDS"
)

// DelegatedCommand maps a jiri subcommand name to an external command string.
type DelegatedCommand struct {
	Name        string `xml:"name,attr"`
	Destination string `xml:"destination,attr"`
}

// Config represents jiri global config
type Config struct {
	CachePath         string `xml:"cache>path,omitempty"`
	CipdParanoidMode  string `xml:"cipd_paranoid_mode,omitempty"`
	CipdMaxThreads    int    `xml:"cipd_max_threads,omitempty"`
	Dissociate        bool   `xml:"cache>dissociate,omitempty"`
	Shared            bool   `xml:"cache>shared,omitempty"`
	RewriteSsoToHttps bool   `xml:"rewriteSsoToHttps,omitempty"`
	LockfileEnabled   string `xml:"lockfile>enabled,omitempty"`
	LockfileName      string `xml:"lockfile>name,omitempty"`
	PrebuiltJSON      string `xml:"prebuilt>JSON,omitempty"`
	FetchingAttrs     string `xml:"fetchingAttrs,omitempty"`
	// Deprecated: Partial is deprecated, use PartialFilter instead.
	Partial          bool     `xml:"partial,omitempty"`
	PartialFilter    string   `xml:"partialFilter,omitempty"`
	PartialSkip      []string `xml:"partialSkip,omitempty"`
	OffloadPackfiles bool     `xml:"offloadPackfiles,omitempty"`
	KeepGitHooks     bool     `xml:"keepGitHooks,omitempty"`
	ExcludeDirs      []string `xml:"excludeDirs,omitempty"`
	// WorktreeParentRoot is the path to the root directory of the parent main checkout.
	// Only set when this environment is a Git worktree.
	WorktreeParentRoot string `xml:"worktree>parent_root,omitempty"`
	// WorktreeCurrentUpdateID is the parent's current update history ID (snapshot hash)
	// at the time this worktree was last synchronized.
	WorktreeCurrentUpdateID string `xml:"worktree>parent_update_id,omitempty"`
	PackageCachePath        string `xml:"package_cache>path,omitempty"`
	// WorktreesDir is the directory where tools such as `fx worktree` keep
	// worktrees of this checkout. A relative path is relative to the checkout
	// root. Empty means .jiri_root/worktrees.
	WorktreesDir string `xml:"worktrees_dir,omitempty"`
	// PrebuiltProvider selects the backend provider for prebuilt packages
	// ("cipd" or "rbe-casfs").
	PrebuiltProvider string `xml:"prebuilt_provider,omitempty"`
	// PrebuiltTTLRefresh is the duration string (e.g. "168h") after which a cached
	// RBE prebuilt stamp triggers a FindMissingBlobs TTL refresh check.
	PrebuiltTTLRefresh string `xml:"prebuilt_ttl_refresh,omitempty"`
	// RBEInstance is the REAPI v2 instance name used when prebuilt_provider is "rbe-casfs".
	RBEInstance string `xml:"rbe_instance,omitempty"`
	// RBEService is the REAPI v2 gRPC service address used when prebuilt_provider is "rbe-casfs".
	RBEService string `xml:"rbe_service,omitempty"`
	// ABFSCacheDir is the path to the local ABFS cacheman directory containing
	// http.socket, socket, and blobs/.
	ABFSCacheDir string `xml:"abfs_cache_dir,omitempty"`

	// DelegatedCommands specifies jiri subcommands that should be delegated to an
	// external tool (e.g. delegating "update" to "fuchsia-workspace sync").
	DelegatedCommands []DelegatedCommand `xml:"delegated_commands>command,omitempty"`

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

// DelegatedDestination returns the configured destination command for subcmd, if any.
func (c *Config) DelegatedDestination(subcmd string) (string, bool) {
	if c == nil {
		return "", false
	}
	for _, dc := range c.DelegatedCommands {
		if dc.Name == subcmd && strings.TrimSpace(dc.Destination) != "" {
			return strings.TrimSpace(dc.Destination), true
		}
	}
	return "", false
}

func GitGetConfig(key string) (string, error) {
	cmd := exec.Command("git", "config", "--get", key)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	config, _, _ := strings.Cut(string(out), "\n")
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
	PartialFilter           string
	PartialSkip             []string
	PrebuiltJSON            string
	FetchingAttrs           string
	UsingSnapshot           bool
	OverrideOptional        bool
	IgnoreLockConflicts     bool
	Attempts                uint
	ExcludeDirs             []string
	WorktreeParentRoot      string
	WorktreeCurrentUpdateID string
	PrebuiltProvider        string
	PrebuiltTTLRefresh      time.Duration
	RBEInstance             string
	RBEService              string
	ABFSCacheDir            string
}

func (c *Checkout) PartialCloneFilter(remote string) string {
	if c.PartialFilter != "" {
		if slices.Contains(c.PartialSkip, remote) {
			return ""
		}
		return c.PartialFilter
	}
	return ""
}

type TopLevelFlags struct {
	Root                  string
	Jobs                  uint
	Color                 string
	QuietVerbose          bool
	DebugVerbose          bool
	TraceVerbose          bool
	ShowProgress          bool
	ProgressWindowSize    uint
	TimeLogThreshold      time.Duration
	DumpTiming            bool
	TimeFile              string
	NoDelegateSubcommands bool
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
	f.BoolVar(&t.NoDelegateSubcommands, "no-delegate-subcommands", false, "Do not delegate subcommands configured in .jiri_root/config.")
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

	var workingDir string
	var timer *timing.Timer
	if env != nil {
		workingDir = env.WorkingDir
		timer = env.Timer
	}

	var root string
	if requiresRoot {
		var err error
		root, err = findRoot(flags, workingDir, timer)
		if err != nil {
			return nil, err
		}
	}

	var cwd string
	var err error
	if workingDir != "" {
		cwd, err = cleanPath(workingDir)
		if err != nil {
			cwd = filepath.Clean(workingDir)
		}
	} else {
		cwd, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}

	c := &Checkout{
		Cwd:                cwd,
		Root:               root,
		Jobs:               flags.Jobs,
		Attempts:           1,
		PrebuiltProvider:   DefaultPrebuiltProvider,
		PrebuiltTTLRefresh: DefaultPrebuiltTTLRefresh,
		config:             &Config{},
	}

	if root != "" {
		configPath := filepath.Join(c.RootMetaDir(), ConfigFile)
		var cfg *Config
		if _, err := os.Stat(configPath); err == nil {
			cfg, err = ConfigFromFile(configPath)
			if err != nil {
				return nil, err
			}
		} else if os.IsNotExist(err) {
			cfg = &Config{}
		} else {
			return nil, err
		}
		c.WorktreeParentRoot = cfg.WorktreeParentRoot
		c.WorktreeCurrentUpdateID = cfg.WorktreeCurrentUpdateID
		cfg.InheritParentPrebuilt(c.WorktreeParentRoot)
		if err := c.ApplyConfig(cfg); err != nil {
			return nil, err
		}
	}
	AddCleanup(ctx, func() {
		// When an error interrupts program execution, there may be lingering progress messages.
		// During cleanup, call the DisableProgress function to clear them in case they are present.
		log.FromContext(ctx).DisableProgress()
	})
	return c, nil
}

// InheritParentPrebuilt overlays non-empty prebuilt provider settings from
// <parentRoot>/.jiri_root/config so worktrees track parent provider changes
// even before WorktreeSync runs.
func (c *Config) InheritParentPrebuilt(parentRoot string) {
	if c == nil || parentRoot == "" {
		return
	}
	parentCfgPath := filepath.Join(parentRoot, RootMetaDir, ConfigFile)
	parentCfg, err := ConfigFromFile(parentCfgPath)
	if err != nil || parentCfg == nil {
		return
	}
	if parentCfg.PrebuiltProvider != "" {
		c.PrebuiltProvider = parentCfg.PrebuiltProvider
	}
	if parentCfg.PrebuiltTTLRefresh != "" {
		c.PrebuiltTTLRefresh = parentCfg.PrebuiltTTLRefresh
	}
	if parentCfg.RBEInstance != "" {
		c.RBEInstance = parentCfg.RBEInstance
	}
	if parentCfg.RBEService != "" {
		c.RBEService = parentCfg.RBEService
	}
	if parentCfg.ABFSCacheDir != "" {
		c.ABFSCacheDir = parentCfg.ABFSCacheDir
	}
}

// ApplyConfig applies global checkout settings from cfg onto c without
// modifying c's worktree identity fields.
func (c *Checkout) ApplyConfig(cfg *Config) error {
	if cfg == nil {
		return nil
	}
	lockfileEnabled := true
	if cfg.LockfileEnabled != "" {
		val, err := strconv.ParseBool(cfg.LockfileEnabled)
		if err != nil {
			return fmt.Errorf("'config>lockfile>enable' flag should be true or false")
		}
		lockfileEnabled = val
	}
	cipdParanoidMode := true
	if cfg.CipdParanoidMode != "" {
		val, err := strconv.ParseBool(cfg.CipdParanoidMode)
		if err != nil {
			return fmt.Errorf("'config>cipd_paranoid_mode' flag should be true or false")
		}
		cipdParanoidMode = val
	}
	partialFilter := cfg.PartialFilter
	if cfg.Partial {
		if cfg.PartialFilter == "" || cfg.PartialFilter == "blob:none" {
			partialFilter = "blob:none"
		} else {
			return fmt.Errorf("'config>partial' flag has been deprecated, use 'config>partialFilter' instead")
		}
	}
	prebuiltTTLRefresh := DefaultPrebuiltTTLRefresh
	if cfg.PrebuiltTTLRefresh != "" {
		ttl, err := time.ParseDuration(cfg.PrebuiltTTLRefresh)
		if err != nil || ttl <= 0 {
			return fmt.Errorf("'config>prebuilt_ttl_refresh' should be a positive duration: %v", err)
		}
		prebuiltTTLRefresh = ttl
	}
	cache, err := findCache(cfg)
	if err != nil {
		return err
	}

	cfgCopy := *cfg
	cfgCopy.PartialSkip = slices.Clone(cfg.PartialSkip)
	cfgCopy.ExcludeDirs = slices.Clone(cfg.ExcludeDirs)
	cfgCopy.DelegatedCommands = slices.Clone(cfg.DelegatedCommands)
	cfgCopy.WorktreeParentRoot = c.WorktreeParentRoot
	cfgCopy.WorktreeCurrentUpdateID = c.WorktreeCurrentUpdateID
	c.config = &cfgCopy

	c.KeepGitHooks = cfg.KeepGitHooks
	c.RewriteSsoToHttps = cfg.RewriteSsoToHttps
	c.LockfileEnabled = lockfileEnabled
	c.CipdParanoidMode = cipdParanoidMode
	c.CipdMaxThreads = cfg.CipdMaxThreads
	c.LockfileName = cfg.LockfileName
	if c.LockfileName == "" {
		c.LockfileName = "jiri.lock"
	}
	c.PrebuiltJSON = cfg.PrebuiltJSON
	if c.PrebuiltJSON == "" {
		c.PrebuiltJSON = "prebuilt.json"
	}
	c.FetchingAttrs = cfg.FetchingAttrs
	c.Shared = cfg.Shared
	c.PartialFilter = partialFilter
	c.PartialSkip = slices.Clone(cfg.PartialSkip)
	c.OffloadPackfiles = cfg.OffloadPackfiles
	c.Dissociate = cfg.Dissociate
	c.ExcludeDirs = slices.Clone(cfg.ExcludeDirs)
	if len(c.ExcludeDirs) == 0 && cfg.ExcludeDirs == nil {
		c.ExcludeDirs = []string{"out", "prebuilt"}
	}
	c.PrebuiltProvider = cfg.PrebuiltProvider
	if c.PrebuiltProvider == "" {
		c.PrebuiltProvider = DefaultPrebuiltProvider
	}
	c.PrebuiltTTLRefresh = prebuiltTTLRefresh
	c.RBEInstance = cfg.RBEInstance
	c.RBEService = cfg.RBEService
	c.ABFSCacheDir = cfg.ABFSCacheDir
	c.Cache = cache
	return nil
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
	return findRoot(flags, "", timer)
}

func findRoot(flags TopLevelFlags, workingDir string, timer *timing.Timer) (string, error) {
	if timer != nil {
		timer.Push("find .jiri_root")
		defer timer.Pop()
	}

	if flags.Root != "" {
		return cleanPath(flags.Root)
	}

	wd := workingDir
	if wd == "" {
		var err error
		wd, err = os.Getwd()
		if err != nil {
			return "", err
		}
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

// DefaultWorktreesDir is the default worktrees directory, relative to the
// checkout root.
var DefaultWorktreesDir = filepath.Join(RootMetaDir, "worktrees")

// WorktreesDir returns the absolute path of the directory where tools such as
// `fx worktree` keep worktrees of the main checkout, as configured with
// `jiri init -worktrees-dir`. In a worktree, it returns the main checkout's
// setting.
func (c *Checkout) WorktreesDir() string {
	root := c.Root
	config := c.config
	if c.IsWorktree() {
		// The worktree's config is a copy of the main checkout's from when the
		// worktree was created, so read the main checkout's current one.
		root = c.WorktreeParentRoot
		config, _ = ConfigFromFile(filepath.Join(root, RootMetaDir, ConfigFile))
	}
	dir := DefaultWorktreesDir
	if config != nil && config.WorktreesDir != "" {
		dir = config.WorktreesDir
	}
	if filepath.IsAbs(dir) {
		return filepath.Clean(dir)
	}
	return filepath.Join(root, dir)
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
