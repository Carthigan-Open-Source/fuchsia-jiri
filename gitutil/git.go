// Copyright 2015 The Vanadium Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gitutil

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/envvar"
	"go.fuchsia.dev/jiri/log"
	"go.fuchsia.dev/jiri/osutil"
)

type GitError struct {
	Root        string
	Args        []string
	Output      string
	ErrorOutput string
	err         error
}

func Error(output, errorOutput string, err error, root string, args ...string) GitError {
	return GitError{
		Root:        root,
		Args:        args,
		Output:      output,
		ErrorOutput: errorOutput,
		err:         err,
	}
}

func (ge GitError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "(%s) git ", ge.Root)
	b.WriteString(strings.Join(ge.Args, " "))
	fmt.Fprintf(&b, "' failed (%s)", ge.err)
	if ge.Output != "" {
		b.WriteString("\nstdout:\n")
		b.WriteString(ge.Output)
	}
	if ge.ErrorOutput != "" {
		b.WriteString("\nstderr:\n")
		b.WriteString(ge.ErrorOutput)
	}
	return b.String()
}

type Git struct {
	env       map[string]string
	rootDir   string
	userName  string
	userEmail string
}

type gitOpt interface {
	gitOpt()
}
type AuthorDateOpt string
type CommitterDateOpt string
type RootDirOpt string
type UserNameOpt string
type UserEmailOpt string

func (AuthorDateOpt) gitOpt()    {}
func (CommitterDateOpt) gitOpt() {}
func (RootDirOpt) gitOpt()       {}
func (UserNameOpt) gitOpt()      {}
func (UserEmailOpt) gitOpt()     {}

type Reference struct {
	Name     string
	Revision string
	IsHead   bool
}

type Branch struct {
	*Reference
	Tracking *Reference
}

type Revision string
type BranchName string

const (
	RemoteType = "remote"
	LocalType  = "local"
)

// New is the Git factory.
func New(opts ...gitOpt) *Git {
	rootDir := ""
	userName := ""
	userEmail := ""
	env := map[string]string{}
	for _, opt := range opts {
		switch typedOpt := opt.(type) {
		case AuthorDateOpt:
			env["GIT_AUTHOR_DATE"] = string(typedOpt)
		case CommitterDateOpt:
			env["GIT_COMMITTER_DATE"] = string(typedOpt)
		case RootDirOpt:
			rootDir = string(typedOpt)
		case UserNameOpt:
			userName = string(typedOpt)
		case UserEmailOpt:
			userEmail = string(typedOpt)
		}
	}

	// Auto-detect bare repository and set GIT_DIR="."
	// This is necessary for using bare repos when
	// safe.bareRepository is set to 'explicit'
	if rootDir != "" {
		configPath := filepath.Join(rootDir, "config")
		if _, err := os.Stat(configPath); err == nil {
			content, err := os.ReadFile(configPath)
			if err == nil && strings.Contains(string(content), "bare = true") {
				env["GIT_DIR"] = "."
			}
		}
	}

	return &Git{
		env:       env,
		rootDir:   rootDir,
		userName:  userName,
		userEmail: userEmail,
	}
}

// withEnv returns a copy of g that sets an extra environment variable for
// every git command it runs.
func (g *Git) withEnv(key, value string) *Git {
	clone := *g
	clone.env = maps.Clone(g.env)
	if clone.env == nil {
		clone.env = map[string]string{}
	}
	clone.env[key] = value
	return &clone
}

func (g *Git) dir(ctx context.Context) string {
	if g.rootDir != "" {
		return g.rootDir
	}
	if checkout := jiri.CheckoutFromContext(ctx); checkout != nil {
		return checkout.Cwd
	}
	return ""
}

// RootDir returns the root directory of the git repository.
func (g *Git) RootDir() string {
	return g.rootDir
}

// Add adds a file to staging.
func (g *Git) Add(ctx context.Context, file string) error {
	return g.run(ctx, "add", file)
}

// Add adds a file to staging.
func (g *Git) AddUpdatedFiles(ctx context.Context) error {
	return g.run(ctx, "add", "-u")
}

// AddRemote adds a new remote with the given name and path.
func (g *Git) AddRemote(ctx context.Context, name, path string) error {
	return g.run(ctx, "remote", "add", name, path)
}

// AddOrReplacePartialRemote adds a new partial remote with given name, path, and filter.
// If the name already exists, it replaces the named remote with new path and filter.
// If filter is empty, partialCloneFilter is unset/omitted.
func (g *Git) AddOrReplacePartialRemote(ctx context.Context, name, path, filter string) error {
	configKey := fmt.Sprintf("remote.%s.url", name)
	if err := g.Config(ctx, configKey, path); err != nil {
		return err
	}
	configKey = fmt.Sprintf("remote.%s.partialCloneFilter", name)
	if filter == "" {
		// If filter is empty, unset any existing partialCloneFilter.
		_ = g.Config(ctx, "--unset-all", configKey)
	} else {
		if err := g.Config(ctx, configKey, filter); err != nil {
			return err
		}
	}
	configKey = fmt.Sprintf("remote.%s.promisor", name)
	if err := g.Config(ctx, configKey, "true"); err != nil {
		return err
	}
	configKey = fmt.Sprintf("remote.%s.fetch", name)
	configVal := fmt.Sprintf("+refs/heads/*:refs/remotes/%s/*", name)
	if err := g.Config(ctx, configKey, configVal); err != nil {
		return err
	}
	return nil
}

// AddOrReplaceRemote adds a new remote with given name and path. If the name
// already exists, it replaces the named remote with new path.
func (g *Git) AddOrReplaceRemote(ctx context.Context, name, path string) error {
	configKey := fmt.Sprintf("remote.%s.url", name)
	if err := g.Config(ctx, configKey, path); err != nil {
		return err
	}
	configKey = fmt.Sprintf("remote.%s.fetch", name)
	configVal := fmt.Sprintf("+refs/heads/*:refs/remotes/%s/*", name)
	if err := g.Config(ctx, configKey, configVal); err != nil {
		return err
	}
	return nil
}

// AssumeUnchanged registers file contents unchanged in the working tree to the index.
// Or unset the unchanged flag if unchanged set as false.
func (g *Git) AssumeUnchanged(ctx context.Context, unchanged bool, dir string) error {
	if unchanged {
		return g.run(ctx, "update-index", "--assume-unchanged", dir)
	}
	return g.run(ctx, "update-index", "--no-assume-unchanged", dir)
}

// RefreshIndex runs `git update-index --refresh` and ignores exit status 1.
// We ignore exit status 1 because it indicates that there are local changes
// (dirty files), which is expected and fine since we might be doing a reset
// afterwards. We only care about refreshing the stat cache for clean files
// whose metadata (like ctime) has changed.
func (g *Git) RefreshIndex(ctx context.Context) error {
	var stdout, stderr bytes.Buffer
	if err := g.runGit(ctx, &stdout, &stderr, "update-index", "--refresh"); err != nil {
		if exitError, ok := err.(*exec.ExitError); ok && exitError.ExitCode() == 1 {
			return nil
		}
		return Error(stdout.String(), stderr.String(), err, g.dir(ctx), "update-index", "--refresh")
	}
	return nil
}

// GetRemoteBranchesContaining returns a slice of the remote branches
// which contains the given commit
func (g *Git) GetRemoteBranchesContaining(ctx context.Context, commit string) ([]string, error) {
	branches, _, err := g.GetBranches(ctx, "-r", "--contains", commit)
	return branches, err
}

// BranchesDiffer tests whether two branches have any changes between them.
func (g *Git) BranchesDiffer(ctx context.Context, branch1, branch2 string) (bool, error) {
	out, err := g.runOutput(ctx, "--no-pager", "diff", "--name-only", branch1+".."+branch2)
	if err != nil {
		return false, err
	}
	// If output is empty, then there is no difference.
	if len(out) == 0 {
		return false, nil
	}
	// Otherwise there is a difference.
	return true, nil
}

// GetAllBranchesInfo returns information about all branches.
func (g *Git) GetAllBranchesInfo(ctx context.Context) ([]Branch, error) {
	branchesInfo, err := g.runOutput(ctx, "for-each-ref", "--format", "%(refname:short):%(upstream:short):%(objectname):%(HEAD):%(upstream)", "refs/heads")
	if err != nil {
		return nil, err
	}
	var upstreamRefs []string
	var branches []Branch
	for _, branchInfo := range branchesInfo {
		s := strings.SplitN(branchInfo, ":", 5)
		branch := Branch{
			&Reference{
				Name:     s[0],
				Revision: s[2],
				IsHead:   s[3] == "*",
			},
			nil,
		}
		if s[1] != "" {
			upstreamRefs = append(upstreamRefs, s[4])
		}
		branches = append(branches, branch)
	}

	args := append([]string{"show-ref"}, upstreamRefs...)
	if refsInfo, err := g.runOutput(ctx, args...); err == nil {
		refs := map[string]string{}
		for _, info := range refsInfo {
			strs := strings.SplitN(info, " ", 2)
			refs[strs[1]] = strs[0]
		}
		for i, branchInfo := range branchesInfo {
			s := strings.SplitN(branchInfo, ":", 5)
			if s[1] != "" {
				branches[i].Tracking = &Reference{
					Name:     s[1],
					Revision: refs[s[4]],
				}
			}
		}
	}

	return branches, nil
}

// IsRevAvailable checks if a commit hash is available locally.
func (g *Git) IsRevAvailable(ctx context.Context, remote, rev string) bool {
	checkout := jiri.CheckoutFromContext(ctx)
	// If it wants HEAD, always fetch.
	if rev == "" || rev == "HEAD" {
		return false
	}
	// In a partial clone, looking up a missing object makes git fetch it from
	// the promisor remote. That fetch doesn't tell the server which objects we
	// already have, so for a missing commit the server sends the commit's
	// entire history, which can take minutes for large repos. The caller
	// fetches the revision properly if it's not available, so the lookup
	// should just fail instead.
	g = g.withEnv("GIT_NO_LAZY_FETCH", "1")
	// Ensure the revision is present.
	if checkout != nil && checkout.PartialCloneFilter(remote) != "" {
		currentRevision, err := g.CurrentRevision(ctx)
		if err != nil {
			log.Errorf(ctx, "could not get current revision\n")
			return false
		}
		if rev != currentRevision {
			// Resolving rev fails when it's missing locally, which is
			// expected here and just means it needs to be fetched.
			expectedRevision, err := g.CurrentRevisionForRef(ctx, rev)
			if err != nil {
				log.Debugf(ctx, "revision %s not available locally: %s", rev, err)
				return false
			}
			if currentRevision != expectedRevision {
				return false
			}
		}
	}
	if err := g.run(ctx, "cat-file", "-e", rev); err != nil {
		return false
	}
	return true
}

// Checkout checks out the given ref.
func (g *Git) Checkout(ctx context.Context, ref string, opts ...CheckoutOpt) error {
	args := []string{"checkout"}
	var force ForceOpt = false
	var detach DetachOpt = false
	for _, opt := range opts {
		switch typedOpt := opt.(type) {
		case ForceOpt:
			force = typedOpt
		case DetachOpt:
			detach = typedOpt
		}
	}
	if force {
		args = append(args, "-f")
	}
	if detach {
		args = append(args, "--detach")
	}

	args = append(args, ref)
	if err := g.run(ctx, args...); err != nil {
		return err
	}
	return nil
}

// Clone clones the given repository to the given local path.  If reference is
// not empty it uses the given path as a reference/shared repo.
func (g *Git) Clone(ctx context.Context, repo, path string, opts ...CloneOpt) error {
	args := []string{"clone"}
	for _, opt := range opts {
		switch typedOpt := opt.(type) {
		case BareOpt:
			if typedOpt {
				args = append(args, "--bare")
			}
		case ReferenceOpt:
			reference := string(typedOpt)
			if reference != "" {
				args = append(args, []string{"--reference-if-able", reference}...)
			}
		case SharedOpt:
			if typedOpt {
				args = append(args, []string{"--shared", "--local"}...)
			}
		case NoCheckoutOpt:
			if typedOpt {
				args = append(args, "--no-checkout")
			}
		case DepthOpt:
			if typedOpt > 0 {
				args = append(args, []string{"--depth", strconv.Itoa(int(typedOpt))}...)
			}
		case PartialFilterOpt:
			if string(typedOpt) != "" {
				args = append(args, "--filter="+string(typedOpt))
			}
		case DissociateOpt:
			if typedOpt {
				args = append(args, "--dissociate")
			}
		}
	}
	args = append(args, repo)
	args = append(args, path)
	return g.run(ctx, args...)
}

// CloneMirror clones the given repository using mirror flag.
func (g *Git) CloneMirror(ctx context.Context, repo, path string, depth int) error {
	args := []string{"clone", "--mirror"}
	if depth > 0 {
		args = append(args, []string{"--depth", strconv.Itoa(depth)}...)
	}
	args = append(args, []string{repo, path}...)
	return g.run(ctx, args...)
}

// CloneRecursive clones the given repository recursively to the given local path.
func (g *Git) CloneRecursive(ctx context.Context, repo, path string) error {
	return g.run(ctx, "clone", "--recursive", repo, path)
}

// Commit commits all files in staging with an empty message.
func (g *Git) Commit(ctx context.Context) error {
	return g.run(ctx, "commit", "--allow-empty", "--allow-empty-message", "--no-edit")
}

// CommitAmend amends the previous commit with the currently staged
// changes. Empty commits are allowed.
func (g *Git) CommitAmend(ctx context.Context) error {
	return g.run(ctx, "commit", "--amend", "--allow-empty", "--no-edit")
}

// CommitAmendWithMessage amends the previous commit with the
// currently staged changes, and the given message. Empty commits are
// allowed.
func (g *Git) CommitAmendWithMessage(ctx context.Context, message string) error {
	return g.run(ctx, "commit", "--amend", "--allow-empty", "-m", message)
}

// CommitFile commits the given file with the given commit message.
func (g *Git) CommitFile(ctx context.Context, fileName, message string) error {
	if err := g.Add(ctx, fileName); err != nil {
		return err
	}
	return g.CommitWithMessage(ctx, message)
}

// CommitMessages returns the concatenation of all commit messages on
// <branch> that are not also on <baseBranch>.
func (g *Git) CommitMessages(ctx context.Context, branch, baseBranch string) (string, error) {
	out, err := g.runOutput(ctx, "log", "--no-merges", baseBranch+".."+branch)
	if err != nil {
		return "", err
	}
	return strings.Join(out, "\n"), nil
}

// CommitNoVerify commits all files in staging with the given
// message and skips all git-hooks.
func (g *Git) CommitNoVerify(ctx context.Context, message string) error {
	return g.run(ctx, "commit", "--allow-empty", "--allow-empty-message", "--no-verify", "-m", message)
}

// CommitWithMessage commits all files in staging with the given
// message.
func (g *Git) CommitWithMessage(ctx context.Context, message string) error {
	return g.run(ctx, "commit", "--allow-empty", "--allow-empty-message", "-m", message)
}

// Committers returns a list of committers for the current repository
// along with the number of their commits.
func (g *Git) Committers(ctx context.Context) ([]string, error) {
	out, err := g.runOutput(ctx, "shortlog", "-s", "-n", "-e")
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Provides list of commits reachable from rev but not from base
// rev can be a branch/tag or revision name.
func (g *Git) ExtraCommits(ctx context.Context, rev, base string) ([]string, error) {
	return g.runOutput(ctx, "rev-list", base+".."+rev)
}

// CountCommits returns the number of commits on <branch> that are not
// on <base>.
func (g *Git) CountCommits(ctx context.Context, branch, base string) (int, error) {
	args := []string{"rev-list", "--count", branch}
	if base != "" {
		args = append(args, "^"+base)
	}
	args = append(args, "--")
	out, err := g.runOutput(ctx, args...)
	if err != nil {
		return 0, err
	}
	if got, want := len(out), 1; got != want {
		return 0, fmt.Errorf("unexpected length of %v: got %v, want %v", out, got, want)
	}
	count, err := strconv.Atoi(out[0])
	if err != nil {
		return 0, fmt.Errorf("Atoi(%v) failed: %v", out[0], err)
	}
	return count, nil
}

// Get one line log
func (g *Git) OneLineLog(ctx context.Context, rev string) (string, error) {
	out, err := g.runOutput(ctx, "log", "--pretty=oneline", "-n", "1", "--abbrev-commit", rev)
	if err != nil {
		return "", err
	}
	if got, want := len(out), 1; got != want {
		log.Warningf(ctx, "wanted one line log, got %d line log: %q", got, out)
	}
	return out[0], nil
}

// CheckBranchExists checks if a branch exists locally.
func (g *Git) CheckBranchExists(ctx context.Context, branch string) (bool, error) {
	out, err := g.runOutput(ctx, "show-branch", branch)
	if len(out) == 0 {
		return false, err
	}
	return true, err
}

// CreateBranch creates a new branch with the given name.
func (g *Git) CreateBranch(ctx context.Context, branch string) error {
	return g.run(ctx, "branch", branch)
}

// CreateBranchFromRef creates a new branch from an existing reference.
func (g *Git) CreateBranchFromRef(ctx context.Context, branch, ref string) error {
	return g.run(ctx, "branch", branch, ref)
}

// CreateAndCheckoutBranch creates a new branch with the given name
// and checks it out.
func (g *Git) CreateAndCheckoutBranch(ctx context.Context, branch string) error {
	return g.run(ctx, "checkout", "-b", branch)
}

// SetUpstream sets the upstream branch to the given one.
func (g *Git) SetUpstream(ctx context.Context, branch, upstream string) error {
	return g.run(ctx, "branch", "-u", upstream, branch)
}

// UpdateRef updates a ref to the given revision.
func (g *Git) UpdateRef(ctx context.Context, ref, revision string) error {
	return g.run(ctx, "update-ref", ref, revision)
}

// LsRemote lists references in a remote repository.
func (g *Git) LsRemote(ctx context.Context, args ...string) (string, error) {
	a := []string{"ls-remote"}
	a = append(a, args...)
	out, err := g.runOutput(ctx, a...)
	if err != nil {
		return "", err
	}
	if got, want := len(out), 1; got != want {
		return "", fmt.Errorf("git ls-remote %s: unexpected length of %s: got %d, want %d", strings.Join(args, " "), out, got, want)
	}
	return out[0], nil
}

// CreateBranchWithUpstream creates a new branch and sets the upstream
// repository to the given upstream.
func (g *Git) CreateBranchWithUpstream(ctx context.Context, branch, upstream string) error {
	return g.run(ctx, "branch", branch, upstream)
}

// UserInfoForCommit returns user name and email for a given reference.
func (g *Git) UserInfoForCommit(ctx context.Context, ref string) (string, string, error) {
	out, err := g.runOutput(ctx, "log", "-n", "1", "--format=format:%cn:%ce", ref)
	if err != nil {
		return "", "", err
	}
	info := strings.SplitN(out[0], ":", 2)
	return info[0], info[1], nil
}

// CurrentBranchName returns the name of the current branch.
func (g *Git) CurrentBranchName(ctx context.Context) (string, error) {
	out, err := g.runOutput(ctx, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	if got, want := len(out), 1; got != want {
		return "", fmt.Errorf("unexpected length of %v: got %v, want %v", out, got, want)
	}
	return out[0], nil
}

func (g *Git) GetSymbolicRef(ctx context.Context) (string, error) {
	out, err := g.runOutput(ctx, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		return "", err
	}
	if got, want := len(out), 1; got != want {
		return "", fmt.Errorf("unexpected length of %v: got %v, want %v", out, got, want)
	}
	return out[0], nil
}

// RemoteBranchName returns the name of the tracking branch stripping remote name from it.
// It will search recursively if current branch tracks a local branch.
func (g *Git) RemoteBranchName(ctx context.Context) (string, error) {
	branch, err := g.CurrentBranchName(ctx)
	if err != nil || branch == "" {
		return "", err
	}

	trackingBranch, err := g.TrackingBranchName(ctx)
	if err != nil || trackingBranch == "" {
		return "", err
	}

	for {
		out, err := g.runOutput(ctx, "config", "branch."+branch+".remote")
		if err != nil || len(out) == 0 {
			return "", err
		}
		if got, want := len(out), 1; got != want {
			return "", fmt.Errorf("unexpected length of %v: got %v, want %v", out, got, want)
		}
		// check if current branch tracks local branch
		if out[0] != "." {
			return strings.Replace(trackingBranch, out[0]+"/", "", 1), nil
		} else {
			branch = trackingBranch
			if trackingBranch, err = g.TrackingBranchFromSymbolicRef(ctx, "refs/heads/"+trackingBranch); err != nil || trackingBranch == "" {
				return "", err
			}
		}
	}
}

// TrackingBranchName returns the name of the tracking branch.
func (g *Git) TrackingBranchName(ctx context.Context) (string, error) {
	currentRef, err := g.GetSymbolicRef(ctx)
	if err != nil {
		return "", err
	}
	return g.TrackingBranchFromSymbolicRef(ctx, currentRef)
}

// TrackingBranchFromSymbolicRef returns the name of the tracking branch for provided ref
func (g *Git) TrackingBranchFromSymbolicRef(ctx context.Context, ref string) (string, error) {
	out, err := g.runOutput(ctx, "for-each-ref", "--format", "%(upstream:short)", ref)
	if err != nil || len(out) == 0 {
		return "", err
	}
	if got, want := len(out), 1; got != want {
		return "", fmt.Errorf("unexpected length of %v: got %v, want %v", out, got, want)
	}
	return out[0], nil
}

func (g *Git) IsOnBranch(ctx context.Context) bool {
	_, err := g.runOutput(ctx, "symbolic-ref", "-q", "HEAD")
	return err == nil
}

// CurrentGitHooksPath returns the gitHooks directory of a project.
// Submodules gitHooks are under //.git/modules under superproject.
func (g *Git) CurrentGitHooksPath(ctx context.Context) (string, error) {
	out, err := g.runOutput(ctx, "rev-parse", "--git-path", "hooks")
	if err != nil {
		return "", err
	}
	if len(out) != 1 {
		return "", fmt.Errorf("unexpected length of %v: got %v, want 1", out, len(out))
	}
	hooksPath := out[0]
	// rev-parse will return an absolute path if the hooks directory and the cwd
	// don't share a prefix. Only newer versions of git (2.31.0 and later)
	// support the `--path-format=absolute` flag to `git rev-parse`.
	if filepath.IsAbs(hooksPath) {
		return hooksPath, nil
	}
	return filepath.Join(g.dir(ctx), hooksPath), nil
}

// CurrentRevision returns the current revision.
func (g *Git) CurrentRevision(ctx context.Context) (string, error) {
	return g.CurrentRevisionForRef(ctx, "HEAD")
}

// CurrentRevisionForRef gets current rev for ref/branch/tags
func (g *Git) CurrentRevisionForRef(ctx context.Context, ref string) (string, error) {
	if _, err := hex.DecodeString(ref); len(ref) == 40 && err == nil {
		// b/234618400 annotated tags create hash, which looks identical to commit hash.
		// cat-file command returns "tag" for annotated tags (note: returns commit for non-annotated tags)
		if out, err := g.runOutput(ctx, "cat-file", "-t", ref); err == nil && len(out) == 1 && out[0] == "commit" {
			return ref, nil
		}
	}
	out, err := g.runOutput(ctx, "rev-list", "-n", "1", ref)
	if err != nil {
		return "", err
	}
	if got, want := len(out), 1; got != want {
		return "", fmt.Errorf("unexpected length of %v: got %v, want %v", out, got, want)
	}
	return out[0], nil
}

// CurrentRevisionOfBranch returns the current revision of the given branch.
func (g *Git) CurrentRevisionOfBranch(ctx context.Context, branch string) (string, error) {
	// Using rev-list instead of rev-parse as latter doesn't work well with tag
	out, err := g.runOutput(ctx, "rev-list", "-n", "1", branch)
	if err != nil {
		return "", err
	}
	if got, want := len(out), 1; got != want {
		return "", fmt.Errorf("unexpected length of %v: got %v, want %v", out, got, want)
	}
	return out[0], nil
}

func (g *Git) CherryPick(ctx context.Context, rev string) error {
	err := g.run(ctx, "cherry-pick", rev)
	return err
}

// DeleteBranch deletes the given branch.
func (g *Git) DeleteBranch(ctx context.Context, branch string, opts ...DeleteBranchOpt) error {
	args := []string{"branch"}
	force := false
	for _, opt := range opts {
		switch typedOpt := opt.(type) {
		case ForceOpt:
			force = bool(typedOpt)
		}
	}
	if force {
		args = append(args, "-D")
	} else {
		args = append(args, "-d")
	}
	args = append(args, branch)
	return g.run(ctx, args...)
}

// DirExistsOnBranch returns true if a directory with the given name
// exists on the branch.  If branch is empty it defaults to "main".
func (g *Git) DirExistsOnBranch(ctx context.Context, dir, branch string) bool {
	if dir == "." {
		dir = ""
	}
	if branch == "" {
		branch = "main"
	}
	args := []string{"ls-tree", "-d", branch + ":" + dir}
	return g.run(ctx, args...) == nil
}

// CreateLightweightTag creates a lightweight tag with a given name.
func (g *Git) CreateLightweightTag(ctx context.Context, name string) error {
	return g.run(ctx, "tag", name)
}

// Fetch fetches refs and tags from the given remote.
func (g *Git) Fetch(ctx context.Context, remote string, opts ...FetchOpt) error {
	return g.FetchRefspec(ctx, remote, "", opts...)
}

// FetchRefspec fetches refs and tags from the given remote for a particular refspec.
func (g *Git) FetchRefspec(ctx context.Context, remote, refspec string, opts ...FetchOpt) error {
	tags := false
	all := false
	prune := false
	updateShallow := false
	depth := 0
	fetchTag := ""
	updateHeadOk := false
	jobs := uint(0)
	force := false
	for _, opt := range opts {
		switch typedOpt := opt.(type) {
		case TagsOpt:
			tags = bool(typedOpt)
		case AllOpt:
			all = bool(typedOpt)
		case PruneOpt:
			prune = bool(typedOpt)
		case DepthOpt:
			depth = int(typedOpt)
		case UpdateShallowOpt:
			updateShallow = bool(typedOpt)
		case FetchTagOpt:
			fetchTag = string(typedOpt)
		case UpdateHeadOkOpt:
			updateHeadOk = bool(typedOpt)
		case JobsOpt:
			jobs = uint(typedOpt)
		case ForceOpt:
			force = bool(typedOpt)
		}
	}
	args := []string{}
	args = append(args, "fetch")
	if prune {
		args = append(args, "-p")
	}
	if tags {
		args = append(args, "--tags")
	}
	if force {
		args = append(args, "--force")
	}
	if depth > 0 {
		args = append(args, "--depth", strconv.Itoa(depth))
	}
	if updateShallow {
		args = append(args, "--update-shallow")
	}
	if all {
		args = append(args, "--all")
	}
	if updateHeadOk {
		args = append(args, "--update-head-ok")
	}
	if jobs > 0 {
		args = append(args, "--jobs="+strconv.FormatUint(uint64(jobs), 10))
	}
	if remote != "" {
		args = append(args, remote)
	}
	if fetchTag != "" {
		args = append(args, "tag", fetchTag)
	}
	if refspec != "" {
		args = append(args, refspec)
	}

	return g.run(ctx, args...)
}

// StatusItem represents a single status entry from git status.
type StatusItem struct {
	X, Y    byte
	Path    string
	OldPath string
}

// Status returns the git status.
// It uses --porcelain and -z to ensure robust parsing.
func (g *Git) Status(ctx context.Context, args ...string) ([]StatusItem, error) {
	cmdArgs := []string{"--no-optional-locks", "status", "--porcelain", "-z"}
	cmdArgs = append(cmdArgs, args...)
	var stdout, stderr bytes.Buffer
	if err := g.runGit(ctx, &stdout, &stderr, cmdArgs...); err != nil {
		return nil, Error(stdout.String(), stderr.String(), err, g.dir(ctx), cmdArgs...)
	}

	var items []StatusItem
	output := stdout.Bytes()
	if len(output) == 0 {
		return nil, nil
	}

	parts := bytes.Split(output, []byte{0})
	for i := 0; i < len(parts); i++ {
		part := parts[i]
		if len(part) == 0 {
			continue
		}
		if len(part) < 3 {
			// Malformed
			continue
		}
		item := StatusItem{
			X:    part[0],
			Y:    part[1],
			Path: string(part[3:]),
		}
		if item.X == 'R' || item.X == 'C' || item.Y == 'R' || item.Y == 'C' {
			i++
			if i < len(parts) {
				item.OldPath = string(parts[i])
			}
		}
		items = append(items, item)
	}
	return items, nil
}

// FilesWithUncommittedChanges returns the list of files that have
// uncommitted changes (excluding untracked files).
func (g *Git) FilesWithUncommittedChanges(ctx context.Context) ([]string, error) {
	items, err := g.Status(ctx, "-uno")
	if err != nil {
		return nil, err
	}
	var files []string
	for _, item := range items {
		files = append(files, item.Path)
		if item.OldPath != "" {
			files = append(files, item.OldPath)
		}
	}
	return files, nil
}

// IsDirty returns true if the repository has any uncommitted changes or untracked files.
func (g *Git) IsDirty(ctx context.Context) (bool, error) {
	var stdout, stderr bytes.Buffer
	if err := g.runGit(ctx, &stdout, &stderr, "--no-optional-locks", "status", "--porcelain"); err != nil {
		return false, Error(stdout.String(), stderr.String(), err, g.dir(ctx), "--no-optional-locks", "status", "--porcelain")
	}
	return stdout.Len() > 0, nil
}

// GetBranches returns a slice of the local branches of the current
// repository, followed by the name of the current branch. The
// behavior can be customized by providing optional arguments
// (e.g. --merged).
func (g *Git) GetBranches(ctx context.Context, args ...string) ([]string, string, error) {
	args = append([]string{"branch"}, args...)
	out, err := g.runOutput(ctx, args...)
	if err != nil {
		return nil, "", err
	}
	branches, current := []string{}, ""
	for _, branch := range out {
		if after, ok := strings.CutPrefix(branch, "*"); ok {
			branch = strings.TrimSpace(after)
			if g.IsOnBranch(ctx) {
				current = branch
			} else {
				// Do not append detached head
				continue
			}
		}
		branches = append(branches, strings.TrimSpace(branch))
	}
	return branches, current, nil
}

// BranchExists tests whether a branch with the given name exists in
// the local repository.
func (g *Git) BranchExists(ctx context.Context, branch string) (bool, error) {
	var stdout, stderr bytes.Buffer
	args := []string{"rev-parse", "--verify", "--quiet", branch}
	err := g.runGit(ctx, &stdout, &stderr, args...)
	if err != nil && stderr.String() != "" {
		return false, Error(stdout.String(), stderr.String(), err, g.dir(ctx), args...)
	}
	return stdout.String() != "", nil
}

// ListRemoteBranchesContainingRef returns a slice of the remote branches
// which contains the given commit
func (g *Git) ListRemoteBranchesContainingRef(ctx context.Context, commit string) (map[string]bool, error) {
	branches, _, err := g.GetBranches(ctx, "-r", "--contains", commit)
	if err != nil {
		return nil, err
	}
	m := make(map[string]bool)
	for _, branch := range branches {
		m[branch] = true
	}
	return m, nil
}

// ListBranchesContainingRef returns a slice of the local branches
// which contains the given commit
func (g *Git) ListBranchesContainingRef(ctx context.Context, commit string) (map[string]bool, error) {
	branches, _, err := g.GetBranches(ctx, "--contains", commit)
	if err != nil {
		return nil, err
	}
	m := make(map[string]bool)
	for _, branch := range branches {
		m[branch] = true
	}
	return m, nil
}

// Grep searches for matching text and returns a list of lines from
// `git grep`.
func (g *Git) Grep(ctx context.Context, query string, pathSpecs []string, flags ...string) ([]string, error) {
	args := append([]string{"grep"}, flags...)
	if query != "" {
		args = append(args, query)
	}
	if len(pathSpecs) != 0 {
		args = append(args, "--")
		args = append(args, pathSpecs...)
	}
	// TODO(ianloic): handle patterns that start with "-"
	// TODO(ianloic): handle different pattern types (-i, -P, -E, etc)
	// TODO(ianloic): handle different response types (--full-name, -v, --name-only, etc)
	return g.runOutput(ctx, args...)
}

// HasUncommittedChanges checks whether the current branch contains
// any uncommitted changes.
func (g *Git) HasUncommittedChanges(ctx context.Context) (bool, error) {
	out, err := g.FilesWithUncommittedChanges(ctx)
	if err != nil {
		return false, err
	}
	return len(out) != 0, nil
}

// HasUntrackedFiles checks whether the current branch contains any
// untracked files.
func (g *Git) HasUntrackedFiles(ctx context.Context) (bool, error) {
	out, err := g.UntrackedFiles(ctx)
	if err != nil {
		return false, err
	}
	return len(out) != 0, nil
}

// Init initializes a new git repository.
func (g *Git) Init(ctx context.Context, path string, opts ...CloneOpt) error {
	// TODO(fxb/65012): Add default branch detection in jiri.
	args := []string{"init"}
	major, minor, err := g.Version(ctx)
	if err != nil {
		return err
	}
	if major >= 2 && minor >= 28 {
		args = append(args, "--initial-branch=main")
	}
	for _, opt := range opts {
		switch typedOpt := opt.(type) {
		case BareOpt:
			if typedOpt {
				args = append(args, "--bare")
			}
		}
	}
	args = append(args, path)
	return g.run(ctx, args...)
}

// IsFileCommitted tests whether the given file has been committed to
// the repository.
func (g *Git) IsFileCommitted(ctx context.Context, file string) bool {
	// Check if file is still in staging environment.
	if out, _ := g.runOutput(ctx, "status", "--porcelain", file); len(out) > 0 {
		return false
	}
	// Check if file is unknown to git.
	return g.run(ctx, "ls-files", file, "--error-unmatch") == nil
}

func (g *Git) ShortStatus(ctx context.Context) (string, error) {
	out, err := g.runOutput(ctx, "status", "-s")
	if err != nil {
		return "", err
	}
	return strings.Join(out, "\n"), nil
}

func (g *Git) CommitMsg(ctx context.Context, ref string) (string, error) {
	out, err := g.runOutput(ctx, "log", "-n", "1", "--format=format:%B", ref)
	if err != nil {
		return "", err
	}
	return strings.Join(out, "\n"), nil
}

// LatestCommitMessage returns the latest commit message on the
// current branch.
func (g *Git) LatestCommitMessage(ctx context.Context) (string, error) {
	out, err := g.runOutput(ctx, "log", "-n", "1", "--format=format:%B")
	if err != nil {
		return "", err
	}
	return strings.Join(out, "\n"), nil
}

// Log returns a list of commits on <branch> that are not on <base>,
// using the specified format.
func (g *Git) Log(ctx context.Context, branch, base, format string) ([][]string, error) {
	n, err := g.CountCommits(ctx, branch, base)
	if err != nil {
		return nil, err
	}
	result := [][]string{}
	for i := range n {
		skipArg := fmt.Sprintf("--skip=%d", i)
		formatArg := fmt.Sprintf("--format=%s", format)
		branchArg := fmt.Sprintf("%v..%v", base, branch)
		out, err := g.runOutput(ctx, "log", "-1", skipArg, formatArg, branchArg)
		if err != nil {
			return nil, err
		}
		result = append(result, out)
	}
	return result, nil
}

// Merge merges all commits from <branch> to the current branch. If
// <squash> is set, then all merged commits are squashed into a single
// commit.
func (g *Git) Merge(ctx context.Context, branch string, opts ...MergeOpt) error {
	args := []string{"merge"}
	squash := false
	strategy := ""
	resetOnFailure := true
	for _, opt := range opts {
		switch typedOpt := opt.(type) {
		case SquashOpt:
			squash = bool(typedOpt)
		case StrategyOpt:
			strategy = string(typedOpt)
		case ResetOnFailureOpt:
			resetOnFailure = bool(typedOpt)
		case FfOnlyOpt:
			args = append(args, "--ff-only")
		}
	}
	if squash {
		args = append(args, "--squash")
	} else {
		args = append(args, "--no-squash")
	}
	if strategy != "" {
		args = append(args, fmt.Sprintf("--strategy=%v", strategy))
	}
	args = append(args, branch)
	if out, err := g.runOutput(ctx, args...); err != nil {
		if resetOnFailure {
			if err2 := g.run(ctx, "reset", "--merge"); err2 != nil {
				return fmt.Errorf("%v\nCould not git reset while recovering from error: %v", err, err2)
			}
		}
		return fmt.Errorf("%v\n%v", err, strings.Join(out, "\n"))
	}
	return nil
}

// ModifiedFiles returns a slice of filenames that have changed
// between <baseBranch> and <currentBranch>.
func (g *Git) ModifiedFiles(ctx context.Context, baseBranch, currentBranch string) ([]string, error) {
	out, err := g.runOutput(ctx, "diff", "--name-only", baseBranch+".."+currentBranch)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Push pushes the given branch to the given remote.
func (g *Git) Push(ctx context.Context, remote, branch string, opts ...PushOpt) error {
	args := []string{"push"}
	force := false
	verify := true
	// TODO(youngseokyoon): consider making followTags option default to true, after verifying that
	// it works well for the madb repository.
	followTags := false
	for _, opt := range opts {
		switch typedOpt := opt.(type) {
		case ForceOpt:
			force = bool(typedOpt)
		case VerifyOpt:
			verify = bool(typedOpt)
		case FollowTagsOpt:
			followTags = bool(typedOpt)
		}
	}
	if force {
		args = append(args, "--force")
	}
	if verify {
		args = append(args, "--verify")
	} else {
		args = append(args, "--no-verify")
	}
	if followTags {
		args = append(args, "--follow-tags")
	}
	args = append(args, remote, branch)
	return g.run(ctx, args...)
}

// RebaseBranch rebases the given branch on the given upstream.
func (g *Git) RebaseBranch(ctx context.Context, branch, upstream string, opts ...RebaseOpt) error {
	args := []string{"rebase", "--keep-empty"}
	rebaseMerges := false
	for _, opt := range opts {
		switch typedOpt := opt.(type) {
		case RebaseMerges:
			rebaseMerges = bool(typedOpt)
		}
	}

	if rebaseMerges {
		args = append(args, "--rebase-merges")
	}
	args = append(args, upstream)
	if branch != "" {
		args = append(args, branch)
	}
	return g.run(ctx, args...)
}

// Rebase rebases to a particular upstream branch.
func (g *Git) Rebase(ctx context.Context, upstream string, opts ...RebaseOpt) error {
	return g.RebaseBranch(ctx, "", upstream, opts...)
}

// CherryPickAbort aborts an in-progress cherry-pick operation.
func (g *Git) CherryPickAbort(ctx context.Context) error {
	// First check if cherry-pick is in progress
	gitDir, err := g.AbsoluteGitDir(ctx)
	if err != nil {
		return err
	}
	path := "CHERRY_PICK_HEAD"
	if g.dir(ctx) != "" {
		path = filepath.Join(gitDir, path)
	}
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return nil // Not in progress return
		}
		return err
	}
	return g.run(ctx, "cherry-pick", "--abort")
}

// RebaseAbort aborts an in-progress rebase operation. It should
// only be used after invoking Rebase().
func (g *Git) RebaseAbort(ctx context.Context) error {
	// First check if rebase is in progress
	out, err := g.runOutput(ctx, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return err
	}
	if len(out) == 0 {
		// rebase is not in progress
		return nil
	}
	// rebase is in progress, abort.
	return g.run(ctx, "rebase", "--abort")
}

// Remove removes the given files.
func (g *Git) Remove(ctx context.Context, fileNames ...string) error {
	args := []string{"rm"}
	args = append(args, fileNames...)
	return g.run(ctx, args...)
}

func (g *Git) Config(ctx context.Context, configArgs ...string) error {
	args := []string{"config"}
	args = append(args, configArgs...)
	return g.run(ctx, args...)
}

func (g *Git) ConfigGetKey(ctx context.Context, key string) (string, error) {
	out, err := g.runOutput(ctx, "config", "--get", key)
	if err != nil {
		return "", err
	}
	if got, want := len(out), 1; got != want {
		log.Warningf(ctx, "wanted one config value, got %d values: %q", got, out)
	}
	return out[0], nil
}

// ConfigSetIfNeeded sets the config key to the given value if it is not already set to that value.
func (g *Git) ConfigSetIfNeeded(ctx context.Context, key, val string) error {
	currentVal, err := g.ConfigGetKey(ctx, key)
	if err == nil && currentVal == val {
		return nil
	}
	return g.Config(ctx, key, val)
}

// RemoteUrl gets the url of the remote with the given name.
func (g *Git) RemoteUrl(ctx context.Context, name string) (string, error) {
	configKey := fmt.Sprintf("remote.%s.url", name)
	out, err := g.runOutput(ctx, "config", "--get", configKey)
	if err != nil {
		return "", err
	}
	if got, want := len(out), 1; got != want {
		return "", fmt.Errorf("RemoteUrl: unexpected length of remotes %v: got %v, want %v", out, got, want)
	}
	return out[0], nil
}

// RemoveUntrackedFiles removes untracked files and directories.
func (g *Git) RemoveUntrackedFiles(ctx context.Context) error {
	return g.run(ctx, "clean", "-d", "-f")
}

// Repack runs a `git repack` with the given options.
func (g *Git) Repack(ctx context.Context, opts ...RepackOpt) error {
	args := []string{"repack"}
	for _, opt := range opts {
		switch typedOpt := opt.(type) {
		case RepackAllOpt:
			if typedOpt {
				args = append(args, "-a")
			}
		case RemoveRedundantOpt:
			if typedOpt {
				args = append(args, "-d")
			}
		}
	}
	return g.run(ctx, args...)
}

// Reset resets the current branch to the target, discarding any
// uncommitted changes.
func (g *Git) Reset(ctx context.Context, target string, opts ...ResetOpt) error {
	args := []string{"reset"}
	mode := "hard"
	for _, opt := range opts {
		switch typedOpt := opt.(type) {
		case ModeOpt:
			mode = string(typedOpt)
		}
	}
	args = append(args, fmt.Sprintf("--%v", mode), target, "--")
	return g.run(ctx, args...)
}

// SetRemoteUrl sets the url of the remote with given name to the given url.
func (g *Git) SetRemoteUrl(ctx context.Context, name, url string) error {
	return g.run(ctx, "remote", "set-url", name, url)
}

// SetRemoteHead sets the remote HEAD symref.
func (g *Git) SetRemoteHead(ctx context.Context) error {
	return g.run(ctx, "remote", "set-head", "origin", "-a")
}

// DeleteRemote deletes the named remote
func (g *Git) DeleteRemote(ctx context.Context, name string) error {
	return g.run(ctx, "remote", "rm", name)
}

// Stash attempts to stash any unsaved changes. It returns true if
// anything was actually stashed, otherwise false. An error is
// returned if the stash command fails.
func (g *Git) Stash(ctx context.Context) (bool, error) {
	oldSize, err := g.StashSize(ctx)
	if err != nil {
		return false, err
	}
	if err := g.run(ctx, "stash", "save"); err != nil {
		return false, err
	}
	newSize, err := g.StashSize(ctx)
	if err != nil {
		return false, err
	}
	return newSize > oldSize, nil
}

// StashSize returns the size of the stash stack.
func (g *Git) StashSize(ctx context.Context) (int, error) {
	out, err := g.runOutput(ctx, "stash", "list")
	if err != nil {
		return 0, err
	}
	// If output is empty, then stash is empty.
	if len(out) == 0 {
		return 0, nil
	}
	// Otherwise, stash size is the length of the output.
	return len(out), nil
}

// StashPop pops the stash into the current working tree.
func (g *Git) StashPop(ctx context.Context) error {
	return g.run(ctx, "stash", "pop")
}

// TopLevel returns the top level path of the current repository.
func (g *Git) TopLevel(ctx context.Context) (string, error) {
	// TODO(sadovsky): If g.rootDir is set, perhaps simply return that?
	out, err := g.runOutput(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return strings.Join(out, "\n"), nil
}

// TrackedFiles returns the list of files that are tracked.
func (g *Git) TrackedFiles(ctx context.Context) ([]string, error) {
	out, err := g.runOutput(ctx, "ls-files")
	if err != nil {
		return nil, err
	}
	return out, nil
}

// IsInIndex returns if the directory is being tracked in git.
// If more than one projects are returned for the directory, return false.
func (g *Git) IsInIndex(ctx context.Context, dir string) bool {
	out, err := g.runOutput(ctx, "ls-files", "--error-unmatch", "--", dir)
	if err != nil {
		return false
	}
	if len(out) != 1 {
		return false
	}
	return true
}

func (g *Git) Show(ctx context.Context, ref, file string) (string, error) {
	arg := ref
	arg = fmt.Sprintf("%s:%s", arg, file)
	out, err := g.runOutput(ctx, "show", arg)
	if err != nil {
		return "", err
	}
	return strings.Join(out, "\n"), nil
}

// GitDir returns the absolute git dir for the repository.
func (g *Git) AbsoluteGitDir(ctx context.Context) (string, error) {
	out, err := g.runOutput(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	if got, want := len(out), 1; got != want {
		return "", fmt.Errorf("unexpected length of %v: got %v, want %v", out, got, want)
	}
	return out[0], nil
}

// CommonGitDir returns the absolute common git dir for the repository.
// For a standard repository, this is the same as AbsoluteGitDir().
// For a Git worktree, this points to the parent repository's .git directory.
func (g *Git) CommonGitDir(ctx context.Context) (string, error) {
	out, err := g.runOutput(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	if got, want := len(out), 1; got != want {
		return "", fmt.Errorf("unexpected length of %v: got %v, want %v", out, got, want)
	}
	return out[0], nil
}

// UntrackedFiles returns the list of files that are not tracked.
func (g *Git) UntrackedFiles(ctx context.Context) ([]string, error) {
	out, err := g.runOutput(ctx, "ls-files", "--others", "--directory", "--no-empty-directory", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Version returns the major and minor git version.
func (g *Git) Version(ctx context.Context) (int, int, error) {
	out, err := g.runOutput(ctx, "version")
	if err != nil {
		return 0, 0, err
	}
	if got, want := len(out), 1; got != want {
		return 0, 0, fmt.Errorf("unexpected length of %v: got %v, want %v", out, got, want)
	}
	words := strings.Split(out[0], " ")
	if got, want := len(words), 3; got < want {
		return 0, 0, fmt.Errorf("unexpected length of %v: got %v, want at least %v", words, got, want)
	}
	version := strings.Split(words[2], ".")
	if got, want := len(version), 3; got < want {
		return 0, 0, fmt.Errorf("unexpected length of %v: got %v, want at least %v", version, got, want)
	}
	major, err := strconv.Atoi(version[0])
	if err != nil {
		return 0, 0, fmt.Errorf("failed parsing %q to integer", major)
	}
	minor, err := strconv.Atoi(version[1])
	if err != nil {
		return 0, 0, fmt.Errorf("failed parsing %q to integer", minor)
	}
	return major, minor, nil
}

func (g *Git) run(ctx context.Context, args ...string) error {
	var stdout, stderr bytes.Buffer
	if err := g.runGit(ctx, &stdout, &stderr, args...); err != nil {
		return Error(stdout.String(), stderr.String(), err, g.dir(ctx), args...)
	}
	return nil
}

func trimOutput(o string) []string {
	output := strings.TrimSpace(o)
	if len(output) == 0 {
		return nil
	}
	return strings.Split(output, "\n")
}

func (g *Git) runOutput(ctx context.Context, args ...string) ([]string, error) {
	var stdout, stderr bytes.Buffer
	if err := g.runGit(ctx, &stdout, &stderr, args...); err != nil {
		return nil, Error(stdout.String(), stderr.String(), err, g.dir(ctx), args...)
	}
	return trimOutput(stdout.String()), nil
}

var gitBin = sync.OnceValue(func() string {
	if p, err := exec.LookPath("git"); err == nil {
		return p
	}
	return "git"
})

func (g *Git) runGit(ctx context.Context, stdout, stderr io.Writer, args ...string) error {
	config := make(map[string]string)
	if g.userName != "" {
		config["user.name"] = g.userName
	}
	if g.userEmail != "" {
		config["user.email"] = g.userEmail
	}
	// Jiri handles installing all necessary dependencies. No project should
	// ever have submodules enabled, even if the user has submodule recursion or
	// fetch recursion enabled globally.
	config["submodule.recurse"] = "false"
	config["fetch.recurseSubmodules"] = "false"
	if checkout := jiri.CheckoutFromContext(ctx); checkout != nil && checkout.OffloadPackfiles {
		config["fetch.uriprotocols"] = "https"
	}

	var outbuf bytes.Buffer
	var errbuf bytes.Buffer
	dir := g.dir(ctx)
	command := osutil.CommandContext(ctx, gitBin(), args...)
	command.Dir = dir
	command.Stdin = os.Stdin
	command.Stdout = io.MultiWriter(stdout, &outbuf)
	command.Stderr = io.MultiWriter(stderr, &errbuf)
	env := envvar.MergeMaps(g.env, jiri.EnvVars(ctx))
	// Make sure not to apply config overrides for the "git config" command so
	// we read/write the actual configuration files instead of seeing the
	// overridden values.
	if len(args) == 0 || args[0] != "config" {
		env = envvar.MergeMaps(env, GitConfigEnvVars(config))
	}
	// If jiri is executed within a Git hook (e.g. pre-commit, post-checkout),
	// Git sets environment variables like GIT_DIR, GIT_WORK_TREE, and GIT_INDEX_FILE
	// pointing to the triggering repository. If we don't clear these, any
	// Git commands run by jiri in other repositories (as part of project updates)
	// will mistakenly operate on the triggering repository instead of their own.
	// We delete them to isolate the Git execution and let Git resolve paths
	// naturally from command.Dir.
	delete(env, "GIT_DIR")
	delete(env, "GIT_WORK_TREE")
	delete(env, "GIT_PREFIX")
	delete(env, "GIT_INDEX_FILE")
	// Disable git's advice notices that suggest trying different operations.
	// Such information isn't useful to show to users, since users aren't
	// running the commands directly.
	env["GIT_ADVICE"] = "0"
	command.Env = envvar.MapToSlice(env)
	log.Tracef(ctx, "Run: git %s (%s)", strings.Join(args, " "), dir)
	err := command.Run()
	exitCode := 0
	if err != nil {
		if exitError, ok := err.(*exec.ExitError); ok {
			exitCode = exitError.ExitCode()
		}
	}
	log.Tracef(ctx, "Finished: git %s (%s), \nstdout: %s\nstderr: %s\nexit code: %v\n", strings.Join(args, " "), dir, outbuf.String(), errbuf.String(), exitCode)
	return err
}

// GitConfigEnvVars converts a git config key-value mapping into corresponding
// environment variables to pass to git.
//
// See https://git-scm.com/docs/git-config#ENVIRONMENT
func GitConfigEnvVars(config map[string]string) map[string]string {
	var keys []string
	for k := range config {
		keys = append(keys, k)
	}
	// Sort to ensure determinism.
	sort.Strings(keys)

	env := map[string]string{
		"GIT_CONFIG_COUNT": fmt.Sprintf("%d", len(keys)),
	}
	for i, k := range keys {
		env[fmt.Sprintf("GIT_CONFIG_KEY_%d", i)] = k
		env[fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)] = config[k]
	}
	return env
}

// WorktreeAdd adds a git worktree at the given path.
func (g *Git) WorktreeAdd(ctx context.Context, path, revision string, opts ...WorktreeAddOpt) error {
	args := []string{"worktree", "add"}
	var force ForceOpt = false
	var detach DetachOpt = false
	for _, opt := range opts {
		switch typedOpt := opt.(type) {
		case ForceOpt:
			force = typedOpt
		case DetachOpt:
			detach = typedOpt
		}
	}
	if force {
		args = append(args, "--force")
	}
	if detach {
		args = append(args, "--detach")
	}
	args = append(args, path)
	if revision != "" {
		args = append(args, revision)
	}
	return g.run(ctx, args...)
}

// WorktreeRemove removes a git worktree at the given path.
func (g *Git) WorktreeRemove(ctx context.Context, path string, opts ...WorktreeRemoveOpt) error {
	args := []string{"worktree", "remove"}
	var force ForceOpt = false
	for _, opt := range opts {
		switch typedOpt := opt.(type) {
		case ForceOpt:
			force = typedOpt
		}
	}
	if force {
		args = append(args, "--force")
	}
	args = append(args, path)
	return g.run(ctx, args...)
}

// WorktreePrune prunes git worktree information.
func (g *Git) WorktreePrune(ctx context.Context) error {
	return g.run(ctx, "worktree", "prune")
}

// Clean runs git clean with the given options.
func (g *Git) Clean(ctx context.Context, excludes []string, opts ...CleanOpt) error {
	args := []string{"clean"}
	var force ForceOpt = false
	var dirs DirsOpt = false
	var ignored IgnoredOpt = false
	for _, opt := range opts {
		switch typedOpt := opt.(type) {
		case ForceOpt:
			force = typedOpt
		case DirsOpt:
			dirs = typedOpt
		case IgnoredOpt:
			ignored = typedOpt
		}
	}
	if force {
		args = append(args, "-f")
	}
	if dirs {
		args = append(args, "-d")
	}
	if ignored {
		args = append(args, "-x")
	}
	for _, exclude := range excludes {
		args = append(args, "-e", exclude)
	}
	return g.run(ctx, args...)
}
