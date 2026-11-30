// Copyright 2017 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"text/template"
	"time"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cipd"
	"go.fuchsia.dev/jiri/color"
	"go.fuchsia.dev/jiri/envvar"
	"go.fuchsia.dev/jiri/gitutil"
	"go.fuchsia.dev/jiri/log"
	"go.fuchsia.dev/jiri/osutil"
	"go.fuchsia.dev/jiri/retry"
)

//go:embed commit-msg
var commitMsgHookBytes []byte

// Manifest represents a setting used for updating the universe.
type Manifest struct {
	Version          string        `xml:"version,attr,omitempty"`
	Attributes       string        `xml:"attributes,attr,omitempty"`
	Imports          []Import      `xml:"imports>import"`
	LocalImports     []LocalImport `xml:"imports>localimport"`
	Projects         []Project     `xml:"projects>project"`
	ProjectOverrides []Project     `xml:"overrides>project"`
	ImportOverrides  []Import      `xml:"overrides>import"`
	Hooks            []Hook        `xml:"hooks>hook"`
	Packages         []Package     `xml:"packages>package"`
	XMLName          struct{}      `xml:"manifest"`
}

// ManifestFromBytes returns a manifest parsed from data, with defaults filled
// in.
func ManifestFromBytes(data []byte) (*Manifest, error) {
	m := new(Manifest)
	if len(data) > 0 {
		if err := xml.Unmarshal(data, m); err != nil {
			return nil, err
		}
	}
	if err := m.fillDefaults(); err != nil {
		return nil, err
	}
	return m, nil
}

// ManifestFromFile returns a manifest parsed from the contents of filename,
// with defaults filled in.
//
// Note that unlike ProjectFromFile, ManifestFromFile does not convert project
// paths to absolute paths because it's possible to load a manifest with a
// specific root directory different from checkout.Root.  The usual way to load a
// manifest is through LoadManifest, which does absolutize the paths, and uses
// the correct root directory.
func ManifestFromFile(ctx context.Context, filename string) (*Manifest, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, fmtError(err)
	}
	m, err := ManifestFromBytes(data)
	if err != nil {
		return nil, fmt.Errorf("invalid manifest %s: %v", filename, err)
	}
	return m, nil
}

var (
	newlineBytes        = []byte("\n")
	emptyImportsBytes   = []byte("\n  <imports></imports>\n")
	emptyProjectsBytes  = []byte("\n  <projects></projects>\n")
	emptyOverridesBytes = []byte("\n  <overrides></overrides>\n")
	emptyHooksBytes     = []byte("\n  <hooks></hooks>\n")
	emptyPackagesBytes  = []byte("\n  <packages></packages>\n")

	endElemBytes        = []byte("/>\n")
	endImportBytes      = []byte("></import>\n")
	endLocalImportBytes = []byte("></localimport>\n")
	endProjectBytes     = []byte("></project>\n")
	endHookBytes        = []byte("></hook>\n")
	endPackageBytes     = []byte("></package>\n")

	endProjectSoloBytes = []byte("></project>")
	endElemSoloBytes    = []byte("/>")
)

// deepCopy returns a deep copy of Manifest.
func (m *Manifest) deepCopy() *Manifest {
	x := new(Manifest)
	x.Imports = append([]Import(nil), m.Imports...)
	x.LocalImports = append([]LocalImport(nil), m.LocalImports...)
	x.Projects = append([]Project(nil), m.Projects...)
	x.ProjectOverrides = append([]Project(nil), m.ProjectOverrides...)
	x.ImportOverrides = append([]Import(nil), m.ImportOverrides...)
	x.Hooks = append([]Hook(nil), m.Hooks...)
	x.Packages = append([]Package(nil), m.Packages...)
	x.Version = m.Version
	x.Attributes = m.Attributes
	return x
}

// ToBytes returns m as serialized bytes, with defaults unfilled.
func (m *Manifest) ToBytes() ([]byte, error) {
	m = m.deepCopy() // avoid changing manifest when unfilling defaults.
	if err := m.unfillDefaults(); err != nil {
		return nil, err
	}
	data, err := xml.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("manifest xml.Marshal failed: %v", err)
	}
	// It's hard (impossible?) to get xml.Marshal to elide some of the empty
	// elements, or produce short empty elements, so we post-process the data.
	data = bytes.Replace(data, emptyImportsBytes, newlineBytes, -1)
	data = bytes.Replace(data, emptyProjectsBytes, newlineBytes, -1)
	data = bytes.Replace(data, emptyOverridesBytes, newlineBytes, -1)
	data = bytes.Replace(data, emptyHooksBytes, newlineBytes, -1)
	data = bytes.Replace(data, emptyPackagesBytes, newlineBytes, -1)
	data = bytes.Replace(data, endImportBytes, endElemBytes, -1)
	data = bytes.Replace(data, endLocalImportBytes, endElemBytes, -1)
	data = bytes.Replace(data, endProjectBytes, endElemBytes, -1)
	data = bytes.Replace(data, endHookBytes, endElemBytes, -1)
	data = bytes.Replace(data, endPackageBytes, endElemBytes, -1)
	if !bytes.HasSuffix(data, newlineBytes) {
		data = append(data, '\n')
	}
	return data, nil
}

// ToFile writes the manifest m to a file with the given filename, with
// defaults unfilled and all project paths relative to the jiri root.
func (m *Manifest) ToFile(ctx context.Context, filename string) error {
	checkout := jiri.CheckoutFromContext(ctx)
	// Replace absolute paths with relative paths to make it possible to move
	// the root directory locally.
	projects := []Project{}
	for _, project := range m.Projects {
		if err := project.relativizePaths(checkout.Root); err != nil {
			return err
		}
		projects = append(projects, project)
	}
	// Sort the packages, projects and hooks to ensure that the output of
	// "jiri snapshot" is deterministic.  Sorting the hooks by name allows
	// some control over the ordering of the hooks in case that is
	// necessary.
	sort.Sort(ProjectsByPath(projects))
	m.Projects = projects
	sort.Sort(PackagesByKey(m.Packages))
	sort.Sort(HooksByName(m.Hooks))
	data, err := m.ToBytes()
	if err != nil {
		return err
	}
	return SafeWriteFile(ctx, filename, data)
}

func (m *Manifest) fillDefaults() error {
	for index := range m.Imports {
		if err := m.Imports[index].fillDefaults(); err != nil {
			return err
		}
	}
	for index := range m.LocalImports {
		if err := m.LocalImports[index].validate(); err != nil {
			return err
		}
	}
	for index := range m.Projects {
		if err := m.Projects[index].fillDefaults(); err != nil {
			return err
		}
	}
	for index := range m.ProjectOverrides {
		if err := m.ProjectOverrides[index].fillDefaults(); err != nil {
			return err
		}
	}
	for index := range m.ImportOverrides {
		// overrideImport only copies literal revisions, so a revisionfrom
		// override would silently do nothing.
		if m.ImportOverrides[index].RevisionFrom != "" {
			return fmt.Errorf("import override %q: revisionfrom is not supported in overrides", m.ImportOverrides[index].Name)
		}
		if err := m.ImportOverrides[index].fillDefaults(); err != nil {
			return err
		}
	}
	for index := range m.Packages {
		if err := m.Packages[index].FillDefaults(); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manifest) unfillDefaults() error {
	for index := range m.Imports {
		if err := m.Imports[index].unfillDefaults(); err != nil {
			return err
		}
	}
	for index := range m.LocalImports {
		if err := m.LocalImports[index].validate(); err != nil {
			return err
		}
	}
	for index := range m.Projects {
		if err := m.Projects[index].unfillDefaults(); err != nil {
			return err
		}
	}
	for index := range m.ProjectOverrides {
		if err := m.ProjectOverrides[index].unfillDefaults(); err != nil {
			return err
		}
	}
	for index := range m.ImportOverrides {
		if err := m.ImportOverrides[index].unfillDefaults(); err != nil {
			return err
		}
	}
	for index := range m.Packages {
		if err := m.Packages[index].unfillDefaults(); err != nil {
			return err
		}
	}
	return nil
}

// Import represents a remote manifest import.
type Import struct {
	// Manifest file to use from the remote manifest project.
	Manifest string `xml:"manifest,attr,omitempty"`
	// Name is the name of the remote manifest project, used to determine the
	// project key.
	Name string `xml:"name,attr,omitempty"`
	// Remote is the remote manifest project to import.
	Remote string `xml:"remote,attr,omitempty"`
	// Revision is the revision to checkout.
	Revision string `xml:"revision,attr,omitempty"`
	// RevisionFrom is the path, relative to this manifest, of another manifest
	// in the same repository whose <import> with the same name and remote
	// supplies this import's revision. It lets two manifests share one pin
	// without having to keep two copies of it in sync.
	RevisionFrom string `xml:"revisionfrom,attr,omitempty"`
	// Root path, prepended to all project paths specified in the manifest file.
	Root    string   `xml:"root,attr,omitempty"`
	XMLName struct{} `xml:"import"`
	// Parent is the name of the parent import, if any.
	Parent string `xml:"-"`
}

func (i *Import) fillDefaults() error {
	if err := i.validate(); err != nil {
		return err
	}
	// Only default to HEAD if RevisionFrom is unset. Otherwise leave Revision
	// empty because ResolveRevisionFrom fills it in when the manifest is loaded.
	if i.Revision == "" && i.RevisionFrom == "" {
		i.Revision = "HEAD"
	}
	return nil
}

func (i *Import) RemoveDefaults() {
	if i.Revision == "HEAD" {
		i.Revision = ""
	}
}

func (i *Import) unfillDefaults() error {
	i.RemoveDefaults()
	return i.validate()
}

func (i *Import) validate() error {
	if i.Manifest == "" || i.Remote == "" {
		return fmt.Errorf("bad import: both manifest and remote must be specified")
	}
	if i.RevisionFrom != "" && i.Revision != "" {
		return fmt.Errorf("bad import %q: revision and revisionfrom are mutually exclusive", i.Name)
	}
	return nil
}

// ResolveRevisionFrom sets i.Revision from the matching <import> in source, the
// manifest that i.RevisionFrom points to. The source import must have the same
// name and remote, so a pin is never applied to a different repository, and
// must itself carry a literal revision, so references can't chain or cycle.
func (i *Import) ResolveRevisionFrom(source *Manifest) error {
	for _, other := range source.Imports {
		if other.Name != i.Name {
			continue
		}
		if other.Remote != i.Remote {
			return fmt.Errorf("import %q: revisionfrom %q has remote %q, want %q", i.Name, i.RevisionFrom, other.Remote, i.Remote)
		}
		if other.RevisionFrom != "" {
			return fmt.Errorf("import %q: revisionfrom %q must point to an import with a literal revision, not another revisionfrom", i.Name, i.RevisionFrom)
		}
		// An unpinned source would silently make this import track the
		// remote's main branch.
		if other.Revision == "" || other.Revision == "HEAD" {
			return fmt.Errorf("import %q: revisionfrom %q must point to an import with a literal revision", i.Name, i.RevisionFrom)
		}
		i.Revision = other.Revision
		i.RevisionFrom = ""
		return nil
	}
	return fmt.Errorf("import %q: revisionfrom %q has no import named %q", i.Name, i.RevisionFrom, i.Name)
}

func (i *Import) toProject(path string) (Project, error) {
	p := Project{
		Name:     i.Name,
		Path:     path,
		Remote:   i.Remote,
		Revision: i.Revision,
	}
	err := p.fillDefaults()
	return p, err
}

// ProjectKey returns the unique ProjectKey for the imported project.
func (i *Import) ProjectKey() ProjectKey {
	return MakeProjectKey(i.Name, i.Remote)
}

// projectKeyFileName returns a file name based on the ProjectKey.
func (i *Import) projectKeyFileName() string {
	// TODO(toddw): Disallow weird characters from project names.
	hash := fnv.New64a()
	_, _ = io.WriteString(hash, i.ProjectKey().String())
	return fmt.Sprintf("%s_%x", i.Name, hash.Sum64())
}

// cycleKey returns a key based on the remote and manifest, used for
// cycle-detection.  It's only valid for new-style remote imports; it's empty
// for the old-style local imports.
func (i *Import) cycleKey() string {
	if i.Remote == "" {
		return ""
	}
	// We don't join the remote and manifest with a slash or any other url-safe
	// character, since that might not be unique.  E.g.
	//   remote:   https://foo.com/a/b    remote:   https://foo.com/a
	//   manifest: c                      manifest: b/c
	// In both cases, the key would be https://foo.com/a/b/c.
	return i.Remote + " + " + i.Manifest
}

func (i *Import) update(o *Import) {
	if o.Manifest != "" {
		i.Manifest = o.Manifest
	}
	if o.Name != "" {
		i.Name = o.Name
	}
	if o.Remote != "" {
		i.Remote = o.Remote
	}
	if o.Revision != "" {
		i.Revision = o.Revision
	}
	if o.Root != "" {
		i.Root = o.Root
	}
}

// LocalImport represents a local manifest import.
type LocalImport struct {
	// Manifest file to import from.
	File    string   `xml:"file,attr,omitempty"`
	XMLName struct{} `xml:"localimport"`
}

func (i *LocalImport) validate() error {
	if i.File == "" {
		return fmt.Errorf("bad localimport: must specify file: %+v", *i)
	}
	return nil
}

type LocalConfig struct {
	Ignore   bool     `xml:"ignore"`
	NoUpdate bool     `xml:"no-update"`
	NoRebase bool     `xml:"no-rebase"`
	XMLName  struct{} `xml:"config"`
}

// Reads localConfig from given reader. Returns incorrect bytes
func (lc *LocalConfig) ReadFrom(r io.Reader) (int64, error) {
	return 1, xml.NewDecoder(r).Decode(lc)
}

func LocalConfigFromFile(ctx context.Context, filename string) (LocalConfig, error) {
	var lc LocalConfig
	f, err := os.Open(filename)
	if os.IsNotExist(err) {
		return lc, nil
	} else if err != nil {
		return lc, fmtError(err)
	}
	_, err = lc.ReadFrom(f)
	return lc, err
}

// Writes the localConfig to given writer. Returns incorrect bytes
func (lc *LocalConfig) WriteTo(writer io.Writer) (int64, error) {
	encoder := xml.NewEncoder(writer)
	encoder.Indent("", " ")
	return 1, encoder.Encode(lc)
}

func (lc *LocalConfig) ToFile(ctx context.Context, filename string) error {
	if err := os.MkdirAll(filepath.Dir(filename), 0755); err != nil {
		return fmtError(err)
	}
	writer, err := os.Create(filename)
	if err != nil {
		return fmtError(err)
	}
	defer writer.Close()
	_, err = lc.WriteTo(writer)
	return err
}

func WriteLocalConfig(ctx context.Context, project Project, lc LocalConfig) error {
	gitDir, err := project.AbsoluteGitDir(ctx)
	if err != nil {
		return err
	}
	configFile := filepath.Join(gitDir, jiri.ProjectMetaDir, jiri.ProjectConfigFile)
	return lc.ToFile(ctx, configFile)
}

// Hook represents a hook to run
type Hook struct {
	Name        string   `xml:"name,attr"`
	Action      string   `xml:"action,attr"`
	ProjectName string   `xml:"project,attr"`
	XMLName     struct{} `xml:"hook"`
	ActionPath  string   `xml:"-"`
}

// HookKey is a map key for a project.
type HookKey struct {
	name        string
	projectName string
}

type Hooks map[HookKey]Hook

// Key returns the unique HookKey for the hook.
func (h Hook) Key() HookKey {
	return MakeHookKey(h.Name, h.ProjectName)
}

// MakeHookKey returns the hook key, given the hook and project name.
func MakeHookKey(name, projectName string) HookKey {
	return HookKey{name: name, projectName: projectName}
}

func (h *Hook) validate() error {
	if strings.Contains(h.Name, KeySeparator) {
		return fmt.Errorf("bad hook: name cannot contain %q: %+v", KeySeparator, *h)
	}
	if strings.Contains(h.ProjectName, KeySeparator) {
		return fmt.Errorf("bad hook: project cannot contain %q: %+v", KeySeparator, *h)
	}
	return nil
}

// HooksByName implements the Sort interface. It sorts Hooks by the Name
// and ProjectName field.
type HooksByName []Hook

func (hooks HooksByName) Len() int {
	return len(hooks)
}
func (hooks HooksByName) Swap(i, j int) {
	hooks[i], hooks[j] = hooks[j], hooks[i]
}
func (hooks HooksByName) Less(i, j int) bool {
	if hooks[i].Name == hooks[j].Name {
		return hooks[i].ProjectName < hooks[j].ProjectName
	}
	return hooks[i].Name < hooks[j].Name
}

// Package struct represents the <package> tag in manifest files.
type Package struct {
	// Name represents the remote cipd path of the package.
	Name string `xml:"name,attr"`

	// Version represents the version tag of the cipd package.
	Version string `xml:"version,attr"`

	// Path stores the local path of fetched cipd package.
	//
	// Note that this may contain {{.OS}} and {{.Arch}} template variables if
	// the path varies between platforms. Use `ResolvePath()` to get the actual
	// path for the current platform.
	Path string `xml:"path,attr,omitempty"`

	// Internal marks if this package require special permission
	// for access
	Internal bool `xml:"internal,attr,omitempty"`

	// Platforms defines the available platforms for this cipd package.
	Platforms string `xml:"platforms,attr,omitempty"`

	// Attributes store the the list attributes for this package.
	// When it starts with "+", a computed default attributes will
	// be appended.
	Attributes string `xml:"attributes,attr,omitempty"`

	// MaterializeInSource controls whether jiri update and worktree sync
	// unpack this package into the source tree under prebuilt/. When omitted,
	// it defaults to true. When false, the package is still resolved in
	// jiri.lock and can be extracted on demand via jiri fetch-package -output-dir.
	MaterializeInSource *bool `xml:"materialize-in-source,attr,omitempty"`

	// Instances store the known instance ids for this package.
	// It is mainly used by snapshot file.
	Instances []PackageInstance `xml:"instance"`
	XMLName   struct{}          `xml:"package"`

	// ComputedAttributes stores computed attributes object
	// which is easier to perform matching and comparing.
	ComputedAttributes attributes `xml:"-"`

	// ManifestPath stores the absolute path of the manifest.
	ManifestPath string `xml:"-"`
}

// ShouldMaterializeInSource reports whether checkout sync (jiri update /
// worktree sync) should unpack this package into the source tree. Defaults to
// true when materialize-in-source is omitted.
func (p Package) ShouldMaterializeInSource() bool {
	return p.MaterializeInSource == nil || *p.MaterializeInSource
}

// PackagesByKey implements the Sort interface. It sorts Packages by
// the synthesized PackageKey.
type PackagesByKey []Package

func (packages PackagesByKey) Len() int {
	return len(packages)
}
func (packages PackagesByKey) Swap(i, j int) {
	packages[i], packages[j] = packages[j], packages[i]
}
func (packages PackagesByKey) Less(i, j int) bool {
	return packages[i].Key().Less(packages[j].Key())
}

type PackageKey struct {
	path string
	name string
}

func (k PackageKey) Less(other PackageKey) bool {
	if k.path != other.path {
		return k.path < other.path
	}
	return k.name < other.name
}

type Packages map[PackageKey]Package

type PackageKeys []PackageKey

func (p Package) Key() PackageKey {
	return PackageKey{path: p.Path, name: p.Name}
}

func (pks PackageKeys) Len() int           { return len(pks) }
func (pks PackageKeys) Less(i, j int) bool { return pks[i].Less(pks[j]) }
func (pks PackageKeys) Swap(i, j int)      { pks[i], pks[j] = pks[j], pks[i] }

// FilterACL returns a new Packages map without any inaccessible packages.
func (p *Packages) FilterACL(ctx context.Context) (Packages, bool, error) {
	// cipd.CheckPackageACL requires trailing slashes to be stripped, but
	// Package.Name itself must not be mutated.
	aclPath := func(pkg Package) string {
		return strings.TrimRight(pkg.Name, "/")
	}

	pkgACLMap := make(map[string]bool)
	hasInternal := false
	for _, pkg := range *p {
		if pkg.Internal {
			hasInternal = true
			pkgACLMap[aclPath(pkg)] = false
		}
	}

	if len(pkgACLMap) != 0 {
		if err := cipd.CheckPackageACL(ctx, pkgACLMap); err != nil {
			return nil, false, err
		}
	}

	retPkgs := make(Packages)
	for _, pkg := range *p {
		if val, ok := pkgACLMap[aclPath(pkg)]; ok && !val {
			continue
		}
		retPkgs[pkg.Key()] = pkg
	}
	return retPkgs, hasInternal, nil
}

// MaterializedInSource returns a new Packages map containing only packages
// that should be unpacked into the source tree during checkout sync.
func (p Packages) MaterializedInSource() Packages {
	ret := make(Packages, len(p))
	for k, pkg := range p {
		if pkg.ShouldMaterializeInSource() {
			ret[k] = pkg
		}
	}
	return ret
}

type PackageInstance struct {
	Name    string   `xml:"name,attr"`
	ID      string   `xml:"id,attr"`
	XMLName struct{} `xml:"instance"`
}

// FillDefaults function fills default platforms information into
// Package struct if it is not defined and path is using template.
func (p *Package) FillDefaults() error {
	if cipd.IsPlatformSpecific(p.Name) && p.Platforms == "" {
		p.Platforms = p.defaultPlatforms()
	}
	return nil
}

func (p *Package) unfillDefaults() error {
	if cipd.IsPlatformSpecific(p.Name) && p.Platforms == p.defaultPlatforms() {
		p.Platforms = ""
	}
	if p.MaterializeInSource != nil && *p.MaterializeInSource {
		p.MaterializeInSource = nil
	}
	return nil
}

func (p *Package) defaultPlatforms() string {
	var platforms []string
	for _, v := range cipd.DefaultPlatforms() {
		platforms = append(platforms, v.String())
	}
	return strings.Join(platforms, ",")
}

// ResolvePath returns the relative path that Package p should be
// downloaded to for the *current* platform.
func (p *Package) ResolvePath() (string, error) {
	return p.ResolvePathForPlatform(cipd.CurrentPlatform)
}

// ResolvePathForPlatform returns the relative path that Package p should be
// downloaded to for the given platform.
func (p *Package) ResolvePathForPlatform(plat cipd.Platform) (string, error) {
	// TODO(olivernewman): Is this needed? I don't think we should be having
	// default paths, `path` should be required.
	if p.Path == "" {
		cipdPath := p.Name
		// Replace template with current platform information.
		// If failed, skip filling in default path.
		if cipd.IsPlatformSpecific(cipdPath) {
			expanded, err := cipd.ResolvePlatforms(cipdPath, []cipd.Platform{plat})
			if err != nil {
				return "", err
			}
			if len(expanded) > 0 {
				cipdPath = expanded[0]
			}
		}
		if !cipd.IsPlatformSpecific(cipdPath) {
			base := path.Base(cipdPath)
			if _, err := cipd.NewPlatform(base); err == nil {
				// base is the name for a platform
				base = filepath.Join(path.Base(path.Dir(cipdPath)), base)
			}
			return filepath.Join("prebuilt", base), nil
		}
		return "prebuilt", nil
	}

	// Resolve {{.OS}} and {{.Arch}} template variables, if any, in the raw
	// path.
	if !strings.Contains(p.Path, "{{") {
		return p.Path, nil
	}
	tmpl, err := template.New("packagepath").Parse(p.Path)
	if err != nil {
		return "", fmt.Errorf("parsing package path %q failed", p.Path)
	}
	var buf strings.Builder
	// Directories use the fuchsia platform format instead of the cipd platform
	// format. The only difference is that CIPD uses the term "amd64" whereas
	// Fuchsia uses "x64".
	fuchsiaPlatform := cipd.FuchsiaPlatform(plat)
	if err := tmpl.Execute(&buf, fuchsiaPlatform); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// GetPlatforms returns the platforms information of
// this Package struct.
func (p *Package) GetPlatforms() ([]cipd.Platform, error) {
	if err := p.FillDefaults(); err != nil {
		return nil, err
	}
	retList := make([]cipd.Platform, 0)
	for platStr := range strings.SplitSeq(p.Platforms, ",") {
		if platStr == "" {
			continue
		}
		plat, err := cipd.NewPlatform(platStr)
		if err != nil {
			return nil, err
		}
		retList = append(retList, plat)
	}
	return retList, nil
}

// LoadManifest loads the manifest, starting with the .jiri_manifest file,
// resolving remote and local imports.  Returns the projects specified by
// the manifest.
//
// WARNING: LoadManifest cannot be run multiple times in parallel!  It invokes
// git operations which require a lock on the filesystem.  If you see errors
// about ".git/index.lock exists", you are likely calling LoadManifest in
// parallel.
func LoadManifest(ctx context.Context) (Projects, Hooks, Packages, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	jiri.TimerPush(ctx, "load manifest")
	defer jiri.TimerPop(ctx)
	file := checkout.JiriManifestFile()
	localProjects, err := LocalProjects(ctx, FastScan)
	if err != nil {
		return nil, nil, nil, err
	}
	return LoadManifestFile(ctx, file, localProjects, nil)
}

// warnOverrides warns about the overrides in the loaded manifest, unless the
// user has already been warned about overrides in this command.
func (ld *loader) warnOverrides(ctx context.Context) {
	if len(ld.ProjectOverrides)+len(ld.ImportOverrides) == 0 || !jiri.MarkOverridesWarned(ctx) {
		return
	}
	for _, v := range ld.ProjectOverrides {
		revision := v.Revision
		if revision == "" {
			revision = "HEAD"
		}
		log.Warningf(ctx, "Project %s(remote: %s) is pinned to revision %s, if that is not what you want, please run \"jiri override --delete %s %s\" to unpin it.", v.Name, v.Remote, revision, v.Name, v.Remote)
	}
	for _, v := range ld.ImportOverrides {
		revision := v.Revision
		if revision == "" {
			revision = "HEAD"
		}
		log.Warningf(ctx, "Import %s(remote: %s) is pinned to revision %s, if that is not what you want, please run \"jiri override --import-manifest=%s --delete %s %s\" to unpin it.", v.Name, v.Remote, revision, v.Manifest, v.Name, v.Remote)
	}
}

func (ld *loader) enforceLocks(ctx context.Context) error {
	enforceProjLocks := func(ctx context.Context) (err error) {
		for _, v := range ld.Projects {
			if projectLock, ok := ld.ProjectLocks[ProjectLockKey(v.Key())]; ok {
				if v.Revision == "" || v.Revision == "HEAD" {
					v.Revision = projectLock.Revision
					ld.Projects[v.Key()] = v
				} else if v.Revision != projectLock.Revision {
					s := fmt.Sprintf("project %+v has conflicting revisions in manifest and jiri.lock: %s:%s", v, v.Revision, projectLock.Revision)
					log.Debugf(ctx, "%s", s)
					err = errors.New(s)
				}
			}
		}
		return
	}

	enforcePkgLocks := func(ctx context.Context) (err error) {
		checkout := jiri.CheckoutFromContext(ctx)
		usedPkgLocks := make(map[PackageLockKey]bool)
		for k := range ld.PackageLocks {
			usedPkgLocks[k] = false
		}
		for _, v := range ld.Packages {
			plats, err := v.GetPlatforms()
			if err != nil {
				return err
			}
			pkgs, err := cipd.ResolvePlatforms(v.Name, plats)
			if err != nil {
				return err
			}
			for _, pkg := range pkgs {
				if pkgLock, ok := ld.PackageLocks[MakePackageLockKey(pkg, v.Version)]; ok {
					if pkgLock.VersionTag != v.Version && !checkout.IgnoreLockConflicts {
						// Package version conflicts detected. Treated it as an error.
						s := fmt.Sprintf("package %q has conflicting version in manifest and jiri.lock: %s:%s", v.Name, v.Version, pkgLock.VersionTag)
						log.Debugf(ctx, "%s", s)
						err = errors.New(s)
					}
					ins := PackageInstance{
						Name: pkgLock.PackageName,
						ID:   pkgLock.InstanceID,
					}
					v.Instances = append(v.Instances, ins)
					ld.Packages[v.Key()] = v
					usedPkgLocks[pkgLock.Key()] = true
				} else {
					log.Debugf(ctx, "Package %q is not found in jiri.lock", pkg)
				}
			}
			if err != nil {
				return err
			}
		}
		for k, v := range usedPkgLocks {
			if !v {
				log.Debugf(ctx, "PackageLock %v is not used", k)
			}
		}
		return
	}

	if err := enforceProjLocks(ctx); err != nil {
		return err
	}

	return enforcePkgLocks(ctx)
}

// LoadManifestFile loads the manifest starting with the given file, resolving
// remote and local imports.  Local projects are used to resolve remote imports;
// if nil, encountering any remote import will result in an error.
//
// WARNING: LoadManifestFile cannot be run multiple times in parallel!  It
// invokes git operations which require a lock on the filesystem.  If you see
// errors about ".git/index.lock exists", you are likely calling
// LoadManifestFile in parallel.  The exception is loading the manifests of
// several checkouts concurrently (as LoadWorktreePackageIndex does): unlike
// LoadUpdatedManifest, LoadManifestFile only reads local projects, clones
// missing manifest projects into a private temporary directory, and relies on
// updateOrCreateCache serializing updates per git cache directory.
func LoadManifestFile(ctx context.Context, file string, localProjects Projects, localManifestProjects []string) (Projects, Hooks, Packages, error) {
	return loadManifestFile(ctx, file, localProjects, localManifestProjects, false)
}

// LoadUpdatedManifest loads an updated manifest starting with the .jiri_manifest file for localProjects. It will use
// local manifest files instead of manifest files in remote repositories if localManifestProjects exists and is not empty.
func LoadUpdatedManifest(ctx context.Context, localProjects Projects, localManifestProjects []string) (Projects, Hooks, Packages, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	jiri.TimerPush(ctx, "load updated manifest")
	defer jiri.TimerPop(ctx)
	ld := newManifestLoader(localProjects, true, checkout.JiriManifestFile())
	if err := ld.Load(ctx, "", "", checkout.JiriManifestFile(), "", "", nil, localManifestProjects); err != nil {
		return nil, nil, nil, err
	}
	jiri.AddCleanup(ctx, ld.cleanup)
	if checkout.LockfileEnabled {
		if err := ld.enforceLocks(ctx); err != nil {
			return nil, nil, nil, err
		}
	}
	ld.warnOverrides(ctx)
	return ld.Projects, ld.Hooks, ld.Packages, nil
}

// resolvePackageLocks resolves instance ids using versions described in given
// pkgs using cipd.
func resolvePackageLocks(ctx context.Context, pkgs Packages) (PackageLocks, error) {
	jiri.TimerPush(ctx, "resolve instance id for cipd packages")
	defer jiri.TimerPop(ctx)

	pkgs, _, err := pkgs.FilterACL(ctx)
	if err != nil {
		return nil, err
	}

	ensureFilePath, err := generateEnsureFile(ctx, pkgs, false, "")
	if err != nil {
		return nil, err
	}
	defer os.Remove(ensureFilePath)

	pkgInstances, err := cipd.ResolveEnsureFile(ctx, ensureFilePath)
	if err != nil {
		return nil, err
	}
	// TODO: Remove this boilerplate once we have a better package
	// layout that doesn't cause import cycles
	pkgLocks := make(PackageLocks)
	for _, val := range pkgInstances {
		pkgLock := PackageLock{
			PackageName: val.PackageName,
			VersionTag:  val.VersionTag,
			InstanceID:  val.InstanceID,
		}
		pkgLocks[pkgLock.Key()] = pkgLock
	}

	return pkgLocks, nil
}

// resolveProjectLocks resolves project revisions <project> tags in manifests
func resolveProjectLocks(projects Projects) (ProjectLocks, error) {
	projectLocks := make(ProjectLocks)
	for _, v := range projects {
		projectLock := ProjectLock{v.Remote, v.Name, v.Revision}
		projectLocks[projectLock.Key()] = projectLock
	}
	return projectLocks, nil
}

// CipdSnapshot generates a snapshot of the cipd ensure and version file
func CreateCipdSnapshot(ctx context.Context, pkgs Packages, file string) error {
	ensureSnapshotFilePath := file + ".ensure"
	versionSnapshotFilePath := file + ".version"
	ensureFilePath, err := generateEnsureFile(ctx, pkgs, false, filepath.Base(versionSnapshotFilePath))
	if err != nil {
		return err
	}

	versionFilePath, err := generateVersionFile(ctx, ensureFilePath, pkgs)
	if err != nil {
		return err
	}

	// Move files to snapshot destination
	err = os.Rename(ensureFilePath, ensureSnapshotFilePath)
	if err != nil {
		return err
	}
	err = os.Rename(versionFilePath, versionSnapshotFilePath)
	if err != nil {
		return err
	}
	return nil
}

func allPackagesPinned(pkgs Packages) bool {
	for _, pkg := range pkgs {
		if len(pkg.Instances) == 0 && !cipd.IsInstanceID(pkg.Version) {
			return false
		}
	}
	return true
}

func readCachedInternalAccess(ctx context.Context) (access bool, ok bool) {
	checkout := jiri.CheckoutFromContext(ctx)
	if checkout == nil || checkout.PrebuiltJSON == "" {
		return false, false
	}
	data, err := os.ReadFile(filepath.Join(checkout.RootMetaDir(), checkout.PrebuiltJSON))
	if err != nil && checkout.WorktreeParentRoot != "" {
		data, err = os.ReadFile(filepath.Join(checkout.WorktreeParentRoot, jiri.RootMetaDir, checkout.PrebuiltJSON))
	}
	if err != nil {
		return false, false
	}
	var internalAccess struct {
		Access *bool `json:"internal_access"`
	}
	if err := json.Unmarshal(data, &internalAccess); err != nil || internalAccess.Access == nil {
		return false, false
	}
	return *internalAccess.Access, true
}

// FetchPackages fetches prebuilt packages described in given pkgs using cipd.
// Parameter fetchTimeout is in minutes.
func FetchPackages(ctx context.Context, pkgs Packages, fetchTimeout uint) error {
	checkout := jiri.CheckoutFromContext(ctx)
	jiri.TimerPush(ctx, "fetch cipd packages")
	defer jiri.TimerPop(ctx)

	pkgsWAccess := make(Packages)
	hasInternalPkgs := false
	for _, pkg := range pkgs {
		if pkg.Internal {
			hasInternalPkgs = true
			break
		}
	}

	materializedPkgs := pkgs.MaterializedInSource()
	if len(pkgs) > 0 && checkout != nil && checkout.PrebuiltProvider == "rbe-casfs" && checkout.WorktreeParentRoot == "" && allPackagesPinned(materializedPkgs) {
		canUseFastPath := !hasInternalPkgs
		if hasInternalPkgs {
			if cachedAccess, ok := readCachedInternalAccess(ctx); ok && cachedAccess {
				canUseFastPath = true
			}
		}
		if canUseFastPath {
			if candidateDests, destErr := collectWorkspaceDestinations(ctx, materializedPkgs); destErr == nil && (len(candidateDests) == 0 || areAllRBECasfsDestinationsUpToDate(checkout.Root, checkout.PrebuiltTTLRefresh, candidateDests)) {
				if checkout.ABFSCacheDir != "" {
					if err := ensureEmptyARIFile(checkout.ABFSCacheDir); err != nil {
						return err
					}
				}
				if err := pruneRBECasfsLocalPackageCache(ctx, checkout, pkgs); err != nil {
					return err
				}
				if err := garbageCollectObsoletePrebuilt(ctx, pkgs); err != nil {
					return err
				}
				if hasInternalPkgs {
					if err := writePackageJSON(ctx, true); err != nil {
						return err
					}
				}
				return writeAttributesJSON(ctx)
			}
		}
	}

	if len(pkgs) > 0 {
		var err error
		pkgsWAccess, _, err = pkgs.FilterACL(ctx)
		if err != nil {
			return err
		}
	}

	if err := RunUnifiedPackageCachePipeline(ctx, pkgsWAccess, fetchTimeout); err != nil {
		return err
	}

	if err := garbageCollectObsoletePrebuilt(ctx, pkgsWAccess); err != nil {
		return err
	}

	if hasInternalPkgs {
		if err := writePackageJSON(ctx, len(pkgs) == len(pkgsWAccess)); err != nil {
			return err
		}
	}

	if len(pkgs) > len(pkgsWAccess) {
		cipdLoggedIn, err := cipd.CheckLoggedIn(ctx)
		if err != nil {
			return err
		}
		if !cipdLoggedIn {
			log.Warningf(ctx, "Some packages are skipped by cipd due to lack of access, you might want to run \"%s auth-login\" and try again", checkout.CIPDPath())
		}
	}
	return writeAttributesJSON(ctx)
}

// GenerateJSON generates a json file which contains fetched
// packages.
func writePackageJSON(ctx context.Context, access bool) error {
	checkout := jiri.CheckoutFromContext(ctx)
	var internalAccess struct {
		Access bool `json:"internal_access"`
	}
	internalAccess.Access = access
	jsonData, err := json.MarshalIndent(&internalAccess, "", "    ")
	if err != nil {
		return err
	}
	if checkout.PrebuiltJSON == "" {
		// Skip json file creation if PrebuiltJSON is not set.
		return nil
	}
	targetPath := filepath.Join(checkout.RootMetaDir(), checkout.PrebuiltJSON)
	return SafeWriteFile(ctx, targetPath, jsonData)
}

func generateEnsureFile(ctx context.Context, pkgs Packages, ignoreCryptoCheck bool, versionFilePath string) (string, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	ensureFile, err := os.CreateTemp("", "jiri*.ensure")
	if err != nil {
		return "", fmt.Errorf("not able to create tmp file: %v", err)
	}
	defer ensureFile.Close()
	ensureFilePath := ensureFile.Name()

	// Write header information
	// TODO: add "verify_platform" attribute to each package tag
	// to avoid hardcoding platform names in Jiri
	var ensureFileBuf bytes.Buffer
	if !ignoreCryptoCheck {
		// Collect platforms used by this project
		allPlats := make(map[string]cipd.Platform)
		// CIPD ensure-file-resolve requires $VerifiedPlatform to be present
		// even if the package name is not using ${platform} template.
		// Put DefaultPlatforms into header to walkaround this issue.
		for _, plat := range cipd.DefaultPlatforms() {
			allPlats[plat.String()] = plat
		}
		for _, pkg := range pkgs {
			plats, err := pkg.GetPlatforms()
			if err != nil {
				return "", err
			}
			for _, plat := range plats {
				allPlats[plat.String()] = plat
			}
		}

		// Output in stable sort ordr
		platKeys := make([]string, 0, len(allPlats))
		for k := range allPlats {
			platKeys = append(platKeys, k)
		}
		sort.Strings(platKeys)
		for _, key := range platKeys {
			ensureFileBuf.WriteString(fmt.Sprintf("$VerifiedPlatform %s\n", allPlats[key]))
		}
		versionFileName := ensureFilePath[:len(ensureFilePath)-len(".ensure")] + ".version"
		if versionFilePath != "" {
			versionFileName = versionFilePath
		}
		ensureFileBuf.WriteString("$ResolvedVersions " + versionFileName + "\n")
	}
	if checkout.CipdParanoidMode {
		ensureFileBuf.WriteString("$ParanoidMode CheckPresence\n")
	}
	ensureFileBuf.WriteString("\n")

	cipdDecls := make([]string, 0, len(pkgs))
	for _, pkg := range pkgs {

		cipdDecl, err := pkg.cipdDecl(ctx)
		if err != nil {
			return "", err
		}
		cipdDecls = append(cipdDecls, cipdDecl)
	}
	sort.Strings(cipdDecls)
	for _, cipdDecl := range cipdDecls {
		ensureFileBuf.WriteString(cipdDecl)
		ensureFileBuf.WriteString("\n")
	}
	log.Debugf(ctx, "Generated ensure file content:\n%v", ensureFileBuf.String())
	if _, err := ensureFileBuf.WriteTo(ensureFile); err != nil {
		return "", err
	}
	if err := ensureFile.Sync(); err != nil {
		return "", err
	}

	return ensureFilePath, nil
}

func (p *Package) cipdDecl(ctx context.Context) (string, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	var buf bytes.Buffer
	// Write "@Subdir" line to cipd declaration
	subdir, err := p.ResolvePath()
	if err != nil {
		return "", err
	}
	if subdir == "." {
		// In CIPD ensure file syntax, the standard way to specify installing
		// in the root directory (or resetting the active subdirectory to root)
		// is to use "@Subdir" with an empty value. Convert "." to "" to achieve this.
		subdir = ""
	}
	buf.WriteString(fmt.Sprintf("@Subdir %s\n", subdir))
	// Write package version line to cipd declaration
	plats, err := p.GetPlatforms()
	if err != nil {
		return "", err
	}
	var cipdPath, version string
	version = p.Version
	cipdPath, err = cipd.Decl(p.Name, plats)
	if err != nil {
		return "", err
	}
	if checkout.UsingSnapshot && len(p.Instances) != 0 {
		candPath, err := cipd.ResolvePlatforms(p.Name, []cipd.Platform{cipd.CurrentPlatform})
		if err != nil {
			return "", err
		}
		if len(candPath) > 0 {
			for _, inst := range p.Instances {
				if inst.Name == candPath[0] {
					cipdPath = candPath[0]
					version = inst.ID
					break
				}
			}
		} else {
			// cipd.Expand failed expand
			// This may happen if the cipdPath does not allow platform
			// in cipd.CipdPlatform. E.g.
			// "example/linux-${arch=amd64}" expanded with "linux-arm64".
			// Leave a log in Debug log.
			log.Debugf(ctx, "cipd.Expand failed to expand cipd path %q using platforms %v", p.Name, cipd.CurrentPlatform)
		}
	}
	buf.WriteString(fmt.Sprintf("%s %s\n", cipdPath, version))
	return buf.String(), nil
}

func generateVersionFile(ctx context.Context, ensureFile string, pkgs Packages) (string, error) {
	versionFileName := ensureFile[:len(ensureFile)-len(".ensure")] + ".version"

	var versionFileBuf bytes.Buffer
	// Just pour everything in pkgLocks into version file without matching package
	// names. cipd will do the matching for us.
	decls := make([]string, 0, len(pkgs))
	for _, pkg := range pkgs {
		log.Debugf(ctx, "Generate version file using %+v", pkg)
		for _, ins := range pkg.Instances {
			decls = append(decls, fmt.Sprintf("\n%s\n\t%s\n\t%s\n", ins.Name, pkg.Version, ins.ID))
		}
	}
	sort.Strings(decls)
	for _, decl := range decls {
		versionFileBuf.WriteString(decl)
	}
	log.Debugf(ctx, "Generated version file content:\n%v", versionFileBuf.String())
	return versionFileName, os.WriteFile(versionFileName, versionFileBuf.Bytes(), 0655)
}

// RunHooks runs all given hooks.
func RunHooks(ctx context.Context, hooks Hooks, runHookTimeout uint) error {
	checkout := jiri.CheckoutFromContext(ctx)
	jiri.TimerPush(ctx, "run hooks")
	defer jiri.TimerPop(ctx)
	log.Debugf(ctx, "Running Jiri hooks")
	defer log.Debugf(ctx, "Running Jiri ")
	type result struct {
		outFile *os.File
		errFile *os.File
		err     error
	}
	ch := make(chan result)
	tmpDir, err := os.MkdirTemp("", "run-hooks")
	if err != nil {
		return fmt.Errorf("not able to create tmp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)
	for _, hook := range hooks {
		go func(hook Hook) {
			logStr := fmt.Sprintf("running hook(%s) for project %q", hook.Name, hook.ProjectName)
			log.Debugf(ctx, "%s", logStr)
			task := log.FromContext(ctx).AddTaskMsg("%s", logStr)
			defer task.Done()
			outFile, err := os.CreateTemp(tmpDir, hook.Name+"-out")
			if err != nil {
				ch <- result{nil, nil, fmtError(err)}
				return
			}
			errFile, err := os.CreateTemp(tmpDir, hook.Name+"-err")
			if err != nil {
				ch <- result{nil, nil, fmtError(err)}
				return
			}

			fmt.Fprintf(outFile, "output for hook(%v) for project %q\n", hook.Name, hook.ProjectName)
			fmt.Fprintf(errFile, "Error for hook(%v) for project %q\n", hook.Name, hook.ProjectName)
			cmdLine := filepath.Join(hook.ActionPath, hook.Action)
			err = retry.Function(ctx, func() error {
				cmdCtx, cancel := context.WithTimeout(ctx, time.Duration(runHookTimeout)*time.Minute)
				defer cancel()
				command := osutil.CommandContext(cmdCtx, cmdLine)
				// Give it a chance to clean up when interrupted, but still kill it if it
				// doesn't exit, since the timeout should bound how long it runs.
				command.WaitDelay = 10 * time.Second
				command.Dir = hook.ActionPath
				command.Stdin = os.Stdin
				command.Stdout = outFile
				command.Stderr = errFile
				env := jiri.EnvVars(ctx)
				command.Env = envvar.MapToSlice(env)
				log.Tracef(ctx, "Run: %q", cmdLine)
				err = command.Run()
				// The command may exit cleanly when interrupted, which must
				// not count as success.
				if cmdCtx.Err() != nil {
					err = cmdCtx.Err()
				}
				scm := gitutil.New(gitutil.RootDirOpt(filepath.Dir(filepath.Dir(cmdLine))))
				revision, err2 := scm.CurrentRevisionOfBranch(ctx, "HEAD")
				if err2 == nil {
					log.Debugf(ctx, "  Invoked hook(%v) for project %q on revision %q", hook.Name, hook.ProjectName, revision)
				}
				return err
			}, fmt.Sprintf("running hook(%s) for project %s", hook.Name, hook.ProjectName),
				retry.AttemptsOpt(checkout.Attempts))
			ch <- result{outFile, errFile, err}
		}(hook)

	}

	err = nil
	timeout := false
	for range hooks {
		out := <-ch
		defer func() {
			if out.outFile != nil {
				out.outFile.Close()
			}
			if out.errFile != nil {
				out.errFile.Close()
			}
		}()
		if out.err == context.DeadlineExceeded {
			timeout = true
			out.outFile.Sync()
			out.outFile.Seek(0, 0)
			var buf bytes.Buffer
			io.Copy(&buf, out.outFile)
			log.Errorf(ctx, "Timeout while executing hook\n%s\n\n", buf.String())
			err = fmt.Errorf("Hooks execution failed.")
			continue
		}
		var outBuf bytes.Buffer
		if out.outFile != nil {
			out.outFile.Sync()
			out.outFile.Seek(0, 0)
			io.Copy(&outBuf, out.outFile)
		}
		if out.err != nil {
			var buf bytes.Buffer
			if out.errFile != nil {
				out.errFile.Sync()
				out.errFile.Seek(0, 0)
				io.Copy(&buf, out.errFile)
			}
			log.Errorf(ctx, "%s\n%s\n%s\n", out.err, buf.String(), outBuf.String())
			err = fmt.Errorf("Hooks execution failed.")
		} else {
			if outBuf.String() != "" {
				log.Debugf(ctx, "%s\n", outBuf.String())
			}
		}
	}
	if timeout {
		err = fmt.Errorf("%s Use %s flag to set timeout.", err, color.FromContext(ctx).Yellow("-hook-timeout"))
	}
	return err
}

// applyGitHooks writes jiri's commit-msg hook and copies each project's
// GitHooks into the git hooks directory of the project of each operation.
//
// Projects are handled concurrently, up to Jobs at once, since finding a
// project's hooks directory runs git commands. Each project has its own hooks
// directory, so they don't conflict. As when they were handled one at a time,
// the error for the first failing operation in ops is returned; unlike then,
// hooks are still applied to the projects of later operations.
func applyGitHooks(ctx context.Context, ops []operation) error {
	checkout := jiri.CheckoutFromContext(ctx)
	jiri.TimerPush(ctx, "apply githooks")
	defer jiri.TimerPop(ctx)
	errs := make([]error, len(ops))
	limit := make(chan struct{}, checkout.Jobs)
	var wg sync.WaitGroup
	for i, op := range ops {
		limit <- struct{}{}
		wg.Go(func() {
			defer func() { <-limit }()
			errs[i] = applyProjectGitHooks(ctx, op.Project())
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// applyProjectGitHooks applies git hooks to project; see applyGitHooks.
func applyProjectGitHooks(ctx context.Context, project Project) error {
	// If project directory no longer exist, we don't want to run hooks.
	if _, err := os.Stat(project.Path); os.IsNotExist(err) {
		return nil
	}
	// Dynamically find githook directory.
	scm := gitutil.New(gitutil.RootDirOpt(project.Path))
	gitHooksDstDir, err := scm.CurrentGitHooksPath(ctx)
	if err != nil {
		return err
	}
	// Check if directory is a valid git repo. E.g. third_party/rpc.
	// If git top level repo does not match operation path, then it's no longer a project, skip hooks.
	topLevel, err := scm.TopLevel(ctx)
	if err != nil {
		return err
	}
	if topLevel != project.Path {
		return nil
	}
	if !project.LocalConfig.Ignore && !project.LocalConfig.NoUpdate {
		if err := os.MkdirAll(gitHooksDstDir, 0755); err != nil {
			return fmtError(err)
		}
		hookPath := filepath.Join(gitHooksDstDir, "commit-msg")
		commitHook, err := os.Create(hookPath)
		if err != nil {
			return fmtError(err)
		}
		if _, err := commitHook.Write(commitMsgHookBytes); err != nil {
			return err
		}
		log.Debugf(ctx, "Saved commit-msg hook to project %q", project.Path)
		commitHook.Close()
		if err := os.Chmod(hookPath, 0750); err != nil {
			return fmtError(err)
		}
	}
	if project.GitHooks == "" {
		log.Debugf(ctx, "GitHooks unset for %s", project.Name)
		return nil
	}
	log.Debugf(ctx, "GitHooks is %s for %s", project.GitHooks, project.Name)
	// Apply git hooks, overwriting any existing hooks.  Jiri is in control of
	// writing all hooks.

	// Copy the specified GitHooks directory into the project's git
	// hook directory.  We walk the file system, creating directories
	// and copying files as we encounter them.
	copyFn := func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		relPath, err := filepath.Rel(project.GitHooks, path)
		if err != nil {
			return err
		}
		dst := filepath.Join(gitHooksDstDir, relPath)
		if info.IsDir() {
			return fmtError(os.MkdirAll(dst, 0755))
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return fmtError(err)
		}
		// The file *must* be executable to be picked up by git.
		err = os.WriteFile(dst, src, 0755)
		if err != nil {
			return fmtError(err)
		}
		log.Debugf(ctx, "Saved %s hook to hooksdir (%s) for project %s", filepath.Base(path), gitHooksDstDir, project.Name)
		return nil
	}
	if err := filepath.Walk(project.GitHooks, copyFn); err != nil {
		log.Debugf(ctx, "Failed to copy hooks for %s: %v", project.Name, err)
		return err
	}
	return nil
}
