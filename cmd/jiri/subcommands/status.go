// Copyright 2017 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"context"
	"flag"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/google/subcommands"
	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/color"
	"go.fuchsia.dev/jiri/gitutil"
	"go.fuchsia.dev/jiri/log"
	"go.fuchsia.dev/jiri/project"
)

type statusCmd struct {
	cmdBase

	changes        bool
	checkHead      bool
	branch         string
	commits        bool
	deleted        bool
	rebaseFailures uint32
}

func (c *statusCmd) Name() string     { return "status" }
func (c *statusCmd) Synopsis() string { return "Prints status of all the projects" }
func (c *statusCmd) Usage() string {
	return `Prints status for the the projects. It runs git status -s across all the projects
and prints it if there are some changes. It also shows status if the project is on
a rev other then the one according to manifest(Named as JIRI_HEAD in git)

Usage:
  jiri status [flags]
`
}

func (c *statusCmd) SetFlags(f *flag.FlagSet) {
	f.BoolVar(&c.changes, "changes", true, "Display projects with tracked or un-tracked changes.")
	f.BoolVar(&c.checkHead, "check-head", true, "Display projects that are not on HEAD/pinned revisions.")
	f.BoolVar(&c.commits, "commits", true, "Display commits not merged with remote. This only works when project is on a local branch.")
	f.StringVar(&c.branch, "branch", "", "Display all projects only on this branch along with their status.")
	f.BoolVar(&c.deleted, "deleted", false, "List all deleted projects. Other flags would be ignored.")
	f.BoolVar(&c.deleted, "d", false, "Same as -deleted.")
}

func (c *statusCmd) Execute(ctx context.Context, f *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	return executeWrapper(ctx, c.run, c.topLevelFlags, f.Args())
}

func colorFormatGitLog(ctx context.Context, log string) string {
	strs := strings.SplitN(log, " ", 2)
	strs[0] = color.FromContext(ctx).Green(strs[0])
	return strings.Join(strs, " ")
}

func colorFormatGitiStatusLog(ctx context.Context, log string) string {
	strs := strings.SplitN(log, " ", 2)
	strs[0] = color.FromContext(ctx).Red(strs[0])
	return strings.Join(strs, " ")
}

func (c *statusCmd) run(ctx context.Context, args []string) error {
	checkout := jiri.CheckoutFromContext(ctx)
	localProjects, err := project.LocalProjects(ctx, project.FastScan)
	if err != nil {
		return err
	}
	remoteProjects, _, _, err := project.LoadManifestFile(ctx, checkout.JiriManifestFile(), localProjects, nil)
	if err != nil {
		return err
	}
	cwd := checkout.Cwd
	if c.deleted {
		for key, localProject := range localProjects {
			if _, remoteOk := remoteProjects[key]; !remoteOk {
				relativePath, err := filepath.Rel(cwd, localProject.Path)
				if err != nil {
					return err
				}
				fmt.Fprintf(jiri.Stdout(ctx), "Name: '%s', Path: '%s'\n", color.FromContext(ctx).Red(localProject.Name), color.FromContext(ctx).Red(relativePath))
			}
			continue
		}
		return nil
	}
	states, err := project.GetProjectStates(ctx, localProjects, false)
	if err != nil {
		return err
	}
	var keys project.ProjectKeys
	for key := range localProjects {
		keys = append(keys, key)
	}
	sort.Sort(keys)
	deletedProjects := 0
	for _, key := range keys {
		localProject := localProjects[key]
		remoteProject, foundRemote := remoteProjects[key]
		if !foundRemote {
			deletedProjects++
			continue
		}
		state, ok := states[key]
		if !ok {
			// this should not happen
			panic(fmt.Sprintf("State not found for project %q", localProject.Name))
		}
		if c.branch != "" && (c.branch != state.CurrentBranch.Name) {
			continue
		}
		relativePath, err := filepath.Rel(cwd, localProject.Path)
		if err != nil {
			return err
		}
		errorMsg := fmt.Sprintf("getting status for project %s(%s)", localProject.Name, relativePath)
		changes, headRev, extraCommits, err := c.getStatus(ctx, localProject, remoteProject, state.CurrentBranch)
		if err != nil {
			log.Errorf(ctx, "%s :%s\n\n", errorMsg, err)
			jiri.IncrementFailures(ctx)
			continue
		}
		revisionMessage := ""
		git := gitutil.New(ctx, gitutil.RootDirOpt(state.Project.Path))
		currentLog, err := git.OneLineLog(ctx, state.CurrentBranch.Revision)
		if err != nil {
			log.Errorf(ctx, "%s :%s\n\n", errorMsg, err)
			jiri.IncrementFailures(ctx)
			continue
		}
		currentLog = colorFormatGitLog(ctx, currentLog)
		if c.checkHead {
			if headRev != state.CurrentBranch.Revision {
				headLog, err := git.OneLineLog(ctx, headRev)
				if err != nil {
					log.Errorf(ctx, "%s :%s\n\n", errorMsg, err)
					jiri.IncrementFailures(ctx)
					continue
				}
				headLog = colorFormatGitLog(ctx, headLog)
				revisionMessage = fmt.Sprintf("\n%s: %s", color.FromContext(ctx).Yellow("JIRI_HEAD"), headLog)
				revisionMessage = fmt.Sprintf("%s\n%s: %s", revisionMessage, color.FromContext(ctx).Yellow("Current Revision"), currentLog)
			}
		}
		if c.branch != "" || changes != "" || revisionMessage != "" ||
			len(extraCommits) != 0 {
			fmt.Fprintf(jiri.Stdout(ctx), "%s: %s", color.FromContext(ctx).Yellow(relativePath), revisionMessage)
			fmt.Fprintln(jiri.Stdout(ctx))
			branch := state.CurrentBranch.Name
			if branch == "" {
				branch = fmt.Sprintf("DETACHED-HEAD(%s)", currentLog)
			}
			fmt.Fprintf(jiri.Stdout(ctx), "%s: %s\n", color.FromContext(ctx).Yellow("Branch"), branch)
			if len(extraCommits) != 0 {
				fmt.Fprintf(jiri.Stdout(ctx), "%s: %d commit(s) not merged to remote\n", color.FromContext(ctx).Yellow("Commits"), len(extraCommits))
				for _, commitLog := range extraCommits {
					fmt.Fprintln(jiri.Stdout(ctx), colorFormatGitLog(ctx, commitLog))
				}
			}
			if changes != "" {
				changesArr := strings.Split(changes, "\n")
				for _, change := range changesArr {
					fmt.Fprintln(jiri.Stdout(ctx), colorFormatGitiStatusLog(ctx, change))
				}
			}
			fmt.Fprintln(jiri.Stdout(ctx))
		}

	}
	if deletedProjects != 0 {
		log.Warningf(ctx, "Found %d deleted project(s), run with -d flag to list them.\n\n", deletedProjects)
	}
	if jiri.Failures(ctx) != 0 {
		return fmt.Errorf("completed with non-fatal errors")
	}
	return nil
}

func (c *statusCmd) getStatus(ctx context.Context, local project.Project, remote project.Project, currentBranch project.BranchState) (string, string, []string, error) {
	var extraCommits []string
	headRev := ""
	changes := ""
	scm := gitutil.New(ctx, gitutil.RootDirOpt(local.Path))
	var err error
	if c.changes {
		changes, err = scm.ShortStatus(ctx)
		if err != nil {
			return "", "", nil, err
		}
	}
	if c.checkHead && remote.Name != "" {
		// try getting JIRI_HEAD first
		if r, err := scm.CurrentRevisionForRef(ctx, "JIRI_HEAD"); err == nil {
			headRev = r
		} else {
			headRev, err = project.GetHeadRevision(remote)
			if err != nil {
				return "", "", nil, err
			}
			if r, err := scm.CurrentRevisionForRef(ctx, headRev); err != nil {
				return "", "", nil, fmt.Errorf("Cannot find revision for ref %q for project %q: %s", headRev, local.Name, err)
			} else {
				headRev = r
			}
		}
	}

	if currentBranch.Name != "" && c.commits {
		remoteBranch := "remotes/origin/" + remote.RemoteBranch
		if currentBranch.Tracking != nil {
			remoteBranch = currentBranch.Tracking.Name
		}
		commits, err := scm.ExtraCommits(ctx, currentBranch.Name, remoteBranch)
		if err != nil {
			return "", "", nil, err
		}
		for _, commit := range commits {
			log, err := scm.OneLineLog(ctx, commit)
			if err != nil {
				return "", "", nil, err
			}
			extraCommits = append(extraCommits, log)

		}

	}
	return changes, headRev, extraCommits, nil
}
