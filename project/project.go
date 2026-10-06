// Copyright 2015 The Vanadium Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cipd"
	"go.fuchsia.dev/jiri/color"
	"go.fuchsia.dev/jiri/gitutil"
	"go.fuchsia.dev/jiri/log"
	"go.fuchsia.dev/jiri/retry"
	"golang.org/x/sync/errgroup"
)

var (
	errVersionMismatch    = errors.New("snapshot file version mismatch")
	httpsRe               = regexp.MustCompile("^https://(.*?)\\.googlesource\\.com/(.*)")
	ssoRe                 = regexp.MustCompile("^sso://(.*?)/")
	sha1Re                = regexp.MustCompile("^[0-9a-f]{40}$")
	DefaultHookTimeout    = uint(5)  // DefaultHookTimeout is the time in minutes to wait for a hook to timeout.
	DefaultPackageTimeout = uint(20) // DefaultPackageTimeout is the time in minutes to wait for cipd fetching packages.
)

const (
	JiriProject     = "release.go.jiri"
	JiriName        = "jiri"
	JiriPackage     = "go.fuchsia.dev/jiri"
	ManifestVersion = "1.1"
)

// Project represents a jiri project.
type Project struct {
	// Name is the project name.
	Name string `xml:"name,attr,omitempty"`
	// Path is the path used to store the project locally. Project
	// manifest uses paths that are relative to the root directory.
	// When a manifest is parsed (e.g. in RemoteProjects), the program
	// logic converts the relative paths to an absolute paths, using
	// the current root as a prefix.
	Path string `xml:"path,attr,omitempty"`
	// Remote is the project remote.
	Remote string `xml:"remote,attr,omitempty"`
	// RemoteBranch is the name of the remote branch to track.
	RemoteBranch string `xml:"remotebranch,attr,omitempty"`
	// Revision is the revision the project should be advanced to during "jiri
	// update".  If Revision is set, RemoteBranch will be ignored.  If Revision
	// is not set, "HEAD" is used as the default.
	Revision string `xml:"revision,attr,omitempty"`
	// HistoryDepth is the depth flag passed to git clone and git fetch
	// commands. It is used to limit downloading large histories for large
	// projects.
	HistoryDepth int `xml:"historydepth,attr,omitempty"`
	// GerritHost is the gerrit host where project CLs will be sent.
	GerritHost string `xml:"gerrithost,attr,omitempty"`
	// GitHooks is a directory containing git hooks that will be installed for
	// this project.
	GitHooks string `xml:"githooks,attr,omitempty"`

	// Attributes is a list of attributes for a project separated by comma.
	// The project will not be fetched by default when attributes are present.
	Attributes string `xml:"attributes,attr,omitempty"`

	// GitAttributes is a list comma-separated attributes for a project,
	// which will be helpful to group projects with similar purposes together.
	// It will be used for .gitattributes file generation.
	GitAttributes string `xml:"git_attributes,attr,omitempty"`

	// Flag defines the content that should be written to a file when
	// this project is successfully fetched.
	Flag string `xml:"flag,attr,omitempty"`

	XMLName struct{} `xml:"project"`

	// This is used to store computed key. This is useful when remote and
	// local projects are same but have different name or remote
	ComputedKey ProjectKey `xml:"-"`

	// This stores the local configuration file for the project
	LocalConfig LocalConfig `xml:"-"`

	// ComputedAttributes stores computed attributes object
	// which is easier to perform matching and comparing.
	ComputedAttributes attributes `xml:"-"`

	// ManifestPath stores the absolute path of the manifest.
	ManifestPath string `xml:"-"`

	// ImportedBy is the name of the <import> that pulls in this project.
	ImportedBy string `xml:"-"`
}

// ProjectsByPath implements the Sort interface. It sorts Projects by
// the Path field.
type ProjectsByPath []Project

func (projects ProjectsByPath) Len() int {
	return len(projects)
}

func (projects ProjectsByPath) Swap(i, j int) {
	projects[i], projects[j] = projects[j], projects[i]
}

func (projects ProjectsByPath) Less(i, j int) bool {
	return projects[i].Path+string(filepath.Separator) < projects[j].Path+string(filepath.Separator)
}

// ProjectKey is a map key for a project.
type ProjectKey struct {
	name   string
	remote string
}

func (k ProjectKey) Less(other ProjectKey) bool {
	if k.name < other.name {
		return true
	}
	if k.remote < other.remote {
		return true
	}
	return false
}

func (k ProjectKey) String() string {
	return strings.Join([]string{k.name, k.remote}, KeySeparator)
}

func ProjectKeyFromString(s string) (ProjectKey, bool) {
	parts := strings.SplitN(s, KeySeparator, 2)
	if len(parts) != 2 {
		return ProjectKey{}, false
	}
	return MakeProjectKey(parts[0], parts[1]), true
}

// MakeProjectKey returns the project key, given the project name and normalized remote.
func MakeProjectKey(name, remote string) ProjectKey {
	return ProjectKey{name: name, remote: rewriteAndNormalizeRemote(remote)}
}

// KeySeparator is a reserved string used in ProjectKeys and HookKeys.
// It cannot occur in Project or Hook names.
const KeySeparator = "="

// ProjectKeys is a slice of ProjectKeys implementing the Sort interface.
type ProjectKeys []ProjectKey

func (pks ProjectKeys) Len() int           { return len(pks) }
func (pks ProjectKeys) Less(i, j int) bool { return pks[i].Less(pks[j]) }
func (pks ProjectKeys) Swap(i, j int)      { pks[i], pks[j] = pks[j], pks[i] }

// ProjectFromFile returns a project parsed from the contents of filename,
// with defaults filled in and all paths absolute.
func ProjectFromFile(ctx context.Context, filename string) (*Project, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, fmtError(err)
	}

	p := new(Project)
	if err := xml.Unmarshal(data, p); err != nil {
		return nil, err
	}
	if err := p.fillDefaults(); err != nil {
		return nil, err
	}
	p.absolutizePaths(checkout.Root)
	return p, nil
}

// ToFile writes the project p to a file with the given filename, with defaults
// unfilled and all paths relative to the jiri root.
func (p Project) ToFile(ctx context.Context, filename string) error {
	checkout := jiri.CheckoutFromContext(ctx)
	if err := p.unfillDefaults(); err != nil {
		return err
	}
	// Replace absolute paths with relative paths to make it possible to move
	// the root directory locally.
	if err := p.relativizePaths(checkout.Root); err != nil {
		return err
	}
	data, err := xml.Marshal(p)
	if err != nil {
		return fmt.Errorf("project xml.Marshal failed: %v", err)
	}
	// Same logic as Manifest.ToBytes, to make the output more compact.
	data = bytes.Replace(data, endProjectSoloBytes, endElemSoloBytes, -1)
	if !bytes.HasSuffix(data, newlineBytes) {
		data = append(data, '\n')
	}
	return SafeWriteFile(ctx, filename, data)
}

// absolutizePaths makes all relative paths absolute by prepending basepath.
func (p *Project) absolutizePaths(basepath string) {
	if p.Path != "" && !filepath.IsAbs(p.Path) {
		p.Path = filepath.Join(basepath, p.Path)
	}
	if p.GitHooks != "" && !filepath.IsAbs(p.GitHooks) {
		p.GitHooks = filepath.Join(basepath, p.GitHooks)
	}
}

// relativizePaths makes all absolute paths relative to basepath.
func (p *Project) relativizePaths(basepath string) error {
	if filepath.IsAbs(p.Path) {
		relPath, err := filepath.Rel(basepath, p.Path)
		if err != nil {
			return err
		}
		p.Path = relPath
	}
	if filepath.IsAbs(p.GitHooks) {
		relGitHooks, err := filepath.Rel(basepath, p.GitHooks)
		if err != nil {
			return err
		}
		p.GitHooks = relGitHooks
	}
	return nil
}

func (p *Project) AbsoluteGitDir(ctx context.Context) (string, error) {
	scm := gitutil.New(ctx, gitutil.RootDirOpt(p.Path))
	return scm.AbsoluteGitDir(ctx)
}

func (p *Project) CommonGitDir(ctx context.Context) (string, error) {
	scm := gitutil.New(ctx, gitutil.RootDirOpt(p.Path))
	return scm.CommonGitDir(ctx)
}

// Key returns the unique ProjectKey for the project.
func (p Project) Key() ProjectKey {
	if p.ComputedKey == (ProjectKey{}) {
		p.ComputedKey = MakeProjectKey(p.Name, p.Remote)
	}
	return p.ComputedKey
}

func (p *Project) fillDefaults() error {
	if p.Revision == "" {
		p.Revision = "HEAD"
	}
	return p.validate()
}

func (p *Project) unfillDefaults() error {
	if p.Revision == "HEAD" {
		p.Revision = ""
	}
	return p.validate()
}

func (p *Project) validate() error {
	if strings.Contains(p.Name, KeySeparator) {
		return fmt.Errorf("bad project: name cannot contain %q: %+v", KeySeparator, *p)
	}
	return nil
}

func (p *Project) update(other *Project) {
	if other.Path != "" {
		p.Path = other.Path
	}
	if other.RemoteBranch != "" {
		p.RemoteBranch = other.RemoteBranch
	}
	if other.Revision != "" {
		p.Revision = other.Revision
	}
	if other.HistoryDepth != 0 {
		p.HistoryDepth = other.HistoryDepth
	}
	if other.GerritHost != "" {
		p.GerritHost = other.GerritHost
	}
	if other.GitHooks != "" {
		p.GitHooks = other.GitHooks
	}
	if other.Flag != "" {
		p.Flag = other.Flag
	}
}

// WriteProjectFlags write flag files into project directory using in "flag"
// attribute from projects.
func WriteProjectFlags(ctx context.Context, projects Projects) error {
	checkout := jiri.CheckoutFromContext(ctx)
	// The flag attribute has a format of $FILE_NAME|$FLAG_SUCCESSFUL|$FLAG_FAILED
	// When a package is successfully downloaded, jiri will write $FLAG_SUCCESSFUL
	// to $FILE_NAME. If the package is not downloaded due to access reasons,
	// jiri will write $FLAG_FAILED to $FILE_NAME.
	// '|' is a forbidden symbol in Windows path, which is unlikely
	// to be used by path.

	// Unlike WritePackageFlags that writes the failure flags when the package was
	// not fetched due to permission issues, this function will not write failure
	// flags, as unfetchable projects are considered as errors.
	flagMap := make(map[string]string)
	fill := func(file, flag string) error {
		if v, ok := flagMap[file]; ok {
			if v != flag {
				return fmt.Errorf("encountered conflicting flags for file %q: %q conflicts with %q", file, v, flag)
			}
		} else {
			flagMap[file] = flag
		}
		return nil
	}

	for _, v := range projects {
		if v.Flag == "" {
			continue
		}
		fields := strings.Split(v.Flag, "|")
		if len(fields) != 3 {
			return fmt.Errorf("unknown project flag format found in project %+v", v)
		}
		if err := fill(fields[0], fields[1]); err != nil {
			return err
		}
	}

	var writeErrorBuf bytes.Buffer
	for k, v := range flagMap {
		flagPath := filepath.Join(checkout.Root, k)
		if err := SafeWriteFile(ctx, flagPath, []byte(v)); err != nil {
			writeErrorBuf.WriteString(fmt.Sprintf("write project flag %q to file %q failed: %v\n", v, k, err))
		}
	}
	if writeErrorBuf.Len() > 0 {
		return errors.New(writeErrorBuf.String())
	}
	return nil
}

type attributes map[string]bool

// newAttributes will create a new attributes object
// which is used in Project and Package objects.
func newAttributes(attrs string) attributes {
	retMap := make(attributes)
	attrs = strings.TrimPrefix(attrs, "+")
	for _, v := range strings.Split(attrs, ",") {
		key := strings.TrimSpace(v)
		if key != "" {
			retMap[key] = true
		}
	}
	return retMap
}

func (m attributes) IsEmpty() bool {
	return len(m) == 0
}

func (m attributes) Add(other attributes) {
	for k := range other {
		if _, ok := m[k]; !ok {
			m[k] = true
		}
	}
}

func (m attributes) Match(other attributes) bool {
	for k := range other {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

func (m attributes) String() string {
	attrs := make([]string, 0)
	var buf bytes.Buffer
	for k := range m {
		attrs = append(attrs, k)
	}
	sort.Strings(attrs)
	first := true
	for _, v := range attrs {
		if !first {
			buf.WriteString(",")
		}
		buf.WriteString(v)
		first = false
	}
	return buf.String()
}

// ProjectLock describes locked version information for a jiri managed project.
type ProjectLock struct {
	Remote   string `json:"repository_url"`
	Name     string `json:"name"`
	Revision string `json:"revision"`
}

// ProjectLockKey defines the key used in ProjectLocks type
type ProjectLockKey struct {
	name   string
	remote string
}

func (k ProjectLockKey) String() string {
	return strings.Join([]string{k.name, k.remote}, KeySeparator)
}

// ProjectLocks type is a map wrapper over ProjectLock for faster look up.
type ProjectLocks map[ProjectLockKey]ProjectLock

func (p ProjectLock) Key() ProjectLockKey {
	return ProjectLockKey{name: p.Name, remote: p.Remote}
}

// PackageLock describes locked version information for a jiri managed package.
type PackageLock struct {
	PackageName string `json:"package"`
	LocalPath   string `json:"path,omitempty"`
	VersionTag  string `json:"version"`
	InstanceID  string `json:"instance_id"`
	Attributes  string `json:"attributes,omitempty"`
}

// PackageLockKey defines the key used in PackageLocks type
type PackageLockKey struct {
	packageName string
	versionTag  string
}

func MakePackageLockKey(packageName string, versionTag string) PackageLockKey {
	return PackageLockKey{packageName: packageName, versionTag: versionTag}
}

// PackageLocks type is map wrapper over PackageLock for faster look up
type PackageLocks map[PackageLockKey]PackageLock

func (p PackageLock) Key() PackageLockKey {
	return MakePackageLockKey(p.PackageName, p.VersionTag)
}

// LockEqual determines whether current PackageLock has same version and
// instance id with PackageLock O.
func (p PackageLock) LockEqual(other PackageLock) bool {
	return (p.PackageName == other.PackageName &&
		p.VersionTag == other.VersionTag &&
		p.InstanceID == other.InstanceID)
}

// ResolveConfig interface provides the configuration
// for jiri resolve command.
type ResolveConfig interface {
	AllowFloatingRefs() bool
	LockFilePath() string
	LocalManifestProjects() []string
	EnablePackageLock() bool
	EnableProjectLock() bool
	HostnameAllowList() []string
	FullResolve() bool
}

// LockFile represents the structure of the lock file.
type LockFile struct {
	Version  string        `json:"version"`
	Projects []ProjectLock `json:"projects,omitempty"`
	Packages []PackageLock `json:"packages,omitempty"`
}

// UnmarshalLockEntries unmarshals project locks and package locks from
// jsonData.
func UnmarshalLockEntries(jsonData []byte) (ProjectLocks, PackageLocks, string, error) {
	projectLocks := make(ProjectLocks)
	pkgLocks := make(PackageLocks)
	var entries []map[string]string
	var version string

	// Attempt to unmarshal as new format
	var lockfile LockFile
	if err := json.Unmarshal(jsonData, &lockfile); err == nil {
		version = lockfile.Version
		for _, p := range lockfile.Projects {
			if v, ok := projectLocks[p.Key()]; ok {
				if v != p {
					return nil, nil, "", fmt.Errorf("package %q has more than 1 revision lock %q, %q", p.Remote, v.Revision, p.Revision)
				}
			}
			projectLocks[p.Key()] = p
		}
		for _, p := range lockfile.Packages {
			if v, ok := pkgLocks[p.Key()]; ok {
				// HACK: allow the same package to be pinned to the same version
				// at two different paths by only checking equality of the
				// InstanceID instead of the entire structs.
				//
				// A better way to do this would be to include the `LocalPath`
				// in the inputs to the PackageLock key, but that would require
				// adding `path` fields to all existing lockfiles.
				if v.InstanceID != p.InstanceID {
					return nil, nil, "", fmt.Errorf("package %q has more than 1 version lock %q, %q", p.PackageName, v.InstanceID, p.InstanceID)
				}
			}
			pkgLocks[p.Key()] = p
		}
		return projectLocks, pkgLocks, version, nil
	}

	// Attempt to unmarshal as old format
	if err := json.Unmarshal(jsonData, &entries); err == nil {
		version = "0.0"
	} else {
		return nil, nil, "", fmt.Errorf("invalid lock file format: failed to unmarshal as LockFile or list: %v", err)
	}

	for _, entry := range entries {
		if pkgName, ok := entry["package"]; ok {
			pkgLock := PackageLock{
				PackageName: pkgName,
				VersionTag:  entry["version"],
				InstanceID:  entry["instance_id"],
				LocalPath:   entry["path"],
				Attributes:  entry["attributes"],
			}
			if v, ok := pkgLocks[pkgLock.Key()]; ok {
				// HACK: allow the same package to be pinned to the same version
				// at two different paths by only checking equality of the
				// InstanceID instead of the entire structs.
				//
				// A better way to do this would be to include the `LocalPath`
				// in the inputs to the PackageLock key, but that would require
				// adding `path` fields to all existing lockfiles.
				if v.InstanceID != pkgLock.InstanceID {
					return nil, nil, "", fmt.Errorf("package %q has more than 1 version lock %q, %q", pkgName, v.InstanceID, pkgLock.InstanceID)
				}
			}
			pkgLocks[pkgLock.Key()] = pkgLock
		} else if repoURL, ok := entry["repository_url"]; ok {
			projectLock := ProjectLock{
				Remote:   repoURL,
				Name:     entry["name"],
				Revision: entry["revision"],
			}
			if v, ok := projectLocks[projectLock.Key()]; ok {
				if v != projectLock {
					return nil, nil, "", fmt.Errorf("project %q has more than 1 revision lock %q, %q", repoURL, v.Revision, projectLock.Revision)
				}
			}
			projectLocks[projectLock.Key()] = projectLock
		}
		// Ignore unknown lockfile entries without raising an error
	}
	return projectLocks, pkgLocks, version, nil
}

// MarshalLockEntries marshals project locks and package locks into
// json format data.
func MarshalLockEntries(projectLocks ProjectLocks, pkgLocks PackageLocks, version string) ([]byte, error) {
	entries := make([]any, len(projectLocks)+len(pkgLocks))
	projEntries := make([]ProjectLock, len(projectLocks))
	pkgEntries := make([]PackageLock, len(pkgLocks))

	i := 0
	for _, v := range projectLocks {
		projEntries[i] = v
		i++
	}
	sort.Slice(projEntries, func(i, j int) bool {
		if projEntries[i].Remote == projEntries[j].Remote {
			return projEntries[i].Name < projEntries[j].Name
		}
		return projEntries[i].Remote < projEntries[j].Remote
	})

	i = 0
	for _, v := range pkgLocks {
		pkgEntries[i] = v
		i++
	}
	sort.Slice(pkgEntries, func(i, j int) bool {
		if pkgEntries[i].PackageName != pkgEntries[j].PackageName {
			return pkgEntries[i].PackageName < pkgEntries[j].PackageName
		}
		if pkgEntries[i].LocalPath != pkgEntries[j].LocalPath {
			return pkgEntries[i].LocalPath < pkgEntries[j].LocalPath
		}
		return pkgEntries[i].VersionTag < pkgEntries[j].VersionTag
	})

	i = 0
	for _, v := range projEntries {
		entries[i] = v
		i++
	}
	for _, v := range pkgEntries {
		entries[i] = v
		i++
	}

	var jsonData []byte
	var err error
	if version == "0.0" {
		jsonData, err = json.MarshalIndent(&entries, "", "    ")
	} else {
		lock := LockFile{
			Version:  version,
			Projects: projEntries,
			Packages: pkgEntries,
		}
		jsonData, err = json.MarshalIndent(&lock, "", "    ")
	}

	if err != nil {
		return nil, err
	}
	return jsonData, nil
}

// overrideProject performs override on project if matching override declaration is found
// in manifest. It will return the original project if no suitable match is found.
func overrideProject(project Project, projectOverrides map[string]Project, importOverrides map[string]Import) (Project, error) {
	key := project.Key().String()
	if remoteOverride, ok := importOverrides[key]; ok {
		project.Revision = remoteOverride.Revision
		if _, ok := projectOverrides[key]; ok {
			// It's not allowed to have both import override and project override
			// on same project.
			return project, fmt.Errorf("detected both import and project overrides on project \"%s:%s\", which is not allowed", project.Name, project.Remote)
		}
	} else if projectOverride, ok := projectOverrides[key]; ok {
		project.update(&projectOverride)
	}
	return project, nil
}

// overrideImport performs override on remote import if matching override declaration is found
// in manifest. It will return the original remote import if no suitable match is found
func overrideImport(remote Import, projectOverrides map[string]Project, importOverrides map[string]Import) (Import, error) {
	key := remote.ProjectKey().String()
	if _, ok := projectOverrides[key]; ok {
		return remote, fmt.Errorf("project override \"%s:%s\" cannot be used to override an import", remote.Name, remote.Remote)
	}
	if importOverride, ok := importOverrides[key]; ok {
		remote.update(&importOverride)
	}
	return remote, nil
}

func cacheDirPathFromRemote(ctx context.Context, remote string) (string, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	if checkout.Cache != "" {
		url, err := url.Parse(remote)
		if err != nil {
			return "", err
		}
		dirname := url.Host + strings.Replace(strings.Replace(url.Path, "-", "--", -1), "/", "-", -1)
		referenceDir := filepath.Join(checkout.Cache, dirname)
		if checkout.PartialCloneFilter(remote) != "" {
			referenceDir = filepath.Join(checkout.Cache, "partial", dirname)
		}
		return referenceDir, nil
	}
	return "", nil
}

// CacheDirPath returns a generated path to a directory that can be used as a reference repo
// for the given project.
func (p *Project) CacheDirPath(ctx context.Context) (string, error) {
	return cacheDirPathFromRemote(ctx, p.Remote)
}

func (p *Project) writeJiriRevisionFiles(ctx context.Context) error {
	scm := gitutil.New(ctx, gitutil.RootDirOpt(p.Path))
	head := "refs/remotes/origin/main"
	if p.Revision != "" && p.Revision != "HEAD" {
		head = p.Revision
	} else if p.RemoteBranch != "" {
		head = "refs/remotes/origin/" + p.RemoteBranch
	}
	head, err := scm.CurrentRevisionForRef(ctx, head)
	if err != nil {
		return fmt.Errorf("Cannot find revision for ref %q for project %s(%s): %s", head, p.Name, p.Path, err)
	}

	for _, ref := range []string{
		"JIRI_HEAD",
		// Also create refs/remotes/jiri/head, creating a fake "jiri" remote
		// with a fake "head" branch. Unlike JIRI_HEAD, which is a pseudo ref,
		// this is a real ref that can be tracked by jj.
		// TODO(olivernewman): Consider eventually deprecating JIRI_HEAD
		// entirely in favor of this. In the meantime we keep them in sync.
		"refs/remotes/jiri/head",
	} {
		if err := scm.UpdateRef(ctx, ref, head); err != nil {
			return err
		}
	}

	gitDir, err := scm.AbsoluteGitDir(ctx)
	if err != nil {
		return err
	}

	// Jiri used to write a JIRI_LAST_BASE file but it was removed as it was not
	// needed. This is a best-effort attempt at cleaning up old JIRI_LAST_BASE
	// files to avoid leaving confusing stale entries around in people's
	// checkouts.
	// TODO(olivernewman): Delete this logic after 2027-02-01.
	lastBaseFile := filepath.Join(gitDir, "JIRI_LAST_BASE")
	if err := os.Remove(lastBaseFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to clean up JIRI_LAST_BASE file: %w", err)
	}

	return nil
}

func (p *Project) setDefaultConfigs(ctx context.Context) error {
	configs := map[string]string{
		// Jiri handles installing all necessary dependencies. No project should
		// ever have submodules enabled, even if the user has submodule
		// recursion or fetch recursion enabled globally.
		"submodule.recurse":       "false",
		"fetch.recurseSubmodules": "false",
	}
	scm := gitutil.New(ctx, gitutil.RootDirOpt(p.Path))
	for k, v := range configs {
		if err := scm.ConfigSetIfNeeded(ctx, k, v); err != nil {
			return err
		}
	}
	return nil
}

func (p *Project) setupDefaultPushTarget(ctx context.Context) error {
	if p.GerritHost == "" {
		// Skip projects w/o gerrit host
		return nil
	}
	scm := gitutil.New(ctx, gitutil.RootDirOpt(p.Path))
	defaultPushRefSpec := "HEAD:refs/for/main"
	if err := scm.ConfigSetIfNeeded(ctx, "remote.origin.push", defaultPushRefSpec); err != nil {
		return fmt.Errorf("not able to set remote.origin.push for project %s(%s) due to error: %v", p.Name, p.Path, err)
	}
	if err := scm.Config(ctx, "--get", "push.default"); err != nil {
		// push.default does not exist.
		if err := scm.Config(ctx, "push.default", "nothing"); err != nil {
			return fmt.Errorf("not able to set push.default for project %s(%s) due to error: %v", p.Name, p.Path, err)
		}
	}
	log.Debugf(ctx, "set remote.origin.push to \"HEAD:refs/for/main\" for project %s(%s)", p.Name, p.Path)
	return nil
}

func (p *Project) setupPushURL(ctx context.Context) error {
	scm := gitutil.New(ctx, gitutil.RootDirOpt(p.Path))
	targetURL := rewriteHTTPSToSSO(p.Remote)
	if err := scm.ConfigSetIfNeeded(ctx, "remote.origin.pushurl", targetURL); err != nil {
		return fmt.Errorf("not able to set remote.origin.pushurl for project %s(%s) due to error: %v", p.Name, p.Path, err)
	}
	log.Debugf(ctx, "set remote.origin.pushurl to %s for project %s(%s)", targetURL, p.Name, p.Path)
	return nil
}

func (p *Project) IsOnJiriHead(ctx context.Context) (bool, error) {
	scm := gitutil.New(ctx, gitutil.RootDirOpt(p.Path))
	jiriHead := "refs/remotes/origin/main"
	var err error
	if p.Revision != "" && p.Revision != "HEAD" {
		jiriHead = p.Revision
	} else if p.RemoteBranch != "" {
		jiriHead = "refs/remotes/origin/" + p.RemoteBranch
	}
	jiriHead, err = scm.CurrentRevisionForRef(ctx, jiriHead)
	if err != nil {
		return false, fmt.Errorf("Cannot find revision for ref %q for project %s(%s): %s", jiriHead, p.Name, p.Path, err)
	}
	head, err := scm.CurrentRevision(ctx)
	if err != nil {
		return false, fmt.Errorf("Cannot find current revision  for project %s(%s): %s", p.Name, p.Path, err)
	}
	return head == jiriHead, nil
}

// Projects maps ProjectKeys to Projects.
type Projects map[ProjectKey]Project

// FindUnique returns the project in Projects with the given key or name, and
// returns an error if none or multiple matching projects are found.
func (ps Projects) FindUnique(keyOrName string) (Project, error) {
	if key, ok := ProjectKeyFromString(keyOrName); ok {
		if p, ok := ps[key]; ok {
			return p, nil
		}
	}
	var projects []Project
	for _, p := range ps {
		if keyOrName == p.Name {
			projects = append(projects, p)
		}
	}
	if len(projects) == 0 {
		return Project{}, fmt.Errorf("no projects found with key or name %q", keyOrName)
	}
	if len(projects) > 1 {
		return Project{}, fmt.Errorf("multiple projects found with name %q", keyOrName)
	}
	return projects[0], nil
}

// ScanMode determines whether LocalProjects should scan the local filesystem
// for projects (FullScan), or optimistically assume that the local projects
// will match those in the manifest (FastScan).
type ScanMode bool

const (
	FastScan = ScanMode(false)
	FullScan = ScanMode(true)
)

func (sm ScanMode) String() string {
	if sm == FastScan {
		return "FastScan"
	}
	return "FullScan"
}

// CreateSnapshot creates a manifest that encodes the current state of
// HEAD of all projects and writes this snapshot out to the given file.
// if hooks are not passed, jiri will read JiriManifestFile and get hooks from there,
// so always pass hooks incase updating from a snapshot
func CreateSnapshot(ctx context.Context, file string, hooks Hooks, pkgs Packages, cipdEnsure bool, localManifestProjects []string) error {
	checkout := jiri.CheckoutFromContext(ctx)
	jiri.TimerPush(ctx, "create snapshot")
	defer jiri.TimerPop(ctx)

	// Create a new Manifest with a Jiri version and current attributes
	// pinned to each snapshot
	manifest := Manifest{
		Version:    ManifestVersion,
		Attributes: checkout.FetchingAttrs,
	}

	// Add all local projects to manifest.
	localProjects, err := LocalProjects(ctx, FullScan)
	if err != nil {
		return err
	}

	for _, project := range localProjects {
		manifest.Projects = append(manifest.Projects, project)
	}

	if hooks == nil || pkgs == nil {
		_, tmpHooks, tmpPkgs, err := LoadManifestFile(ctx, checkout.JiriManifestFile(), localProjects, localManifestProjects)
		if err != nil {
			return err
		}
		if hooks == nil {
			hooks = tmpHooks
		}
		if pkgs == nil {
			pkgs = tmpPkgs
		}
	}

	if cipdEnsure {
		// CreateCipdSnapshot adds a file suffix to 'file' so it won't conflict with
		// with the manifest filename.

		// Create separate snapshots for public and internal
		publicPkgs := make(Packages)
		for _, pkg := range pkgs {
			if !pkg.Internal {
				publicPkgs[pkg.Key()] = pkg
			}
		}
		err := CreateCipdSnapshot(ctx, publicPkgs, file)
		if err != nil {
			return err
		}
		// Due to how CIPD works, we want the internal usage version to be public+internal packages.
		err = CreateCipdSnapshot(ctx, pkgs, file+"_internal")
		if err != nil {
			return err
		}
	}

	for _, hook := range hooks {
		manifest.Hooks = append(manifest.Hooks, hook)
	}
	for _, pack := range pkgs {
		manifest.Packages = append(manifest.Packages, pack)
	}

	return manifest.ToFile(ctx, file)
}

// CheckoutSnapshot updates project state to the state specified in the given
// snapshot file.  Note that the snapshot file must not contain remote imports.
func CheckoutSnapshot(ctx context.Context, snapshot string, gc, runHooks, fetchPkgs bool, runHookTimeout, fetchTimeout uint, pkgsToSkip []string) error {
	// Use a copy rather than mutating the caller's Checkout, so that the
	// snapshot mode doesn't leak into unrelated work that shares it.
	snapshotCheckout := *jiri.CheckoutFromContext(ctx)
	snapshotCheckout.UsingSnapshot = true
	ctx = jiri.WithCheckout(ctx, &snapshotCheckout)
	// Find all local projects.
	scanMode := FastScan
	if gc {
		scanMode = FullScan
	}
	localProjects, err := LocalProjects(ctx, scanMode)
	if err != nil {
		return err
	}
	remoteProjects, hooks, pkgs, err := LoadSnapshotFile(ctx, snapshot)
	if err != nil {
		return err
	}
	params := UpdateUniverseParams{
		GC:                   gc,
		RunHookTimeout:       runHookTimeout,
		FetchPackagesTimeout: fetchTimeout,
		RunHooks:             runHooks,
		FetchPackages:        fetchPkgs,
		PackagesToSkip:       pkgsToSkip,
	}
	return updateProjects(ctx, localProjects, remoteProjects, hooks, pkgs, true /*snapshot*/, params)
}

// LoadSnapshotFile loads the specified snapshot manifest.  If the snapshot
// manifest contains a remote import, an error will be returned.
func LoadSnapshotFile(ctx context.Context, snapshot string) (Projects, Hooks, Packages, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	// Snapshot files already have pinned Project revisions and Package instance IDs.
	// They will cause conflicts with current lockfiles. Disable the lockfile for now.
	enableLockfile := checkout.LockfileEnabled
	checkout.LockfileEnabled = false
	defer func() {
		checkout.LockfileEnabled = enableLockfile
	}()
	if _, err := os.Stat(snapshot); err != nil {
		if !os.IsNotExist(err) {
			return nil, nil, nil, fmtError(err)
		}
		u, err := url.ParseRequestURI(snapshot)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%q is neither a URL nor a valid file path", snapshot)
		}
		log.Infof(ctx, "Getting snapshot from URL %q", u)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, nil, nil, err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("Error getting snapshot from URL %q: %v", u, err)
		}
		defer resp.Body.Close()
		tmpFile, err := os.CreateTemp("", "snapshot")
		if err != nil {
			return nil, nil, nil, fmt.Errorf("Error creating tmp file: %v", err)
		}
		snapshot = tmpFile.Name()
		defer os.Remove(snapshot)
		if _, err = io.Copy(tmpFile, resp.Body); err != nil {
			return nil, nil, nil, fmt.Errorf("Error writing to tmp file: %v", err)
		}

	}

	m, err := ManifestFromFile(ctx, snapshot)
	if err != nil {
		return nil, nil, nil, err
	}
	if ManifestVersion != m.Version {
		return nil, nil, nil, errVersionMismatch
	}

	return LoadManifestFile(ctx, snapshot, nil, nil)
}

// CurrentProject gets the current project from the current directory by
// reading the jiri project metadata located in a directory at the root of the
// current repository.
func CurrentProject(ctx context.Context) (*Project, error) {
	gitDir, err := gitutil.New(ctx).CommonGitDir(ctx)
	if err != nil {
		return nil, nil
	}
	metadataDir := filepath.Join(gitDir, jiri.ProjectMetaDir)
	if _, err := os.Stat(metadataDir); err == nil {
		project, err := ProjectFromFile(ctx, filepath.Join(metadataDir, jiri.ProjectMetaFile))
		if err != nil {
			return nil, err
		}
		return project, nil
	}
	return nil, nil
}

// setProjectRevisions sets the current project revision for
// each project as found on the filesystem
func setProjectRevisions(ctx context.Context, projects Projects) (Projects, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	jiri.TimerPush(ctx, "set revisions")
	defer jiri.TimerPop(ctx)

	limit := make(chan struct{}, checkout.Jobs)
	var g errgroup.Group
	// Create a new map to store results and avoid concurrent map iteration/write
	results := Projects{}
	var mutex sync.Mutex

	for name, project := range projects {
		limit <- struct{}{}
		n := name
		p := project
		g.Go(func() error {
			defer func() { <-limit }()

			scm := gitutil.New(ctx, gitutil.RootDirOpt(p.Path))
			revision, err := scm.CurrentRevision(ctx)
			if err != nil {
				return fmt.Errorf("Can't get revision for project %q: %v", p.Name, err)
			}
			p.Revision = revision

			mutex.Lock()
			results[n] = p
			mutex.Unlock()
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, err
	}
	return results, nil
}

func rewriteHTTPSToSSO(remote string) string {
	if strings.HasPrefix(remote, "sso://") {
		return remote
	}
	return httpsRe.ReplaceAllString(remote, "sso://$1/$2")
}

func rewriteRemote(ctx context.Context, remote string) string {
	checkout := jiri.CheckoutFromContext(ctx)
	if !checkout.RewriteSsoToHttps {
		return remote
	}
	if strings.HasPrefix(remote, "sso://") {
		return ssoRe.ReplaceAllString(remote, "https://$1.googlesource.com/")
	}
	return remote
}

// rewriteAndNormalizeRemote rewrites sso:// prefixed remotes and removes the
// scheme (e.g. https://) from the remote.
func rewriteAndNormalizeRemote(remote string) string {
	if strings.HasPrefix(remote, "sso://") {
		remote = ssoRe.ReplaceAllString(remote, "https://$1.googlesource.com/")
	}
	u, err := url.Parse(remote)
	if err != nil {
		// If remote isn't parseable don't try to remove schema
		return remote
	}
	return strings.TrimPrefix(remote, u.Scheme)
}

// LocalProjects returns projects on the local filesystem.  If all projects in
// the manifest exist locally and scanMode is set to FastScan, then only the
// projects in the manifest that exist locally will be returned.  Otherwise, a
// full scan of the filesystem will take place, and all found projects will be
// returned.
func LocalProjects(ctx context.Context, scanMode ScanMode) (Projects, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	jiri.TimerPush(ctx, "local projects")
	defer jiri.TimerPop(ctx)

	latestSnapshot := checkout.UpdateHistoryLatestLink()
	latestSnapshotExists, err := isFile(latestSnapshot)
	if err != nil {
		return nil, err
	}
	if scanMode == FastScan && latestSnapshotExists {
		// Fast path: Full scan was not requested, and we have a snapshot containing
		// the latest update.  Check that the projects listed in the snapshot exist
		// locally.  If not, then fall back on the slow path.
		//
		// An error will be returned if the snapshot contains remote imports, since
		// that would cause an infinite loop; we'd need local projects, in order to
		// load the snapshot, in order to determine the local projects.
		snapshotProjects, _, _, err := LoadSnapshotFile(ctx, latestSnapshot)
		if err != nil {
			if err == errVersionMismatch {
				return loadLocalProjectsSlow(ctx)
			}
			return nil, err
		}
		projectsExist, err := projectsExistLocally(ctx, snapshotProjects)
		if err != nil {
			return nil, err
		}
		if projectsExist {
			for key, p := range snapshotProjects {
				gitDir, err := p.CommonGitDir(ctx)
				if err != nil {
					return nil, err
				}
				localConfigFile := filepath.Join(gitDir, jiri.ProjectMetaDir, jiri.ProjectConfigFile)
				if p.LocalConfig, err = LocalConfigFromFile(ctx, localConfigFile); err != nil {
					return nil, fmt.Errorf("Error while reading config for project %s(%s): %s", p.Name, p.Path, err)
				}
				snapshotProjects[key] = p
			}
			return setProjectRevisions(ctx, snapshotProjects)
		}
	}

	return loadLocalProjectsSlow(ctx)
}

func loadLocalProjectsSlow(ctx context.Context) (Projects, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	// Slow path: Either full scan was requested, or projects exist in manifest
	// that were not found locally.  Do a recursive scan of all projects under
	// the root.
	projects := Projects{}
	jiri.TimerPush(ctx, "scan fs")
	err := findLocalProjects(ctx, checkout.Root, projects)
	jiri.TimerPop(ctx)
	if err != nil {
		return nil, err
	}
	return setProjectRevisions(ctx, projects)
}

// projectsExistLocally returns true iff all the given projects exist on the
// local filesystem.
// Note that this may return true even if there are projects on the local
// filesystem not included in the provided projects argument.
func projectsExistLocally(ctx context.Context, projects Projects) (bool, error) {
	jiri.TimerPush(ctx, "match manifest")
	defer jiri.TimerPop(ctx)
	for _, p := range projects {
		isLocal, err := IsLocalProject(ctx, p.Path)
		if err != nil {
			return false, err
		}
		if !isLocal {
			return false, nil
		}
	}
	return true, nil
}

func MatchLocalWithRemote(localProjects, remoteProjects Projects) {
	localKeysNotInRemote := make(map[ProjectKey]bool)
	for key := range localProjects {
		if _, ok := remoteProjects[key]; !ok {
			localKeysNotInRemote[key] = true
		}
	}
	// no stray local projects
	if len(localKeysNotInRemote) == 0 {
		return
	}

	for remoteKey, remoteProject := range remoteProjects {
		if _, ok := localProjects[remoteKey]; !ok {
			for localKey := range localKeysNotInRemote {
				localProject := localProjects[localKey]
				if localProject.Path == remoteProject.Path &&
					(localProject.Name == remoteProject.Name || rewriteAndNormalizeRemote(localProject.Remote) == rewriteAndNormalizeRemote(remoteProject.Remote)) {
					delete(localProjects, localKey)
					delete(localKeysNotInRemote, localKey)
					// Change local project key
					localProject.ComputedKey = remoteKey
					localProjects[remoteKey] = localProject
					// no more stray local projects
					if len(localKeysNotInRemote) == 0 {
						return
					}
					break
				}
			}
		}
	}
}

func loadManifestFiles(ctx context.Context, manifestFiles []string, localManifestProjects []string) (Projects, Packages, error) {
	localProjects, err := LocalProjects(ctx, FastScan)
	if err != nil {
		return nil, nil, err
	}
	log.Debugf(ctx, "Print local projects: ")
	for _, v := range localProjects {
		log.Debugf(ctx, "entry: %+v", v)
	}
	log.Debugf(ctx, "Print local projects ends")
	allProjects := make(Projects)
	allPkgs := make(Packages)

	addProject := func(projects Projects) error {
		for _, project := range projects {
			if existingProject, ok := allProjects[project.Key()]; ok {
				if !reflect.DeepEqual(existingProject, project) {
					return fmt.Errorf("project: %v conflicts with project: %v", existingProject, project)
				}
				continue
			}
			allProjects[project.Key()] = project
		}
		return nil
	}

	addPkg := func(pkgs Packages) error {
		for _, pkg := range pkgs {
			if existingPkg, ok := allPkgs[pkg.Key()]; ok {
				if !reflect.DeepEqual(existingPkg, pkg) {
					return fmt.Errorf("package: %v conflicts with package: %v", existingPkg, pkg)
				}
				continue
			}
			allPkgs[pkg.Key()] = pkg
		}
		return nil
	}
	for _, manifestFile := range manifestFiles {
		remoteProjects, _, pkgs, err := LoadManifestFile(ctx, manifestFile, localProjects, localManifestProjects)
		if err != nil {
			return nil, nil, err
		}
		if err := addProject(remoteProjects); err != nil {
			return nil, nil, err
		}
		if err := addPkg(pkgs); err != nil {
			return nil, nil, err
		}
	}

	return allProjects, allPkgs, nil
}

func writeLockFile(ctx context.Context, lockfilePath string, projectLocks ProjectLocks, pkgLocks PackageLocks, version string) error {
	data, err := MarshalLockEntries(projectLocks, pkgLocks, version)
	if err != nil {
		return err
	}
	log.Debugf(ctx, "Generated jiri lockfile content: \n%v", string(data))

	tempFile, err := os.CreateTemp(path.Dir(lockfilePath), "jirilock.*")
	if err != nil {
		return err
	}
	defer tempFile.Close()
	defer os.Remove(tempFile.Name())
	if _, err := tempFile.Write(data); err != nil {
		return errors.New("I/O error while writing jiri lockfile")
	}
	tempFile.Close()
	return os.Rename(tempFile.Name(), lockfilePath)
}

// HostnameAllowed determines if hostname is allowed under reference.
// This function allows a single prefix '*' for wildcard matching E.g.
// "*.google.com" will match "fuchsia.google.com" but does not match
// "google.com".
func HostnameAllowed(reference, hostname string) bool {
	if strings.Count(reference, "*") > 1 || (strings.Count(reference, "*") == 1 && reference[0] != '*') {
		return false
	}
	if !strings.HasPrefix(reference, "*") {
		return reference == hostname
	}
	reference = reference[1:]
	i := len(reference) - 1
	j := len(hostname) - 1
	for i >= 0 && j >= 0 {
		if hostname[j] != reference[i] {
			return false
		}
		i--
		j--
	}
	return i < 0
}

// CheckProjectsHostnames checks if the hostname of every project is allowed
// under allowList. If allowList is empty, the check is skipped.
func CheckProjectsHostnames(projects Projects, allowList []string) error {
	if len(allowList) > 0 {
		for _, item := range allowList {
			if strings.Count(item, "*") > 1 || (strings.Count(item, "*") == 1 && item[0] != '*') {
				return fmt.Errorf("failed to process %q. Only a single * at the beginning of a hostname is supported", item)
			}
		}
		for _, proj := range projects {
			projURL, err := url.Parse(proj.Remote)
			if err != nil {
				return fmt.Errorf("URL of project %q cannot be parsed due to error: %v", proj.Name, err)
			}
			remoteHost := projURL.Hostname()
			allowed := false
			for _, item := range allowList {
				if HostnameAllowed(item, remoteHost) {
					allowed = true
					break
				}
			}
			if !allowed {
				err := fmt.Errorf("hostname: %s in project %s is not allowed", remoteHost, proj.Name)
				return err
			}
		}
	}
	return nil
}

func getChangedLocksPkgs(ePkgLocks PackageLocks, pkgs Packages) (PackageLocks, Packages, error) {
	retPkgs := make(Packages)
	retLocks := make(PackageLocks)
	// lockMap is the mapping between package name -> PackageLock
	lockMap := make(map[string][]PackageLock)
	// pkgMap is the mapping between package name -> Package
	pkgMap := make(map[string][]Package)
	for _, v := range ePkgLocks {
		lockMap[v.PackageName] = append(lockMap[v.PackageName], v)
	}
	for _, v := range pkgs {
		plats, err := v.GetPlatforms()
		if err != nil {
			return nil, nil, err
		}
		expandedNames, err := cipd.ResolvePlatforms(v.Name, plats)
		if err != nil {
			return nil, nil, err
		}
		for _, expexpandedName := range expandedNames {
			pkgMap[expexpandedName] = append(pkgMap[expexpandedName], v)
		}
	}

	// If items exist in lockfile but not in manifest, return
	// an error to force full resolve.
	for k := range lockMap {
		if _, ok := pkgMap[k]; !ok {
			return ePkgLocks, pkgs, errors.New("existing lockfile does not match manifest")
		}
	}
	// For packages do not show up in lockfile,
	// force resolve on them as they may have been
	// changed from using instance-ids to using version tags.
	for k := range pkgMap {
		if _, ok := lockMap[k]; !ok {
			for _, v := range pkgMap[k] {
				retPkgs[v.Key()] = v
			}
		}
	}
	versionMatch := func(lockSlice []PackageLock, pkgSlice []Package) bool {
		lockVersions := make(map[string]struct{})
		pkgVersions := make(map[string]struct{})
		for _, v := range lockSlice {
			lockVersions[v.VersionTag] = struct{}{}
		}
		for _, v := range pkgSlice {
			pkgVersions[v.Version] = struct{}{}
		}
		return reflect.DeepEqual(lockVersions, pkgVersions)
	}
	for k := range lockMap {
		if !versionMatch(lockMap[k], pkgMap[k]) {
			for _, v := range pkgMap[k] {
				retPkgs[v.Key()] = v
			}
			for _, v := range lockMap[k] {
				retLocks[v.Key()] = v
			}
		}
	}
	return retLocks, retPkgs, nil
}

// GenerateJiriLockFile generates jiri lockfile to lockFilePath using
// manifests in manifestFiles slice.
func GenerateJiriLockFile(ctx context.Context, manifestFiles []string, resolveConfig ResolveConfig) error {
	log.Debugf(ctx, "Generate jiri lockfile for manifests %v to %q", manifestFiles, resolveConfig.LockFilePath())

	resolveLocks := func(ctx context.Context, manifestFiles []string, resolveFully bool, ePkgLocks PackageLocks, version string) (projectLocks ProjectLocks, pkgLocks PackageLocks, err error) {
		projects, pkgs, err := loadManifestFiles(ctx, manifestFiles, resolveConfig.LocalManifestProjects())
		if err != nil {
			return nil, nil, err
		}
		// Check hostnames of projects.
		if err := CheckProjectsHostnames(projects, resolveConfig.HostnameAllowList()); err != nil {
			return nil, nil, err
		}
		if resolveConfig.EnableProjectLock() {
			// For project locks, there is no differences between
			// full or partial resolve.
			projectLocks, err = resolveProjectLocks(projects)
			if err != nil {
				return
			}
		}
		if resolveConfig.EnablePackageLock() {
			var pkgsToProcess Packages
			var locksToProcess PackageLocks
			if resolveFully {
				pkgsToProcess = pkgs
			} else {
				if locksToProcess, pkgsToProcess, err = getChangedLocksPkgs(ePkgLocks, pkgs); err != nil {
					log.Warningf(ctx, "%v, fallback to full resolve", err)
					pkgsToProcess = pkgs
					resolveFully = true
				}
			}
			if !resolveConfig.AllowFloatingRefs() {
				pkgsForRefCheck := make(map[cipd.PackageInstance]bool)
				pkgsPlatformMap := make(map[cipd.PackageInstance][]cipd.Platform)
				for _, v := range pkgsToProcess {
					pkgInstance := cipd.PackageInstance{
						PackageName: v.Name,
						VersionTag:  v.Version,
					}
					pkgsForRefCheck[pkgInstance] = false
					plats, err := v.GetPlatforms()
					if err != nil {
						return nil, nil, err
					}
					pkgsPlatformMap[pkgInstance] = plats
				}
				cipd.CheckFloatingRefs(pkgsForRefCheck)
				for k, v := range pkgsForRefCheck {
					var errBuf bytes.Buffer
					if v {
						errBuf.WriteString(fmt.Sprintf("package %q used floating ref %q, which is not allowed\n", k.PackageName, k.VersionTag))
					}
					if errBuf.Len() != 0 {
						errBuf.Truncate(errBuf.Len() - 1)
						return nil, nil, errors.New(errBuf.String())
					}
				}
			}
			pkgLocks, err = resolvePackageLocks(ctx, pkgsToProcess)
			if err != nil {
				return
			}
			// Merge with existing locks.
			if !resolveFully {
				for k := range locksToProcess {
					delete(ePkgLocks, k)
				}
				for k, v := range ePkgLocks {
					pkgLocks[k] = v
				}
			}
			// sort the keys of pkgs to avoid nondeterministic output.
			pkgKeys := make([]PackageKey, 0)
			for k := range pkgs {
				pkgKeys = append(pkgKeys, k)
			}
			sort.Slice(pkgKeys, func(i, j int) bool {
				return pkgKeys[i].Less(pkgKeys[j])
			})
			for _, k := range pkgKeys {
				pkg := pkgs[k]
				plats, err := pkg.GetPlatforms()
				if err != nil {
					return nil, nil, err
				}
				expandedNames, err := cipd.ResolvePlatforms(pkg.Name, plats)
				if err != nil {
					return nil, nil, err
				}
				for _, expandedName := range expandedNames {
					lockKey := MakePackageLockKey(expandedName, pkg.Version)
					lockEntry, ok := pkgLocks[lockKey]
					if !ok {
						log.Debugf(ctx, "lock key not found in pkgLocks: %v, package: %+v", lockKey, pkg)
						continue
					}
					if version != "0.0" {
						lockEntry.LocalPath = pkg.Path
						lockEntry.Attributes = pkg.Attributes
					}
					pkgLocks[lockKey] = lockEntry
				}
			}
		}
		return
	}

	resolveFully := false
	var ePkgLocks PackageLocks
	var version string
	// Read existing lockfile.
	jsonData, err := os.ReadFile(resolveConfig.LockFilePath())
	if err == nil {
		_, ePkgLocks, version, err = UnmarshalLockEntries(jsonData)
	}
	if err != nil {
		resolveFully = true
	}
	resolveFully = resolveFully || resolveConfig.FullResolve()
	if resolveFully {
		version = "1.0"
	}

	projectLocks, pkgLocks, err := resolveLocks(ctx, manifestFiles, resolveFully, ePkgLocks, version)
	if err != nil {
		return err
	}
	return writeLockFile(ctx, resolveConfig.LockFilePath(), projectLocks, pkgLocks, version)
}

type UpdateUniverseParams struct {
	GC                    bool
	RebaseTracked         bool
	RebaseUntracked       bool
	RebaseAll             bool
	RunHooks              bool
	FetchPackages         bool
	RunHookTimeout        uint
	FetchPackagesTimeout  uint
	PackagesToSkip        []string
	LocalManifestProjects []string
	SkipStatus            bool
}

// UpdateUniverse updates all local projects and tools to match the remote
// counterparts identified in the manifest. Optionally, the 'gc' flag can be
// used to indicate that local projects that no longer exist remotely should be
// removed.
func UpdateUniverse(ctx context.Context, params UpdateUniverseParams) (e error) {
	log.Infof(ctx, "Updating all projects")
	updateFn := func(scanMode ScanMode) error {
		jiri.TimerPush(ctx, fmt.Sprintf("update universe: %s", scanMode))
		defer jiri.TimerPop(ctx)

		// Find all local projects.
		localProjects, err := LocalProjects(ctx, scanMode)
		if err != nil {
			return err
		}

		// Determine the set of remote projects and match them up with the locals.
		remoteProjects, hooks, pkgs, err := LoadUpdatedManifest(ctx, localProjects, params.LocalManifestProjects)
		MatchLocalWithRemote(localProjects, remoteProjects)

		if err != nil {
			return err
		}

		// Actually update the projects.
		return updateProjects(ctx, localProjects, remoteProjects, hooks, pkgs, false /*snapshot*/, params)
	}

	// Specifying gc should always force a full filesystem scan.
	if params.GC {
		return updateFn(FullScan)
	}

	// Attempt a fast update, which uses the latest snapshot to avoid doing
	// a filesystem scan.  Sometimes the latest snapshot can have problems, so if
	// any errors come up, fallback to the slow path.
	err := updateFn(FastScan)
	if err != nil {
		// A canceled fast update would fail the slow path in the same way.
		if ctx.Err() != nil {
			return err
		}
		if err2 := updateFn(FullScan); err2 != nil {
			if err.Error() == err2.Error() {
				return err
			}
			return fmt.Errorf("%v, %v", err, err2)
		}
	}

	return nil
}

// WriteUpdateHistoryLog creates a log file of the current update process.
func WriteUpdateHistoryLog(ctx context.Context) error {
	checkout := jiri.CheckoutFromContext(ctx)
	logFile := filepath.Join(checkout.UpdateHistoryLogDir(), time.Now().Format((time.RFC3339)))
	if err := os.MkdirAll(filepath.Dir(logFile), 0755); err != nil {
		return fmtError(err)
	}
	if err := log.FromContext(ctx).WriteLogToFile(logFile); err != nil {
		return err
	}

	latestLink, secondLatestLink := checkout.UpdateHistoryLogLatestLink(), checkout.UpdateHistoryLogSecondLatestLink()

	// If the "latest" symlink exists, point the "second-latest" symlink to its value.
	latestLinkExists, err := isFile(latestLink)
	if err != nil {
		return err
	}
	if latestLinkExists {
		latestFile, err := os.Readlink(latestLink)
		if err != nil {
			return fmtError(err)
		}
		if err := os.RemoveAll(secondLatestLink); err != nil {
			return fmtError(err)
		}
		if err := os.Symlink(latestFile, secondLatestLink); err != nil {
			return fmtError(err)
		}
	}

	// Point the "latest" update history symlink to the new log file.  Try
	// to keep the symlink relative, to make it easy to move or copy the entire
	// update_history_log directory.
	if rel, err := filepath.Rel(filepath.Dir(latestLink), logFile); err == nil {
		logFile = rel
	}
	if err := os.RemoveAll(latestLink); err != nil {
		return fmtError(err)
	}
	return fmtError(os.Symlink(logFile, latestLink))
}

// WriteUpdateHistorySnapshot creates a snapshot of the current state of all
// projects and writes it to the update history directory.
func WriteUpdateHistorySnapshot(ctx context.Context, hooks Hooks, pkgs Packages, localManifestProjects []string) error {
	checkout := jiri.CheckoutFromContext(ctx)
	snapshotFile := filepath.Join(checkout.UpdateHistoryDir(), time.Now().Format(time.RFC3339))
	if err := CreateSnapshot(ctx, snapshotFile, hooks, pkgs, false, localManifestProjects); err != nil {
		return err
	}

	latestLink, secondLatestLink := checkout.UpdateHistoryLatestLink(), checkout.UpdateHistorySecondLatestLink()

	latestLinkExists, err := isFile(latestLink)
	if err != nil {
		return err
	}
	if latestLinkExists {
		// If the existing "latest" file already has identical content, skip updating
		// history links to avoid modifying timestamps and invalidating downstream
		// build systems. Clean up the unneeded snapshot file before returning if it
		// is distinct from the latest link.
		if newBytes, err := os.ReadFile(snapshotFile); err == nil {
			if existingBytes, err := os.ReadFile(latestLink); err == nil && bytes.Equal(newBytes, existingBytes) {
				if newFi, err := os.Stat(snapshotFile); err == nil {
					if existingFi, err := os.Stat(latestLink); err == nil && !os.SameFile(newFi, existingFi) {
						_ = os.Remove(snapshotFile)
					}
				}
				return nil
			}
		}

		if err := os.RemoveAll(secondLatestLink); err != nil {
			return fmtError(err)
		}
		if err := os.Link(latestLink, secondLatestLink); err != nil {
			return fmtError(err)
		}
	}

	// Point the "latest" update history hardlink to the new snapshot file.
	if err := os.RemoveAll(latestLink); err != nil {
		return fmtError(err)
	}
	return fmtError(os.Link(snapshotFile, latestLink))
}

// CleanupProjects restores the given jiri projects back to their detached
// heads, resets to the specified revision if there is one, and gets rid of
// all the local changes. If "cleanupBranches" is true, it will also delete all
// the non-main branches.
func CleanupProjects(ctx context.Context, localProjects Projects, cleanupBranches bool) (e error) {
	checkout := jiri.CheckoutFromContext(ctx)
	remoteProjects, _, _, err := LoadManifest(ctx)
	if err != nil {
		return err
	}
	cleanLimit := make(chan struct{}, checkout.Jobs)
	errs := make(chan error, len(localProjects))
	var wg sync.WaitGroup
	for _, local := range localProjects {
		wg.Add(1)
		cleanLimit <- struct{}{}
		go func(local Project) {
			defer func() { <-cleanLimit }()
			defer wg.Done()

			if local.LocalConfig.Ignore || local.LocalConfig.NoUpdate {
				log.Warningf(ctx, "Project %s(%s) won't be updated due to its local-config\n\n", local.Name, local.Path)
				return
			}
			remote, ok := remoteProjects[local.Key()]
			if !ok {
				log.Errorf(ctx, "Not cleaning project %q(%v). It was not found in manifest\n\n", local.Name, local.Path)
				jiri.IncrementFailures(ctx)
				return
			}
			if err := resetLocalProject(ctx, local, remote, cleanupBranches); err != nil {
				errs <- fmt.Errorf("Error cleaning project %q: %v", local.Name, err)
			}
		}(local)
	}
	wg.Wait()
	close(errs)

	return errFromChannel(errs)
}

// resetLocalProject checks out the detached_head, cleans up untracked files
// and uncommitted changes, and optionally deletes all the branches except main.
func resetLocalProject(ctx context.Context, local, remote Project, cleanupBranches bool) error {
	scm := gitutil.New(ctx, gitutil.RootDirOpt(local.Path))
	headRev, err := GetHeadRevision(remote)
	if err != nil {
		return err
	}
	if headRev, err = scm.CurrentRevisionForRef(ctx, headRev); err != nil {
		return fmt.Errorf("Cannot find revision for ref %q for project %q: %v", headRev, local.Name, err)
	}
	if local.Revision != headRev {
		if err := scm.Checkout(ctx, headRev, gitutil.DetachOpt(true), gitutil.ForceOpt(true)); err != nil {
			return err
		}
	}
	// Cleanup changes.
	if err := scm.RemoveUntrackedFiles(ctx); err != nil {
		return err
	}
	if !cleanupBranches {
		return nil
	}

	// Delete all the other branches.
	branches, _, err := scm.GetBranches(ctx)
	if err != nil {
		return fmt.Errorf("Cannot get branches for project %q: %v", local.Name, err)
	}
	for _, branch := range branches {
		if err := scm.DeleteBranch(ctx, branch, gitutil.ForceOpt(true)); err != nil {
			return err
		}
	}
	return nil
}

// IsLocalProject returns true if there is a project at the given path.
func IsLocalProject(ctx context.Context, path string) (bool, error) {
	if evaluated, err := filepath.EvalSymlinks(path); err == nil {
		path = evaluated
	}
	dotGit := filepath.Join(path, ".git")
	if _, err := os.Stat(dotGit); err != nil {
		return false, nil
	}
	scm := gitutil.New(ctx, gitutil.RootDirOpt(path))
	gitDir, err := scm.CommonGitDir(ctx)
	if err != nil {
		return false, nil
	}
	topLevel, err := scm.TopLevel(ctx)
	if err != nil {
		return false, err
	}
	if path != topLevel {
		return false, nil
	}
	// Existence of a metadata directory is how we know we've found a
	// Jiri-maintained project.
	metadataDir := filepath.Join(gitDir, jiri.ProjectMetaDir)
	if _, err := os.Stat(metadataDir); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		} else if os.IsPermission(err) {
			log.Warningf(ctx, "Directory %q doesn't have read permission, skipping it\n\n", path)
			return false, nil
		}
		return false, fmtError(err)
	}
	return true, nil
}

// ProjectAtPath returns a Project struct corresponding to the project at the
// path in the filesystem.
func ProjectAtPath(ctx context.Context, path string) (Project, error) {
	if evaluated, err := filepath.EvalSymlinks(path); err == nil {
		path = evaluated
	}
	scm := gitutil.New(ctx, gitutil.RootDirOpt(path))
	gitDir, err := scm.CommonGitDir(ctx)
	if err != nil {
		return Project{}, err
	}
	metadataFile := filepath.Join(gitDir, jiri.ProjectMetaDir, jiri.ProjectMetaFile)
	project, err := ProjectFromFile(ctx, metadataFile)
	if err != nil {
		return Project{}, err
	}
	localConfigFile := filepath.Join(gitDir, jiri.ProjectMetaDir, jiri.ProjectConfigFile)
	if project.LocalConfig, err = LocalConfigFromFile(ctx, localConfigFile); err != nil {
		return *project, fmt.Errorf("Error while reading config for project %s(%s): %s", project.Name, path, err)
	}
	return *project, nil
}

// findLocalProjects scans the filesystem for all projects.  Note that project
// directories can be nested recursively.
func findLocalProjects(ctx context.Context, path string, projects Projects) error {
	checkout := jiri.CheckoutFromContext(ctx)
	jiri.TimerPush(ctx, "find local projects")
	defer jiri.TimerPop(ctx)

	logCh := make(chan string, checkout.Jobs)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for str := range logCh {
			log.Warningf(ctx, "%s", str)
		}
	}()
	errs := make(chan error, checkout.Jobs)
	var multiErr error
	go func() {
		defer wg.Done()
		for err := range errs {
			multiErr = errors.Join(multiErr, err)
		}
	}()
	var pwg sync.WaitGroup
	workq := make(chan string, checkout.Jobs)
	projectsMutex := &sync.Mutex{}
	processPath := func(path string) {
		defer pwg.Done()
		isLocal, err := IsLocalProject(ctx, path)
		if err != nil {
			errs <- fmt.Errorf("Error while processing path %q: %v", path, err)
			return
		}
		if isLocal {
			project, err := ProjectAtPath(ctx, path)
			if err != nil {
				errs <- fmt.Errorf("Error while processing path %q: %v", path, err)
				return
			}

			if path != project.Path {
				logs := []string{
					fmt.Sprintf("Project %q has path %s, but was found in %s.", project.Name, project.Path, path),
					"jiri will treat it as a stale project. To remove this warning please delete this or move it out of your root folder\n\n",
				}
				logCh <- strings.Join(logs, "\n")
				return
			}
			projectsMutex.Lock()
			if p, ok := projects[project.Key()]; ok {
				projectsMutex.Unlock()
				errs <- fmt.Errorf("name conflict: both %s and %s contain project with key %v", p.Path, project.Path, project.Key())
				return
			}
			projects[project.Key()] = project
			projectsMutex.Unlock()
		}

		// Recurse into all the sub directories.
		fileInfos, err := os.ReadDir(path)
		if err != nil && !os.IsPermission(err) {
			errs <- fmt.Errorf("cannot read dir %q: %v", path, err)
			return
		}
		pwg.Add(1)
		go func(fileInfos []os.DirEntry) {
			defer pwg.Done()
			for _, fileInfo := range fileInfos {
				shouldProcess := false
				if fileInfo.IsDir() && !strings.HasPrefix(fileInfo.Name(), ".") {
					shouldProcess = true
					if path == checkout.Root {
						for _, p := range checkout.ExcludeDirs {
							if fileInfo.Name() == p {
								log.Debugf(ctx, "Skipped directory %s in %s for local project search", fileInfo.Name(), path)
								shouldProcess = false
								break
							}
						}
					}
				}
				if shouldProcess {
					pwg.Add(1)
					workq <- filepath.Join(path, fileInfo.Name())
				}
			}
		}(fileInfos)
	}
	pwg.Add(1)
	workq <- path
	for i := uint(0); i < checkout.Jobs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for path := range workq {
				processPath(path)
			}
		}()
	}
	pwg.Wait()
	close(errs)
	close(logCh)
	close(workq)
	wg.Wait()
	return multiErr
}

func fetchAll(ctx context.Context, project Project) error {
	if project.Remote == "" {
		return fmt.Errorf("project %q does not have a remote", project.Name)
	}

	scm := gitutil.New(ctx, gitutil.RootDirOpt(project.Path))
	remote := rewriteRemote(ctx, project.Remote)
	r := remote
	cachePath, err := project.CacheDirPath(ctx)
	if err != nil {
		return err
	}
	if cachePath != "" {
		r = cachePath
	}
	defer func() {
		// Restore even if the command was canceled, rather than leaving
		// origin pointing at the cache.
		if err := scm.SetRemoteUrl(context.WithoutCancel(ctx), "origin", remote); err != nil {
			log.Errorf(ctx, "failed to set remote back to %v for project %+v", remote, project)
		}
	}()
	if err := scm.SetRemoteUrl(ctx, "origin", r); err != nil {
		return err
	}
	opts := []gitutil.FetchOpt{gitutil.PruneOpt(true)}
	if project.HistoryDepth > 0 {
		opts = append(opts, gitutil.DepthOpt(project.HistoryDepth), gitutil.UpdateShallowOpt(true))
	}
	return fetch(ctx, project.Path, "origin", opts...)
}

func GetHeadRevision(project Project) (string, error) {
	if err := project.fillDefaults(); err != nil {
		return "", err
	}
	// Having a specific revision trumps everything else.
	if project.Revision != "HEAD" {
		return project.Revision, nil
	}
	b := "main"
	if project.RemoteBranch != "" {
		b = project.RemoteBranch
	}
	return "remotes/origin/" + b, nil
}

func checkoutHeadRevision(ctx context.Context, project Project, forceCheckout bool) error {
	revision, err := GetHeadRevision(project)
	if err != nil {
		return err
	}
	git := gitutil.New(ctx, gitutil.RootDirOpt(project.Path))
	opts := []gitutil.CheckoutOpt{
		gitutil.DetachOpt(true),
		gitutil.ForceOpt(forceCheckout),
	}

	initCheckoutErr := git.Checkout(ctx, revision, opts...)
	if initCheckoutErr == nil {
		return nil
	}
	log.Debugf(ctx, "Initial checkout of %s to head revision %s failed, falling back to fetch: %v", project.Name, revision, initCheckoutErr)

	// Primary fallback: If the checkout failed and it's a pinned revision,
	// assume that we don't have the revision fetched locally and try to fetch
	// it.
	if project.Revision == "" || project.Revision == "HEAD" {
		return fmt.Errorf("failed to checkout revision %s for project %s: %w", revision, project.Name, initCheckoutErr)
	}
	if fetchRefspecErr := git.FetchRefspec(ctx, "origin", project.Revision); fetchRefspecErr != nil {
		log.Debugf(ctx, "Fetch specific revision failed for project %s, trying to fetch tags as fallback: %v", project.Name, fetchRefspecErr)

		// Secondary fallback: Fetch all tags. Gitiles sometimes doesn't return
		// revisions that are only reachable from tags rather than branches, so
		// by fetching tags we hope to force Gitiles to return the desired
		// revision.
		if fetchTagsErr := git.Fetch(ctx, "origin", gitutil.TagsOpt(true)); fetchTagsErr != nil {
			return fmt.Errorf("error while fetching tags after failed to checkout revision %s for project %s (%s): %w\n(fetch refspec error: %v, checkout error: %v)",
				revision, project.Name, project.Path, fetchTagsErr, fetchRefspecErr, initCheckoutErr)
		}
	}

	// Retry checkout after either successful FetchRefspec or successful tag
	// fetch.
	if checkoutAfterFetchErr := git.Checkout(ctx, revision, opts...); checkoutAfterFetchErr != nil {
		return fmt.Errorf("error while checking out after fetching for revision %s for project %s (%s): %w\ncheckout error: %v",
			revision, project.Name, project.Path, checkoutAfterFetchErr, initCheckoutErr)
	}

	return nil
}

func tryRebase(ctx context.Context, project Project, branch string) (bool, error) {
	scm := gitutil.New(ctx, gitutil.RootDirOpt(project.Path))
	if err := scm.Rebase(ctx, branch); err != nil {
		// Abort even if the rebase failed because the command was
		// canceled, rather than leaving the project mid-rebase.
		err := scm.RebaseAbort(context.WithoutCancel(ctx))
		return false, err
	}
	return true, nil
}

// syncProjectMaster checks out latest detached head if project is on one
// else it rebases current branch onto its tracking branch
func syncProjectMaster(ctx context.Context, project Project, state ProjectState, rebaseTracked, rebaseUntracked, rebaseAll, snapshot bool) error {
	checkout := jiri.CheckoutFromContext(ctx)
	cwd := checkout.Cwd
	relativePath, err := filepath.Rel(cwd, project.Path)
	if err != nil {
		// Just use the full path if an error occurred.
		relativePath = project.Path
	}
	if project.LocalConfig.Ignore || project.LocalConfig.NoUpdate {
		log.Warningf(ctx, "Project %s(%s) won't be updated due to its local-config\n\n", project.Name, relativePath)
		return nil
	}

	scm := gitutil.New(ctx, gitutil.RootDirOpt(project.Path))

	if diff, err := scm.FilesWithUncommittedChanges(ctx); err != nil {
		return fmt.Errorf("Cannot get uncommitted changes for project %q: %s", project.Name, err)
	} else if len(diff) != 0 {
		msg := fmt.Sprintf("Project %s(%s) contains uncommitted changes", project.Name, relativePath)
		if log.FromContext(ctx).LoggerLevel >= log.DebugLevel {
			msg += ":"
			for _, item := range diff {
				msg += "\n" + item
			}
		}
		msg += "\nCommit or discard the changes and try again.\n\n"
		log.Errorf(ctx, "%s", msg)
		jiri.IncrementFailures(ctx)
		return nil
	}

	if state.CurrentBranch.Name == "" || snapshot { // detached head
		if err := checkoutHeadRevision(ctx, project, false); err != nil {
			revision, err2 := GetHeadRevision(project)
			if err2 != nil {
				return err2
			}
			gitCommand := color.FromContext(ctx).Yellow("git -C %q checkout --detach %s", relativePath, revision)
			msg := fmt.Sprintf("For project %q, not able to checkout latest, error: %s", project.Name, err)
			msg += fmt.Sprintf("\nPlease checkout manually use: '%s'\n\n", gitCommand)
			log.Errorf(ctx, "%s", msg)
			jiri.IncrementFailures(ctx)
		}
		if snapshot || !rebaseAll {
			return nil
		}
		// This should run after program exit so that detached head can be restored
		defer func() {
			// Restore even if the command was canceled, rather than leaving
			// the project on the wrong revision.
			if err := checkoutHeadRevision(context.WithoutCancel(ctx), project, false); err != nil {
				// This should not happen, panic
				panic(fmt.Sprintf("for project %s(%s), not able to checkout head revision: %s", project.Name, relativePath, err))
			}
		}()
	} else if rebaseAll {
		// This should run after program exit so that original branch can be restored
		defer func() {
			// Restore even if the command was canceled, rather than leaving
			// the project on the wrong branch.
			if err := scm.Checkout(context.WithoutCancel(ctx), state.CurrentBranch.Name); err != nil {
				// This should not happen, panic
				panic(fmt.Sprintf("for project %s(%s), not able to checkout branch %q: %s", project.Name, relativePath, state.CurrentBranch.Name, err))
			}
		}()
	}

	// if rebase flag is false, merge fast forward current branch
	if !rebaseTracked && !rebaseAll && state.CurrentBranch.Tracking != nil {
		tracking := state.CurrentBranch.Tracking
		if tracking.Revision == state.CurrentBranch.Revision {
			return nil
		}
		if project.LocalConfig.NoRebase {
			log.Warningf(ctx, "For project %s(%s), not merging your local branches due to its local-config\n\n", project.Name, relativePath)
			return nil
		}
		if err := scm.Merge(ctx, tracking.Name, gitutil.FfOnlyOpt(true)); err != nil {
			msg := fmt.Sprintf("For project %s(%s), not able to fast forward your local branch %q to %q\n\n", project.Name, relativePath, state.CurrentBranch.Name, tracking.Name)
			log.Errorf(ctx, "%s", msg)
			jiri.IncrementFailures(ctx)
		}
		return nil
	}

	branches := state.Branches
	if !rebaseAll {
		branches = []BranchState{state.CurrentBranch}
	}
	branchMap := make(map[string]BranchState)
	for _, branch := range branches {
		branchMap[branch.Name] = branch
	}
	rebaseUntrackedMessage := false
	headRevision, err := GetHeadRevision(project)
	if err != nil {
		return err
	}
	branchesContainingHead, err := scm.ListBranchesContainingRef(ctx, headRevision)
	if err != nil {
		return err
	}
	for _, branch := range branches {
		tracking := branch.Tracking
		circularDependencyMap := make(map[string]bool)
		circularDependencyMap[branch.Name] = true
		rebase := true
		if tracking != nil {
			circularDependencyMap[tracking.Name] = true
			_, ok := branchMap[tracking.Name]
			for ok {
				t := branchMap[tracking.Name].Tracking
				if t == nil {
					break
				}
				if circularDependencyMap[t.Name] {
					rebase = false
					msg := fmt.Sprintf("For project %s(%s), branch %q has circular dependency, not rebasing it.\n\n", project.Name, relativePath, branch.Name)
					log.Errorf(ctx, "%s", msg)
					jiri.IncrementFailures(ctx)
					break
				}
				circularDependencyMap[t.Name] = true
				tracking = t
				_, ok = branchMap[tracking.Name]
			}
		}
		if !rebase {
			continue
		}
		if tracking != nil { // tracked branch
			if branch.Revision == tracking.Revision {
				continue
			}
			if project.LocalConfig.NoRebase {
				log.Warningf(ctx, "For project %s(%s), not rebasing your local branches due to its local-config\n\n", project.Name, relativePath)
				break
			}
			if err := scm.Checkout(ctx, branch.Name); err != nil {
				msg := fmt.Sprintf("For project %s(%s), not able to rebase your local branch %q onto %q", project.Name, relativePath, branch.Name, tracking.Name)
				msg += "\nPlease do it manually\n\n"
				log.Errorf(ctx, "%s", msg)
				jiri.IncrementFailures(ctx)
				continue
			}
			rebaseSuccess, err := tryRebase(ctx, project, tracking.Name)
			if err != nil {
				return err
			}
			if rebaseSuccess {
				log.Debugf(ctx, "For project %q, rebased your local branch %q on %q", project.Name, branch.Name, tracking.Name)
			} else {
				msg := fmt.Sprintf("For project %s(%s), not able to rebase your local branch %q onto %q", project.Name, relativePath, branch.Name, tracking.Name)
				msg += "\nPlease do it manually\n\n"
				log.Errorf(ctx, "%s", msg)
				jiri.IncrementFailures(ctx)
			}
			continue
		}

		if branchesContainingHead[branch.Name] {
			continue
		}
		if rebaseUntracked {
			if project.LocalConfig.NoRebase {
				log.Warningf(ctx, "For project %s(%s), not rebasing your local branches due to its local-config\n\n", project.Name, relativePath)
				break
			}

			if err := scm.Checkout(ctx, branch.Name); err != nil {
				msg := fmt.Sprintf("For project %s(%s), not able to rebase your untracked branch %q onto JIRI_HEAD.", project.Name, relativePath, branch.Name)
				msg += "\nPlease do it manually\n\n"
				log.Errorf(ctx, "%s", msg)
				jiri.IncrementFailures(ctx)
				continue
			}
			rebaseSuccess, err := tryRebase(ctx, project, headRevision)
			if err != nil {
				return err
			}
			if rebaseSuccess {
				log.Debugf(ctx, "For project %q, rebased your untracked branch %q on %q", project.Name, branch.Name, headRevision)
			} else {
				msg := fmt.Sprintf("For project %s(%s), not able to rebase your untracked branch %q onto JIRI_HEAD.", project.Name, relativePath, branch.Name)
				msg += "\nPlease do it manually\n\n"
				log.Errorf(ctx, "%s", msg)
				jiri.IncrementFailures(ctx)
			}
		} else if !rebaseUntrackedMessage {
			// Post this message only once
			rebaseUntrackedMessage = true
			gitCommand := color.FromContext(ctx).Yellow("git -C %q checkout %s && git -C %q rebase %s", relativePath, branch.Name, relativePath, headRevision)
			msg := fmt.Sprintf("For Project %q, branch %q does not track any remote branch.", project.Name, branch.Name)
			msg += "\nTo rebase it update with -rebase-untracked flag, or to rebase it manually run"
			msg += fmt.Sprintf("\n%s\n\n", gitCommand)
			log.Warningf(ctx, "%s", msg)
		}
	}
	return nil
}

// setRemoteHeadRevisions set the repo statuses from remote for
// projects at HEAD so we can detect when a local project is already
// up-to-date.
func setRemoteHeadRevisions(ctx context.Context, remoteProjects Projects, localProjects Projects) error {
	checkout := jiri.CheckoutFromContext(ctx)
	jiri.TimerPush(ctx, "Set Remote Revisions")
	defer jiri.TimerPop(ctx)

	keys := make(chan ProjectKey, len(remoteProjects))
	updatedRemotes := make(chan Project, len(remoteProjects))
	errs := make(chan error, len(remoteProjects))
	var wg sync.WaitGroup

	for i := uint(0); i < checkout.Jobs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for key := range keys {
				local := localProjects[key]
				remote := remoteProjects[key]
				scm := gitutil.New(ctx, gitutil.RootDirOpt(local.Path))
				b := "main"
				if remote.RemoteBranch != "" {
					b = remote.RemoteBranch
				}
				rev, err := scm.CurrentRevisionForRef(ctx, "remotes/origin/"+b)
				if err != nil {
					errs <- err
					return
				}
				remote.Revision = rev
				updatedRemotes <- remote
			}
		}()
	}

	for key, local := range localProjects {
		remote, ok := remoteProjects[key]
		// Don't update when project has pinned revision or its remote has changed
		if !ok || remote.Revision != "HEAD" || local.Remote != remote.Remote {
			continue
		}
		keys <- key
	}

	close(keys)
	wg.Wait()
	close(updatedRemotes)
	close(errs)

	for remote := range updatedRemotes {
		remoteProjects[remote.Key()] = remote
	}

	return errFromChannel(errs)
}

func updateOrCreateCache(ctx context.Context, dir, remote, branch, revision string, depth int) error {
	checkout := jiri.CheckoutFromContext(ctx)
	refspec := "+refs/heads/*:refs/heads/*"
	if depth > 0 {
		// Shallow cache, fetch only manifest tracked remote branch
		refspec = fmt.Sprintf("+refs/heads/%s:refs/heads/%s", branch, branch)
	}
	errCacheCorruption := errors.New("git cache corrupted")
	updateCache := func() error {
		scm := gitutil.New(ctx, gitutil.RootDirOpt(dir))
		// Test if git cache is intact
		var objectsDir string
		if checkout.PartialCloneFilter(remote) != "" {
			// Partial clones do not use --bare so objects is in .git/
			gitDir, err := scm.AbsoluteGitDir(ctx)
			if err != nil {
				return err
			}
			objectsDir = filepath.Join(gitDir, "objects")
		} else {
			objectsDir = filepath.Join(dir, "objects")
		}
		if _, err := os.Stat(objectsDir); err != nil {
			log.Warningf(ctx, "could not access objects directory under git cache directory %q due to error: %v", dir, err)
			return errCacheCorruption
		}
		if err := scm.Config(ctx, "--remove-section", "remote.origin"); err != nil {
			log.Warningf(ctx, "purge git config failed under git cache directory %q due to error: %v", dir, err)
			return errCacheCorruption
		}
		if err := scm.Config(ctx, "remote.origin.url", remote); err != nil {
			log.Warningf(ctx, "set remote.origin.url failed under git cache directory %q due to error: %v", dir, err)
			return errCacheCorruption
		}
		if err := scm.Config(ctx, "--replace-all", "remote.origin.fetch", refspec); err != nil {
			log.Warningf(ctx, "set remote.origin.fetch failed under git cache directory %q due to error: %v", dir, err)
			return errCacheCorruption
		}
		// Configure the cache to automatically prune remote-tracking branches
		// and tags. This prevents stale tags deleted on the remote from
		// accumulating in the shared local cache and causing gradual disk and
		// reference-parsing bloat.
		if err := scm.Config(ctx, "fetch.prune", "true"); err != nil {
			log.Warningf(ctx, "set fetch.prune failed under git cache directory %q due to error: %v", dir, err)
			return errCacheCorruption
		}
		if err := scm.Config(ctx, "fetch.pruneTags", "true"); err != nil {
			log.Warningf(ctx, "set fetch.pruneTags failed under git cache directory %q due to error: %v", dir, err)
			return errCacheCorruption
		}
		if filter := checkout.PartialCloneFilter(remote); filter != "" {
			if err := scm.AddOrReplacePartialRemote(ctx, "origin", remote, filter); err != nil {
				return err
			}
		}
		msg := fmt.Sprintf("Updating cache: %q", dir)
		task := log.FromContext(ctx).AddTaskMsg("%s", msg)
		defer task.Done()
		t := log.FromContext(ctx).TrackTime("%s", msg)
		defer t.Done()
		// Cache already present, update it
		// TODO : update this after implementing FetchAll using g
		if scm.IsRevAvailable(ctx, remote, revision) {
			log.Debugf(ctx, "%s(%s) cache up-to-date; skipping\n", remote, dir)
			return nil
		}
		// We need to explicitly specify the ref for fetch to update in case
		// the cache was created with a previous version and uses "refs/*"
		if err := retry.Function(ctx, func() error {
			// Use --update-head-ok here to force fetch to update the current branch.
			// This is used in the case of a partial clone having a working tree
			// checked out in the cache.
			fetchOpts := []gitutil.FetchOpt{
				gitutil.DepthOpt(depth),
				gitutil.PruneOpt(true),
				gitutil.UpdateShallowOpt(true),
				gitutil.UpdateHeadOkOpt(true),
				// Always fetch with force in mirror cache updates to
				// automatically overwrite and resolve branch or tag clobbering
				// rejections (e.g., if a tag was force-updated on the remote)
				// without crashing the sync.
				gitutil.ForceOpt(true),
			}
			if err := scm.FetchRefspec(ctx, "origin", refspec, fetchOpts...); err != nil {
				return err
			}
			// If the desired revision is not available after a branch fetch,
			// fall back to fetching tags with force. Skip this fallback if the
			// revision is "HEAD", as HEAD is a branch reference and is
			// guaranteed to be up-to-date after branch fetch.
			if depth == 0 && revision != "HEAD" && !scm.IsRevAvailable(ctx, remote, revision) {
				log.Debugf(ctx, "Revision %s not available after branch fetch for project %s, trying tag fetch fallback", revision, remote)
				if err := scm.FetchRefspec(ctx, "origin", refspec, append(fetchOpts, gitutil.TagsOpt(true))...); err != nil {
					return err
				}
			}
			if checkout.PartialCloneFilter(remote) != "" {
				if err := scm.Checkout(ctx, revision, gitutil.DetachOpt(true), gitutil.ForceOpt(true)); err != nil {
					return err
				}
			}
			return nil
		}, fmt.Sprintf("Fetching for %s:%s", dir, refspec),
			retry.AttemptsOpt(checkout.Attempts)); err != nil {
			return err
		}
		return nil
	}

	createCache := func() error {
		// Create cache
		// TODO : If we in future need to support two projects with same remote url,
		// one with shallow checkout and one with full, we should create two caches
		msg := fmt.Sprintf("Creating cache: %q", dir)
		task := log.FromContext(ctx).AddTaskMsg("%s", msg)
		defer task.Done()
		t := log.FromContext(ctx).TrackTime("%s", msg)
		defer t.Done()

		opts := []gitutil.CloneOpt{gitutil.DepthOpt(depth)}
		if filter := checkout.PartialCloneFilter(remote); filter != "" {
			opts = append(opts, gitutil.NoCheckoutOpt(true), gitutil.PartialFilterOpt(filter))
		} else {
			opts = append(opts, gitutil.BareOpt(true))
		}
		if err := gitutil.New(ctx).Clone(ctx, remote, dir, opts...); err != nil {
			return err
		}

		git := gitutil.New(ctx, gitutil.RootDirOpt(dir))
		if checkout.PartialCloneFilter(remote) != "" {
			if err := git.Checkout(ctx, revision, gitutil.DetachOpt(true), gitutil.ForceOpt(true)); err != nil {
				return err
			}
		}
		// We need to explicitly specify the ref for fetch to update the bare
		// repository.
		if err := git.Config(ctx, "remote.origin.fetch", refspec); err != nil {
			return err
		}
		if err := git.Config(ctx, "uploadpack.allowFilter", "true"); err != nil {
			return err
		}
		return updateCache()
	}

	if isPathDir(dir) {
		if err := updateCache(); err != nil {
			// A git command that failed because of cancellation looks like
			// cache corruption, but must not cause the cache to be wiped.
			if ctx.Err() != nil {
				return err
			}
			if err == errCacheCorruption {
				log.Warningf(ctx, "Updating git cache %q failed due to cache corruption, cache will be cleared", dir)
				if err := os.RemoveAll(dir); err != nil {
					return fmt.Errorf("failed to clear cache dir %q due to error: %v", dir, err)
				}
				return createCache()
			}
			return err
		}
		return nil
	}

	return createCache()
}

// updateCache creates the cache or updates it if already present.
func updateCache(ctx context.Context, remoteProjects Projects) error {
	checkout := jiri.CheckoutFromContext(ctx)
	jiri.TimerPush(ctx, "update cache")
	defer jiri.TimerPop(ctx)
	if checkout.Cache == "" {
		return nil
	}

	errs := make(chan error, len(remoteProjects))
	var wg sync.WaitGroup
	processingPath := make(map[string]*sync.Mutex)
	fetchLimit := make(chan struct{}, checkout.Jobs)
	for _, project := range remoteProjects {
		if cacheDirPath, err := project.CacheDirPath(ctx); err == nil {
			if processingPath[cacheDirPath] == nil {
				processingPath[cacheDirPath] = &sync.Mutex{}
			}
			if err := project.fillDefaults(); err != nil {
				errs <- err
				continue
			}
			fetchLimit <- struct{}{}
			// Check after acquiring a slot, since the command may have been
			// canceled while waiting for one.
			if err := ctx.Err(); err != nil {
				<-fetchLimit
				errs <- err
				break
			}
			wg.Add(1)
			go func(dir, remote string, depth int, branch, revision string, cacheMutex *sync.Mutex) {
				cacheMutex.Lock()
				defer func() { <-fetchLimit }()
				defer wg.Done()
				defer cacheMutex.Unlock()
				remote = rewriteRemote(ctx, remote)
				if err := updateOrCreateCache(ctx, dir, remote, branch, revision, depth); err != nil {
					errs <- err
					return
				}
			}(cacheDirPath, project.Remote, project.HistoryDepth, project.RemoteBranch, project.Revision, processingPath[cacheDirPath])
		} else {
			errs <- err
		}
	}
	wg.Wait()
	close(errs)

	return errFromChannel(errs)
}

func fetchLocalProjects(ctx context.Context, localProjects, remoteProjects Projects) error {
	checkout := jiri.CheckoutFromContext(ctx)
	jiri.TimerPush(ctx, "fetch local projects")
	defer jiri.TimerPop(ctx)
	fetchLimit := make(chan struct{}, checkout.Jobs)
	errs := make(chan error, len(localProjects))
	var wg sync.WaitGroup
	for key, project := range localProjects {
		if r, ok := remoteProjects[key]; ok {
			if project.LocalConfig.Ignore || project.LocalConfig.NoUpdate {
				log.Warningf(ctx, "Not updating remotes for project %s(%s) due to its local-config\n\n", project.Name, project.Path)
				continue
			}
			// Don't fetch when remote url has changed as that may cause fetch to fail
			if r.Remote != project.Remote {
				continue
			}
			fetchLimit <- struct{}{}
			// Check after acquiring a slot, since the command may have been
			// canceled while waiting for one.
			if err := ctx.Err(); err != nil {
				<-fetchLimit
				errs <- err
				break
			}
			wg.Add(1)
			project.HistoryDepth = r.HistoryDepth
			go func(project Project, r Project) {
				defer func() { <-fetchLimit }()
				defer wg.Done()

				if sha1Re.MatchString(r.Revision) {
					scm := gitutil.New(ctx, gitutil.RootDirOpt(project.Path))
					if scm.IsRevAvailable(ctx, r.Remote, r.Revision) {
						log.Debugf(ctx, "Revision %s already available for project %s, skipping fetch", r.Revision, project.Name)
						return
					}
				}

				task := log.FromContext(ctx).AddTaskMsg("Fetching remotes for project %q", project.Name)
				defer task.Done()
				if err := fetchAll(ctx, project); err != nil {
					errs <- fmt.Errorf("fetch failed for %v: %v", project.Name, err)
					return
				}
			}(project, r)
		}
	}
	wg.Wait()
	close(errs)

	return errFromChannel(errs)
}

// FilterPackagesByName removes packages in place given a list of CIPD package names.
func FilterPackagesByName(ctx context.Context, pkgs Packages, pkgsToSkip []string) {
	if len(pkgsToSkip) == 0 {
		return
	}
	jiri.TimerPush(ctx, "filter packages by name")
	defer jiri.TimerPop(ctx)
	pkgsSet := make(map[string]bool)
	for _, p := range pkgsToSkip {
		pkgsSet[p] = true
	}
	for k, v := range pkgs {
		if _, ok := pkgsSet[v.Name]; ok {
			delete(pkgs, k)
		}
	}
}

// FilterOptionalProjectsPackages removes projects and packages in place if the Optional field is true and
// attributes in attrs does not match the Attributes field. Currently "match" means the intersection of
// both attributes is not empty.
func FilterOptionalProjectsPackages(ctx context.Context, attrs string, projects Projects, pkgs Packages) error {
	allowedAttrs := newAttributes(attrs)

	for k, v := range projects {
		if !v.ComputedAttributes.IsEmpty() {
			if v.ComputedAttributes == nil {
				return fmt.Errorf("project %+v should have valid ComputedAttributes, but it is nil", v)
			}
			if !allowedAttrs.Match(v.ComputedAttributes) {
				log.Debugf(ctx, "project %q is filtered (%s:%s)", v.Name, v.ComputedAttributes, allowedAttrs)
				delete(projects, k)
			}
		}
	}

	for k, v := range pkgs {
		if !v.ComputedAttributes.IsEmpty() {
			if v.ComputedAttributes == nil {
				return fmt.Errorf("package %+v should have valid ComputedAttributes, but it is nil", v)
			}
			if !allowedAttrs.Match(v.ComputedAttributes) {
				log.Debugf(ctx, "package %q is filtered (%s:%s)", v.Name, v.ComputedAttributes, allowedAttrs)
				delete(pkgs, k)
			}
		}
	}
	return nil
}

func updateProjects(ctx context.Context, localProjects, remoteProjects Projects, hooks Hooks, pkgs Packages, snapshot bool, params UpdateUniverseParams) error {
	checkout := jiri.CheckoutFromContext(ctx)
	jiri.TimerPush(ctx, "update projects")
	defer jiri.TimerPop(ctx)

	packageFetched := false
	hookRun := false
	defer func() {
		if params.FetchPackages && !packageFetched {
			log.Infof(ctx, "Jiri packages are not fetched due to fatal errors when updating projects.")
		}
		if params.RunHooks && !hookRun {
			log.Infof(ctx, "Jiri hooks are not run due to fatal errors when updating projects or packages")
		}
	}()

	// filter optional projects
	if err := FilterOptionalProjectsPackages(ctx, checkout.FetchingAttrs, remoteProjects, pkgs); err != nil {
		return err
	}
	FilterPackagesByName(ctx, pkgs, params.PackagesToSkip)

	if err := updateCache(ctx, remoteProjects); err != nil {
		return err
	}
	if err := fetchLocalProjects(ctx, localProjects, remoteProjects); err != nil {
		return err
	}
	states, err := GetProjectStates(ctx, localProjects, false)
	if err != nil {
		return err
	}
	if err := setRemoteHeadRevisions(ctx, remoteProjects, localProjects); err != nil {
		return err
	}

	ops, err := computeOperations(ctx, localProjects, remoteProjects, states, params.RebaseTracked, params.RebaseUntracked, params.RebaseAll, snapshot, params.LocalManifestProjects)
	if err != nil {
		return err
	}

	batchOps := append(operations(nil), ops...)
	for len(batchOps) > 0 {
		batch := operations{batchOps[0]}
		opType := fmt.Sprintf("%T", batchOps[0])
		batchOps = batchOps[1:]
		for len(batchOps) > 0 && opType == fmt.Sprintf("%T", batchOps[0]) {
			batch = append(batch, batchOps[0])
			batchOps = batchOps[1:]
		}
		for _, op := range batch {
			if err := op.Test(ctx); err != nil {
				return err
			}
		}
		if err := runBatch(ctx, params.GC, batch); err != nil {
			return err
		}
	}

	jiri.TimerPush(ctx, "jiri revision files")
	// Check if the user has `git-remote-sso` on $PATH, this indicates the user is a Googler
	// and should be pushing with the sso:// protocol.
	hasSso := false
	if _, err := exec.LookPath("git-remote-sso"); err == nil {
		hasSso = true
	}

	var eg errgroup.Group
	for _, op := range ops {
		project := op.Project()
		eg.Go(func() error {
			if project.LocalConfig.Ignore || project.LocalConfig.NoUpdate {
				return nil
			}
			// If project directory no longer exist, it was deleted.
			if _, err := os.Stat(project.Path); err != nil {
				if !os.IsNotExist(err) {
					return err
				}
				return nil
			}
			if !checkout.IsWorktree() {
				if err := project.setDefaultConfigs(ctx); err != nil {
					return err
				}
			}
			if err := project.writeJiriRevisionFiles(ctx); err != nil {
				return err
			}
			if !checkout.IsWorktree() {
				if err := project.setupDefaultPushTarget(ctx); err != nil {
					return err
				}
				if hasSso {
					if err := project.setupPushURL(ctx); err != nil {
						return err
					}
				}
			}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return err
	}
	jiri.TimerPop(ctx)

	jiri.TimerPush(ctx, "jiri project flag files")

	if err := WriteProjectFlags(ctx, remoteProjects); err != nil {
		log.Errorf(ctx, "failures in write jiri project flag files: %v", err)
	}
	jiri.TimerPop(ctx)

	if !params.SkipStatus {
		if projectStatuses, err := getProjectStatus(ctx, remoteProjects); err != nil {
			return fmt.Errorf("Error getting project status: %s", err)
		} else if len(projectStatuses) != 0 {
			msg := "Projects with local changes and/or not on JIRI_HEAD:"
			for _, p := range projectStatuses {
				relativePath, err := filepath.Rel(checkout.Cwd, p.Project.Path)
				if err != nil {
					// Just use the full path if an error occurred.
					relativePath = p.Project.Path
				}
				msg = fmt.Sprintf("%s\n%s (%s):", msg, p.Project.Name, relativePath)
				if p.HasChanges {
					if log.FromContext(ctx).LoggerLevel >= log.DebugLevel {
						msg = fmt.Sprintf("%s (%s: %s)", msg, color.FromContext(ctx).Yellow("Has changes"), p.Changes)
					} else {
						msg = fmt.Sprintf("%s (%s)", msg, color.FromContext(ctx).Yellow("Has changes"))
					}
				}
				if !p.IsOnJiriHead {
					msg = fmt.Sprintf("%s (%s)", msg, color.FromContext(ctx).Yellow("Not on JIRI_HEAD"))
				}
			}
			log.Warningf(ctx, "%s\n\nTo force an update to JIRI_HEAD, you may run 'jiri runp git checkout JIRI_HEAD'", msg)
		}
	}

	if params.FetchPackages {
		packageFetched = true
		if len(pkgs) > 0 {
			if err := FetchPackages(ctx, pkgs, params.FetchPackagesTimeout); err != nil {
				return err
			}
		}
	}

	// Generate snapshot before running hooks so hooks can depend on the snapshot
	if err := WriteUpdateHistorySnapshot(ctx, hooks, pkgs, params.LocalManifestProjects); err != nil {
		return err
	}

	if params.RunHooks {
		hookRun = true
		if err := RunHooks(ctx, hooks, params.RunHookTimeout); err != nil {
			return err
		}
	}

	if params.GC {
		if err := PackageGC(ctx); err != nil {
			log.Warningf(ctx, "Package garbage collection failed: %v", err)
		}
	}

	if !checkout.KeepGitHooks {
		return applyGitHooks(ctx, ops)
	}
	log.Warningf(ctx, "Git hooks are not updated. If you would like to update git hooks for all projects, please run 'jiri init -keep-git-hooks=false'.")
	return nil
}

func runBatch(ctx context.Context, gc bool, ops operations) error {
	switch ops[0].(type) {
	case deleteOperation:
		deleteOps := []deleteOperation{}
		for _, op := range ops {
			deleteOps = append(deleteOps, op.(deleteOperation))
		}
		if err := runDeleteOperations(ctx, deleteOps, gc); err != nil {
			return err
		}
	case changeRemoteOperation:
		if err := runCommonOperations(ctx, ops, log.DebugLevel); err != nil {
			return err
		}
	case moveOperation:
		moveOps := []moveOperation{}
		for _, op := range ops {
			moveOps = append(moveOps, op.(moveOperation))
		}
		if err := runMoveOperations(ctx, moveOps); err != nil {
			return err
		}
	case updateOperation:
		if err := runCommonOperations(ctx, ops, log.DebugLevel); err != nil {
			return err
		}
	case createOperation:
		createOps := []createOperation{}
		for _, op := range ops {
			createOps = append(createOps, op.(createOperation))
		}
		if err := runCreateOperations(ctx, createOps); err != nil {
			return err
		}
	case nullOperation:
		if err := runCommonOperations(ctx, ops, log.TraceLevel); err != nil {
			return err
		}
	}
	return nil
}

type ProjectStatus struct {
	Project      Project
	HasChanges   bool
	IsOnJiriHead bool
	Changes      string
}

func getProjectStatus(ctx context.Context, ps Projects) ([]ProjectStatus, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	jiri.TimerPush(ctx, "jiri status")
	defer jiri.TimerPop(ctx)
	workQueue := make(chan Project, len(ps))
	projectStatuses := make(chan ProjectStatus, len(ps))
	errs := make(chan error, len(ps))
	var wg sync.WaitGroup
	for _, project := range ps {
		workQueue <- project
	}
	close(workQueue)
	for i := uint(0); i < checkout.Jobs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for project := range workQueue {
				if project.LocalConfig.Ignore || project.LocalConfig.NoUpdate {
					continue
				}
				scm := gitutil.New(ctx, gitutil.RootDirOpt(project.Path))
				diff, err := scm.FilesWithUncommittedChanges(ctx)
				if err != nil {
					errs <- fmt.Errorf("Cannot get uncommitted changes for project %q: %s", project.Name, err)
					continue
				}
				uncommitted := false
				var changes bytes.Buffer
				if len(diff) != 0 {
					uncommitted = true
					for _, item := range diff {
						changes.WriteString(item + "\n")
					}
					changes.Truncate(changes.Len() - 1)
				}

				isOnJiriHead, err := project.IsOnJiriHead(ctx)
				if err != nil {
					errs <- err
					continue
				}
				if uncommitted || !isOnJiriHead {
					projectStatuses <- ProjectStatus{project, uncommitted, isOnJiriHead, changes.String()}
				}
			}
		}()
	}
	wg.Wait()
	close(projectStatuses)
	close(errs)

	var psa []ProjectStatus
	for projectStatus := range projectStatuses {
		psa = append(psa, projectStatus)
	}
	return psa, errFromChannel(errs)
}

// writeMetadata stores the given project metadata in the directory
// identified by the given path.
func writeMetadata(ctx context.Context, project Project, dir string) (e error) {
	// For submodules, .git directory does not exist.
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		err := os.Mkdir(dir, os.ModePerm)
		if err != nil {
			return err
		}
	}
	gitDir, err := project.CommonGitDir(ctx)
	if err != nil {
		return err
	}
	metadataDir := filepath.Join(gitDir, jiri.ProjectMetaDir)
	if err := os.MkdirAll(metadataDir, os.FileMode(0755)); err != nil {
		return fmtError(err)
	}
	metadataFile := filepath.Join(metadataDir, jiri.ProjectMetaFile)
	return project.ToFile(ctx, metadataFile)
}

func writeAttributesJSON(ctx context.Context) error {
	checkout := jiri.CheckoutFromContext(ctx)
	attrs := make([]string, 0)
	for k := range newAttributes(checkout.FetchingAttrs) {
		attrs = append(attrs, k)
	}
	jsonData, err := json.MarshalIndent(&attrs, "", "    ")
	if err != nil {
		return err
	}
	jsonFile := filepath.Join(checkout.RootMetaDir(), jiri.AttrsJSON)
	if err := SafeWriteFile(ctx, jsonFile, jsonData); err != nil {
		return err
	}
	log.Debugf(ctx, "package optional attributes written to %s", jsonFile)
	return nil
}

type ProjectTree struct {
	project  *Project
	Children map[string]*ProjectTree
}

type ProjectTreeRoot struct {
	Root    *ProjectTree
	Dropped Projects
}

func GenerateSubmoduleTree(ctx context.Context, projects Projects) ([]Project, *ProjectTreeRoot, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	projEntries := make([]Project, len(projects))

	// relativize the paths and copy projects from map to slice for sorting.
	i := 0
	for _, v := range projects {
		relPath, err := makePathRel(checkout.Root, v.Path)
		if err != nil {
			return nil, nil, err
		}
		v.Path = relPath
		projEntries[i] = v
		i++
	}
	sort.Slice(projEntries, func(i, j int) bool {
		return projEntries[i].Path+string(filepath.Separator) < projEntries[j].Path+string(filepath.Separator)
	})

	// Create path prefix tree to collect all nested projects
	root := ProjectTree{nil, make(map[string]*ProjectTree)}
	treeRoot := ProjectTreeRoot{&root, make(Projects)}
	for _, v := range projEntries {
		if err := treeRoot.add(ctx, v); err != nil {
			return nil, nil, err
		}
	}
	return projEntries, &treeRoot, nil
}

func (p *ProjectTreeRoot) add(ctx context.Context, proj Project) error {
	if p == nil || p.Root == nil {
		return errors.New("add called with nil root pointer")
	}

	if proj.Path == "." || proj.Path == "" || proj.Path == string(filepath.Separator) {
		// Skip fuchsia.git project
		p.Dropped[proj.Key()] = proj
		return nil
	}

	// git submodule does not support one submodule to be placed under the path
	// of another submodule, therefore, it is necessary to detect nested
	// projects in jiri manifests and drop them from gitmodules file.
	//
	// The nested project detection is based on only 1 rule:
	// If the path of project A (pathA) is the parent directory of project B,
	// project B will be considered as nested under project A. It will be recorded
	// in "dropped" map.
	//
	// Due to the introduction of fuchsia.git, based on the rule above, all
	// other projects will be considered as nested project under fuchsia.git,
	// therefore, fuchsia.git is excluded in this detection process.
	//
	// The detection algorithm works in following ways:
	//
	// Assuming we have two project: "projA" and "projB", "projA" is located at
	// "$JIRI_ROOT/a" and projB is located as "$JIRI_ROOT/b/c".
	// The projectTree will look like the following chart:
	//
	//                   a    +-------+
	//               +--------+ projA |
	//               |        +-------+
	// +---------+   |
	// |nil(root)+---+
	// +---------+   |
	//               |   b    +-------+   c   +-------+
	//               +--------+  nil  +-------+ projB |
	//                        +-------+       +-------+
	//
	// The text inside each block represents the projectTree.project field,
	// each edge represents a key of projectTree.children field.
	//
	// Assuming we adds project "projC" whose path is "$JIRI_ROOT/a/d", it will
	// be dropped as the children of root already have key "a" and
	// children["a"].project is not pointed to nil, which means "projC" is
	// nested under "projA".
	//
	// Assuming we adds project "projD" whose path is "$JIRI_ROOT/d", it will
	// be added successfully since root.children does not have key "d" yet,
	// which means "projD" is not nested under any known project and no project
	// is currently nested under "projD" yet.
	//
	// Assuming we adds project "projE" whose path is "$JIRI_ROOT/b", it will
	// be added successfully and "projB" will be dropped. The reason is that
	// root.children["b"].project is nil but root.children["b"].children is not
	// empty, so any projects that can be reached from root.children["b"]
	// should be dropped as they are nested under "projE".
	elmts := strings.Split(proj.Path, string(filepath.Separator))
	pin := p.Root
	for i := 0; i < len(elmts); i++ {
		if child, ok := pin.Children[elmts[i]]; ok {
			if child.project != nil {
				// proj is nested under next.project, drop proj
				log.Debugf(ctx, "project %q:%q nested under project %q:%q", proj.Path, proj.Remote, proj.Path, child.project.Remote)
				p.Dropped[proj.Key()] = proj
				return nil
			}
			pin = child
		} else {
			child = &ProjectTree{nil, make(map[string]*ProjectTree)}
			pin.Children[elmts[i]] = child
			pin = child
		}
	}
	if len(pin.Children) != 0 {
		// There is one or more project nested under proj.
		log.Debugf(ctx, "following project nested under project %q:%q", proj.Path, proj.Remote)
		if err := p.prune(ctx, pin); err != nil {
			return err
		}
		log.Debugf(ctx, "\n")
	}
	pin.project = &proj
	return nil
}

func (p *ProjectTreeRoot) prune(ctx context.Context, node *ProjectTree) error {
	// Looking for projects nested under node using BFS
	workList := make([]*ProjectTree, 0)
	workList = append(workList, node)

	for len(workList) > 0 {
		item := workList[0]
		if item == nil {
			return errors.New("purgeLeaves encountered a nil node")
		}
		workList = workList[1:]
		if item.project != nil {
			p.Dropped[item.project.Key()] = *item.project
			log.Debugf(ctx, "\tnested project %q:%q", item.project.Path, item.project.Remote)
		}
		for _, v := range item.Children {
			workList = append(workList, v)
		}
	}

	// Purge leaves under node
	node.Children = make(map[string]*ProjectTree)
	return nil
}

func makePathRel(basepath, targpath string) (string, error) {
	if filepath.IsAbs(targpath) {
		relPath, err := filepath.Rel(basepath, targpath)
		if err != nil {
			return "", err
		}
		return relPath, nil
	}
	return targpath, nil
}
