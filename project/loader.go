// Copyright 2017 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/color"
	"go.fuchsia.dev/jiri/gitutil"
	"go.fuchsia.dev/jiri/log"
	"go.fuchsia.dev/jiri/retry"
)

type importCache struct {
	localManifest bool
	ref           string

	// keeps track of first import tag, this is used to give helpful error
	// message in the case of import conflict
	parentImport string
}

type loader struct {
	Projects         Projects
	ProjectOverrides map[string]Project
	ImportOverrides  map[string]Import
	ProjectLocks     ProjectLocks
	Hooks            Hooks
	Packages         Packages
	PackageLocks     PackageLocks
	TmpDir           string
	localProjects    Projects
	importProjects   Projects
	importCacheMap   map[string]importCache
	update           bool
	disallowClone    bool
	cycleStack       []cycleInfo
	manifests        map[string]bool
	lockfiles        map[string]bool
	parentFile       string

	// usingImportOverride is set once the root manifest is found to
	// override an import, which makes conflicting locks expected.
	usingImportOverride bool
}

func (ld *loader) cleanup() {
	if ld.TmpDir != "" {
		os.RemoveAll(ld.TmpDir)
		ld.TmpDir = ""
	}
}

type cycleInfo struct {
	file, key string
}

// newManifestLoader returns a new manifest loader. The localProjects are used
// to resolve remote imports; projects that don't exist locally are cloned into
// temporary directories under TmpDir and added to the loader's internal copy of
// localProjects so the caller's map is not mutated.
func newManifestLoader(localProjects Projects, update bool, file string) *loader {
	clonedLocalProjects := make(Projects, len(localProjects))
	maps.Copy(clonedLocalProjects, localProjects)
	return &loader{
		Projects:         make(Projects),
		ProjectOverrides: make(map[string]Project),
		ImportOverrides:  make(map[string]Import),
		ProjectLocks:     make(ProjectLocks),
		Hooks:            make(Hooks),
		Packages:         make(Packages),
		PackageLocks:     make(PackageLocks),
		localProjects:    clonedLocalProjects,
		importProjects:   make(Projects),
		update:           update,
		importCacheMap:   make(map[string]importCache),
		manifests:        make(map[string]bool),
		lockfiles:        make(map[string]bool),
		parentFile:       file,
	}
}

// loadNoCycles checks for cycles in imports.  There are two types of cycles:
//
//	file - Cycle in the paths of manifest files in the local filesystem.
//	key  - Cycle in the remote manifests specified by remote imports.
//
// Example of file cycles.  File A imports file B, and vice versa.
//
//	file=manifest/A              file=manifest/B
//	<manifest>                   <manifest>
//	  <localimport file="B"/>      <localimport file="A"/>
//	</manifest>                  </manifest>
//
// Example of key cycles.  The key consists of "remote/manifest", e.g.
//
//	https://vanadium.googlesource.com/manifest/v2/default
//
// In the example, key x/A imports y/B, and vice versa.
//
//	key=x/A                               key=y/B
//	<manifest>                            <manifest>
//	  <import remote="y" manifest="B"/>     <import remote="x" manifest="A"/>
//	</manifest>                           </manifest>
//
// The above examples are simple, but the general strategy is demonstrated.  We
// keep a single stack for both files and keys, and push onto each stack before
// running the recursive read or update function, and pop the stack when the
// function is done.  If we see a duplicate on the stack at any point, we know
// there's a cycle.  Note that we know the file for both local and remote
// imports, but we only know the key for remote imports; the key for local
// imports is empty.
//
// A more complex case would involve a combination of local and remote imports,
// using the "root" attribute to change paths on the local filesystem.  In this
// case the key will eventually expose the cycle.
func (ld *loader) loadNoCycles(ctx context.Context, root, repoPath, file, ref, cycleKey string, parentImport *Import, localManifestProjects []string) error {
	f := file
	if repoPath != "" {
		f = filepath.Join(repoPath, file)
	}
	info := cycleInfo{f, cycleKey}
	for _, c := range ld.cycleStack {
		switch {
		case f == c.file:
			return fmt.Errorf("import cycle detected in local manifest files: %q", append(ld.cycleStack, info))
		case cycleKey == c.key && cycleKey != "":
			return fmt.Errorf("import cycle detected in remote manifest imports: %q", append(ld.cycleStack, info))
		}
	}
	ld.cycleStack = append(ld.cycleStack, info)
	if err := ld.load(ctx, root, repoPath, file, ref, parentImport, localManifestProjects); err != nil {
		return err
	}
	ld.cycleStack = ld.cycleStack[:len(ld.cycleStack)-1]
	return nil
}

// shortFileName returns the relative path if file is relative to root,
// otherwise returns the file name unchanged.
func shortFileName(root, repoPath, file, ref string) string {
	if repoPath != "" {
		return fmt.Sprintf("%s %s:%s", shortFileName(root, "", repoPath, ""), ref, file)
	}
	if p := root + string(filepath.Separator); strings.HasPrefix(file, p) {
		return file[len(p):]
	}
	return file
}

func (ld *loader) Load(ctx context.Context, root, repoPath, file, ref, cycleKey string, parentImport *Import, localManifestProjects []string) error {
	checkout := jiri.CheckoutFromContext(ctx)
	jiri.TimerPush(ctx, "load "+shortFileName(checkout.Root, repoPath, file, ref))
	defer jiri.TimerPop(ctx)
	return ld.loadNoCycles(ctx, root, repoPath, file, ref, cycleKey, parentImport, localManifestProjects)
}

func (ld *loader) cloneManifestRepo(ctx context.Context, remote *Import, cacheDirPath string, localManifest bool) error {
	checkout := jiri.CheckoutFromContext(ctx)
	if !ld.update || localManifest {
		log.Warningf(ctx, "import %q not found locally, getting from server. Please check your manifest file (default: .jiri_manifest).\nMake sure that the 'name' attributes on the 'import' and 'project' tags match and that there is a corresponding 'project' tag for every 'import' tag.\n\n", remote.Name)
	}
	log.Debugf(ctx, "clone manifest project %q", remote.Name)
	// The remote manifest project doesn't exist locally. Clone it into a
	// temp directory that will be deleted after the Jiri operation, and add it
	// to ld.localProjects.
	if ld.TmpDir == "" {
		var err error
		if ld.TmpDir, err = os.MkdirTemp("", "jiri-load"); err != nil {
			return fmt.Errorf("TempDir() failed: %v", err)
		}
	}
	path := filepath.Join(ld.TmpDir, remote.projectKeyFileName())
	p, err := remote.toProject(path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(path, 0755); err != nil {
		return fmtError(err)
	}
	remoteUrl := rewriteRemote(ctx, p.Remote)
	task := log.FromContext(ctx).AddTaskMsg("Creating manifest: %s", remote.Name)
	defer task.Done()
	if cacheDirPath != "" {
		logStr := fmt.Sprintf("update/create cache for project %q", remote.Name)
		log.Debugf(ctx, "%s", logStr)
		task := log.FromContext(ctx).AddTaskMsg("%s", logStr)
		defer task.Done()
		if err := updateOrCreateCache(ctx, cacheDirPath, remoteUrl, remote.Revision, 0); err != nil {
			return err
		}
	}
	r := remoteUrl
	if cacheDirPath != "" {
		r = cacheDirPath
	}
	opts := []gitutil.CloneOpt{gitutil.ReferenceOpt(cacheDirPath), gitutil.NoCheckoutOpt(true)}
	if filter := checkout.PartialCloneFilter(p.Remote); filter != "" {
		opts = append(opts, gitutil.PartialFilterOpt(filter))
	}
	if err := clone(ctx, r, path, opts...); err != nil {
		return err
	}
	scm := gitutil.New(gitutil.RootDirOpt(p.Path))
	if cacheDirPath != "" {
		if err := scm.AddOrReplaceRemote(ctx, "origin", remoteUrl); err != nil {
			return err
		}
	}
	if filter := checkout.PartialCloneFilter(p.Remote); filter != "" && cacheDirPath != "" {
		// Set Cache Remote
		if err := scm.Config(ctx, "extensions.partialClone", "origin"); err != nil {
			return err
		}
		if err := scm.AddOrReplacePartialRemote(ctx, "cache", cacheDirPath, filter); err != nil {
			return err
		}
	}

	p.Revision = remote.Revision
	if localManifest {
		if err := checkoutHeadRevision(ctx, p, false); err != nil {
			return fmt.Errorf("Not able to checkout head for %s(%s): %v", p.Name, p.Path, err)
		}
	} else if p.Revision != "" && p.Revision != "HEAD" {
		if err := retry.Function(ctx, func() error {
			return ensureRevisionFetched(ctx, scm, "origin", "", p.Revision)
		}, fmt.Sprintf("Fetching %s for %s", p.Revision, p.Path), retry.AttemptsOpt(checkout.Attempts)); err != nil {
			return fmt.Errorf("failed to fetch revision %s for project %s (%s): %w", p.Revision, p.Name, p.Path, err)
		}
	}
	ld.localProjects[remote.ProjectKey()] = p
	return nil
}

// loadLockFile will recursively load lockfiles from dir to its parent directories until it
// reaches $JIRI_ROOT. It will only report errors on lockfiles such as unknown format or conflating data.
// All I/O related errors will be ignored.
func (ld *loader) loadLockFile(ctx context.Context, repoPath, dir, lockFileName, ref string) error {
	checkout := jiri.CheckoutFromContext(ctx)
	lockfile := filepath.Join(dir, lockFileName)
	lockKey := lockfile
	if repoPath != "" {
		lockKey = filepath.Join(repoPath, lockfile) + ":" + ref
	}
	if ld.lockfiles[lockKey] {
		return nil
	}

	if !(dir == "" || dir == "." || dir == checkout.Root || dir == string(filepath.Separator)) {
		if err := ld.loadLockFile(ctx, repoPath, filepath.Dir(dir), lockFileName, ref); err != nil {
			return err
		}
	}

	var data []byte
	if repoPath != "" {
		s, err := gitutil.New(gitutil.RootDirOpt(repoPath)).Show(ctx, ref, lockfile)
		if err != nil {
			// A canceled git command doesn't mean the lockfile is missing.
			if ctx.Err() != nil {
				return err
			}
			// It's fine if jiri.lock cannot be find, skip this jiri.lock
			log.Debugf(ctx, "Could not find %q in repository %q for ref %q", lockfile, repoPath, ref)
			return nil
		}
		data = []byte(s)
	} else {
		if _, err := os.Stat(lockfile); err != nil {
			if !os.IsNotExist(err) {
				log.Debugf(ctx, "could not access lockfile %q: %s", lockfile, err)
			}
			return nil
		}
		temp, err := os.ReadFile(lockfile)
		if err != nil {
			// Suppress I/O errors as it is OK if a lockfile cannot be accessed.
			return nil
		}
		data = temp
	}
	if err := ld.parseLockData(ctx, data); err != nil {
		return err
	}
	if repoPath == "" {
		log.Debugf(ctx, "loaded lockfile at %s", lockfile)
	} else {
		log.Debugf(ctx, "loaded lockfile at %q in repository %q for ref %q", lockfile, repoPath, ref)
	}
	ld.lockfiles[lockKey] = true
	return nil
}

func (ld *loader) parseLockData(ctx context.Context, data []byte) error {
	checkout := jiri.CheckoutFromContext(ctx)
	projectLocks, pkgLocks, _, err := UnmarshalLockEntries(data)
	if err != nil {
		return err
	}

	for k, v := range projectLocks {
		if projLock, ok := ld.ProjectLocks[k]; ok {
			if projLock != v && !ld.usingImportOverride {
				return fmt.Errorf("conflicting project lock entries %+v with %+v", projLock, v)
			}
		} else {
			ld.ProjectLocks[k] = v
		}
	}

	for k, v := range pkgLocks {
		if pkgLock, ok := ld.PackageLocks[k]; ok {
			// Only package locks may conflict during a normal 'jiri resolve'.
			// Treating conflicts as errors in all other scenarios.
			if !pkgLock.LockEqual(v) && !checkout.IgnoreLockConflicts && !ld.usingImportOverride {
				return fmt.Errorf("conflicting package lock entries %+v with %+v", pkgLock, v)
			}
		} else {
			ld.PackageLocks[k] = v
		}
	}

	return nil
}

func (ld *loader) load(ctx context.Context, root, repoPath, file, ref string, parentImport *Import, localManifestProjects []string) error {
	checkout := jiri.CheckoutFromContext(ctx)
	f := file
	if repoPath != "" {
		f = filepath.Join(repoPath, file)
	}
	if ld.manifests[f] {
		return nil
	}
	ld.manifests[f] = true

	readManifest := func(ctx context.Context, file string) (*Manifest, error) {
		if repoPath == "" {
			m, err := ManifestFromFile(ctx, file)
			if err != nil {
				return nil, fmt.Errorf("Error reading from manifest file %s %s:%s:error(%s)", repoPath, ref, file, err)
			}
			return m, nil
		}
		scm := gitutil.New(gitutil.RootDirOpt(repoPath))
		s, err := scm.Show(ctx, ref, file)
		if err != nil {
			if _, revErr := scm.Show(ctx, ref, ""); revErr != nil && ctx.Err() == nil {
				return nil, fmt.Errorf("Unable to get manifest file %s from %s: revision %s could not be found (%w)", file, repoPath, ref, err)
			}
			return nil, fmt.Errorf("Unable to get manifest file for %s %s:%s:error(%s)", repoPath, ref, file, err)
		}
		m, err := ManifestFromBytes([]byte(s))
		if err != nil {
			return nil, fmt.Errorf("Error reading from manifest file %s %s:%s:error(%s)", repoPath, ref, file, err)
		}
		return m, nil
	}

	loadManifestAndLocks := func(ctx context.Context, file string) (*Manifest, error) {
		checkout := jiri.CheckoutFromContext(ctx)
		m, err := readManifest(ctx, file)
		if err != nil {
			return nil, err
		}
		// Read revisionfrom sources from the same repo and ref as file, so a
		// pin always resolves against the commit it was checked in with.
		for idx := range m.Imports {
			imp := &m.Imports[idx]
			if imp.RevisionFrom == "" {
				continue
			}
			source, err := readManifest(ctx, filepath.Join(filepath.Dir(file), imp.RevisionFrom))
			if err != nil {
				return nil, err
			}
			if err := imp.ResolveRevisionFrom(source); err != nil {
				return nil, fmt.Errorf("%s: %w", shortFileName(checkout.Root, repoPath, file, ref), err)
			}
		}
		if checkout.LockfileEnabled {
			if err := ld.loadLockFile(ctx, repoPath, filepath.Dir(file), checkout.LockfileName, ref); err != nil {
				return nil, err
			}
		}
		return m, nil
	}

	m, err := loadManifestAndLocks(ctx, file)
	if err != nil {
		return err
	}

	if checkout.UsingSnapshot && !checkout.OverrideOptional {
		// using attributes defined in snapshot file instead of
		// using predefined ones in jiri init.
		checkout.FetchingAttrs = m.Attributes
	}

	// Add override information
	if parentImport == nil {
		for _, p := range m.ProjectOverrides {
			// Reuse the MakeProjectKey function in case it is changed
			// in the future.
			key := p.Key().String()
			ld.ProjectOverrides[key] = p
		}
		for _, p := range m.ImportOverrides {
			// Reuse the MakeProjectKey function in case it is changed
			// in the future.
			key := p.ProjectKey().String()
			ld.usingImportOverride = true
			ld.ImportOverrides[key] = p
		}
	} else if len(m.ProjectOverrides)+len(m.ImportOverrides) > 0 {
		return fmt.Errorf("manifest %q contains overrides but was imported by %q. Overrides are allowed only in the root manifest", shortFileName(checkout.Root, repoPath, file, ref), parentImport)
	}

	// Process remote imports.
	for _, imp := range m.Imports {
		// Apply override if it exists.
		imp, err := overrideImport(imp, ld.ProjectOverrides, ld.ImportOverrides)
		if err != nil {
			return err
		}
		nextRoot := filepath.Join(root, imp.Root)
		imp.Name = filepath.Join(nextRoot, imp.Name)
		if parentImport != nil {
			imp.Parent = parentImport.Name
		}
		key := imp.ProjectKey()
		p, ok := ld.localProjects[key]
		if !ok && ld.disallowClone {
			return fmt.Errorf("import %q (remote %s) is missing in checkout %s; run 'jiri update' first", imp.Name, imp.Remote, checkout.Root)
		}
		cacheDirPath, err := cacheDirPathFromRemote(ctx, imp.Remote)
		if err != nil {
			return err
		}

		if !ok {
			lm := slices.Contains(localManifestProjects, imp.Name)
			if err := ld.cloneManifestRepo(ctx, &imp, cacheDirPath, lm); err != nil {
				return err
			}
			p = ld.localProjects[key]
		}
		// Reset the project to its specified branch and load the next file.  Note
		// that we call load() recursively, so multiple files may be loaded by
		// loadImport.
		p.Revision = imp.Revision
		p.ManifestPath = f
		ld.importProjects[key] = p

		if err := ld.loadImport(ctx, nextRoot, imp, cacheDirPath, p, localManifestProjects, !ok); err != nil {
			return err
		}
	}

	// Process local imports.
	for _, local := range m.LocalImports {
		nextFile := filepath.Join(filepath.Dir(file), local.File)
		if err := ld.Load(ctx, root, repoPath, nextFile, ref, "", parentImport, localManifestProjects); err != nil {
			return err
		}
	}

	hookMap := make(map[string][]*Hook)

	for idx := range m.Hooks {
		hook := &m.Hooks[idx]
		if err := hook.validate(); err != nil {
			return err
		}
		hookMap[hook.ProjectName] = append(hookMap[hook.ProjectName], hook)
	}

	// Collect projects.
	for _, project := range m.Projects {
		// Apply override if it exists.
		project, err := overrideProject(project, ld.ProjectOverrides, ld.ImportOverrides)
		if err != nil {
			return err
		}
		// normalize project attributes
		project.ComputedAttributes = newAttributes(project.Attributes)
		project.Attributes = project.ComputedAttributes.String()
		// Make paths absolute by prepending <root>.
		project.absolutizePaths(filepath.Join(checkout.Root, root))

		if hooks, ok := hookMap[project.Name]; ok {
			for _, hook := range hooks {
				hook.ActionPath = project.Path
			}
		}

		// Prepend the root to the project name.  This will be a noop if the import is not rooted.
		project.Name = filepath.Join(root, project.Name)
		key := project.Key()

		if r, ok := ld.importProjects[key]; ok {
			// update revision for this project
			if r.Revision != "" && r.Revision != "HEAD" {
				if project.Revision == "" || project.Revision == "HEAD" {
					project.Revision = r.Revision
				} else if r.Revision != project.Revision {
					return fmt.Errorf("project %q found in %q defines different revision than its corresponding import tag.", key, shortFileName(checkout.Root, repoPath, file, ref))
				}
			}
		}

		if dup, ok := ld.Projects[key]; ok && !reflect.DeepEqual(dup, project) {
			// TODO(toddw): Tell the user the other conflicting file.
			return fmt.Errorf("duplicate project %q found in %q", key, shortFileName(checkout.Root, repoPath, file, ref))
		}

		// Record manifest location.
		project.ManifestPath = f
		if r, ok := ld.importProjects[key]; ok {
			project.ImportManifestPath = r.ManifestPath
		}
		if parentImport != nil {
			if project.Remote == parentImport.Remote {
				// Enforce that project and import names always match up, so we can
				// correctly use localManifestProjects.
				if project.Name != parentImport.Name {
					return fmt.Errorf("project name differs from import name for %s", parentImport.Remote)
				}
				project.ImportedBy = parentImport.Parent
			} else {
				project.ImportedBy = parentImport.Name
			}
		}

		ld.Projects[key] = project
	}

	for _, hook := range m.Hooks {
		if hook.ActionPath == "" {
			return fmt.Errorf("invalid hook %q for project %q. Please make sure you are importing project %q and this hook is in the manifest which directly/indirectly imports that project.", hook.Name, hook.ProjectName, hook.ProjectName)
		}
		key := hook.Key()
		ld.Hooks[key] = hook
	}

	for _, pkg := range m.Packages {
		// normalize package attributes.
		pkg.ComputedAttributes = newAttributes(pkg.Attributes)
		pkg.Attributes = pkg.ComputedAttributes.String()
		// Record manifest location.
		pkg.ManifestPath = f
		key := pkg.Key()
		if val, ok := ld.Packages[key]; ok {
			// Package with same remote url and local path already exists in manifest.
			// Abort loading.
			return fmt.Errorf("conflicting packages: %v conflicts %v when loading manifest %s", val, pkg, file)
		}
		ld.Packages[key] = pkg
	}
	return nil
}

func (ld *loader) loadImport(ctx context.Context, root string, imp Import, cacheDirPath string, project Project, localManifestProjects []string, justCloned bool) (e error) {
	lm := slices.Contains(localManifestProjects, project.Name)
	ref := ""

	if v, ok := ld.importCacheMap[strings.Trim(project.Remote, "/")]; ok {
		// local manifest in cache takes precedence as this might be manifest mentioned in .jiri_manifest
		lm = v.localManifest
		ref = v.ref
		// check conflicting imports
		if !lm && ref != "JIRI_HEAD" {
			if tref, err := GetHeadRevision(project); err != nil {
				return err
			} else if tref != ref {
				return fmt.Errorf("Conflicting ref for import %s - %q and %q. There are conflicting imports in file:\n%s:\n%q and %q",
					color.FromContext(ctx).Red(project.Remote), ref, tref, color.FromContext(ctx).Yellow(ld.parentFile),
					color.FromContext(ctx).Yellow(v.parentImport), color.FromContext(ctx).Yellow(imp.Parent))
			}
		}
	} else {
		// We don't need to fetch or find ref for local manifest changes
		if !lm {
			// When justCloned is true, cloneManifestRepo already updated the
			// cache, cloned the repo, and fetched the target revision (or
			// default branch).
			if !justCloned {
				// We only fetch on updates.
				if ld.update {
					// Fetch only if project not pinned or revision not available in
					// local git as we anyways update all the projects later.
					fetch := true
					if project.Revision != "" && project.Revision != "HEAD" {
						if _, err := gitutil.New(gitutil.RootDirOpt(project.Path)).Show(ctx, project.Revision, ""); err == nil {
							fetch = false
						} else if ctx.Err() != nil {
							return err
						}
					}
					if fetch {
						if cacheDirPath != "" {
							remoteUrl := rewriteRemote(ctx, project.Remote)
							if err := updateOrCreateCache(ctx, cacheDirPath, remoteUrl, project.Revision, 0); err != nil {
								return err
							}
						}
						// Fetch state from the remote so we can read the updated
						// manifest later using `git show`, but don't change the
						// current checkout state of the imported repo. That will be
						// handled later when updating projects.
						if err := fetchAll(ctx, project); err != nil {
							return fmt.Errorf("Fetch failed for project(%s), %s", project.Path, err)
						}
					}
				} else {
					// If not updating then try to get file from JIRI_HEAD
					if _, err := gitutil.New(gitutil.RootDirOpt(project.Path)).Show(ctx, "JIRI_HEAD", ""); err == nil {
						// JIRI_HEAD available, set ref
						ref = "JIRI_HEAD"
					} else if ctx.Err() != nil {
						return err
					}
				}
			}
			if ref == "" {
				var err error
				if ref, err = GetHeadRevision(project); err != nil {
					return err
				}
			}
		}
		ld.importCacheMap[strings.Trim(project.Remote, "/")] = importCache{
			localManifest: lm,
			ref:           ref,
			parentImport:  imp.Name,
		}
	}
	// Only recursively load import project's local manifest if it is explicitly passed to -local-manifest-project
	if lm {
		return ld.Load(ctx, root, "", filepath.Join(project.Path, imp.Manifest), "", imp.cycleKey(), &imp, localManifestProjects)
	}
	return ld.Load(ctx, root, project.Path, imp.Manifest, ref, imp.cycleKey(), &imp, localManifestProjects)
}

// loadManifestFile loads the manifest starting with file using localProjects,
// refusing to clone missing remote manifest repositories when disallowClone is true.
func loadManifestFile(ctx context.Context, file string, localProjects Projects, localManifestProjects []string, disallowClone bool) (Projects, Hooks, Packages, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	ld := newManifestLoader(localProjects, false, file)
	ld.disallowClone = disallowClone
	if err := ld.Load(ctx, "", "", file, "", "", nil, localManifestProjects); err != nil {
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
