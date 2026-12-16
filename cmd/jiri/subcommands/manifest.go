// Copyright 2018 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"strings"
	"text/template"

	"github.com/google/subcommands"
	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/project"
)

// manifestCmd defines the command-line flags for the manifest command.
type manifestCmd struct {
	cmdBase

	// ElementName is a flag specifying the name= of the <import> or <project>
	// to search for in the manifest file.
	ElementName string

	// Template is a string template from pkg/text/template specifying which
	// fields to display.
	// The invoker of Jiri is expected to form this template
	// themselves.
	Template string
}

func (c *manifestCmd) Name() string { return "manifest" }
func (c *manifestCmd) Synopsis() string {
	return "Reads information from a manifest file"
}
func (c *manifestCmd) Usage() string {
	return `Reads <import>, <project> or <package> information from a manifest file.
A template matching the schema defined in pkg/text/template is used to fill
in the requested information.

Some examples:

Read project's 'remote' attribute:
manifest -element=$PROJECT_NAME -template="{{.Remote}}"

Read import's 'path' attribute:
manifest -element=$IMPORT_NAME -template="{{.Path}}"

Read packages's 'version' attribute:
manifest -element=$PACKAGE_NAME -template="{{.Version}}"

Usage:
  jiri manifest [flags] <manifest>

<manifest> is the manifest file.
`
}

func (c *manifestCmd) SetFlags(f *flag.FlagSet) {
	f.StringVar(&c.ElementName, "element", "", "Name of the <project>, <import> or <package>.")
	f.StringVar(&c.Template, "template", "", "The template for the fields to display.")
}

func (c *manifestCmd) Execute(ctx context.Context, f *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	return executeWrapper(ctx, c.run, c.topLevelFlags, f.Args())
}

func (c *manifestCmd) run(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return jiri.UsageErrorf(ctx, "Wrong number of args")
	}
	manifestPath := args[0]

	if c.ElementName == "" {
		return errors.New("-element is required")
	}
	if c.Template == "" {
		return errors.New("-template is required")
	}

	// Create the template to fill in.
	tmpl, err := template.New("").Parse(c.Template)
	if err != nil {
		return fmt.Errorf("failed to parse -template: %s", err)
	}

	return c.readManifest(ctx, manifestPath, tmpl)
}

func (c *manifestCmd) readManifest(ctx context.Context, manifestPath string, tmpl *template.Template) error {
	manifest, err := project.ManifestFromFile(ctx, manifestPath)
	if err != nil {
		return err
	}

	elementName := strings.ToLower(c.ElementName)

	// Check if any <project> elements match the given element name.
	for _, project := range manifest.Projects {
		if strings.ToLower(project.Name) == elementName {
			return tmpl.Execute(jiri.Stdout(ctx), &project)
		}
	}

	// Check if any <import> elements match the given element name.
	for _, imprt := range manifest.Imports {
		if strings.ToLower(imprt.Name) == elementName {
			if imprt.RevisionFrom != "" {
				source, err := project.ManifestFromFile(ctx, filepath.Join(filepath.Dir(manifestPath), imprt.RevisionFrom))
				if err != nil {
					return err
				}
				if err := imprt.ResolveRevisionFrom(source); err != nil {
					return fmt.Errorf("%s: %w", manifestPath, err)
				}
			}
			return tmpl.Execute(jiri.Stdout(ctx), &imprt)
		}
	}

	// Check if any <package> elements match the given element name.
	for _, pkg := range manifest.Packages {
		if strings.ToLower(pkg.Name) == elementName {
			return tmpl.Execute(jiri.Stdout(ctx), &pkg)
		}
	}

	// Found nothing.
	return fmt.Errorf("found no project/import/package named %s", c.ElementName)
}
