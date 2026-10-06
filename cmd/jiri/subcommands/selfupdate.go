// Copyright 2017 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"context"
	"flag"
	"fmt"

	"github.com/google/subcommands"
	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/selfupdate"
)

type selfUpdateCmd struct {
	cmdBase
}

func (c *selfUpdateCmd) Name() string     { return "selfupdate" }
func (c *selfUpdateCmd) Synopsis() string { return "Update jiri tool" }
func (c *selfUpdateCmd) Usage() string {
	return `Updates jiri tool and replaces current one with the latest

Usage:
  jiri selfupdate
`
}

func (c *selfUpdateCmd) SetFlags(f *flag.FlagSet) {}

func (c *selfUpdateCmd) Execute(ctx context.Context, f *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	return executeWithoutRootWrapper(ctx, c.run, c.topLevelFlags, f.Args())
}

func (c *selfUpdateCmd) run(jirix *jiri.X, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("unexpected number of arguments")
	}

	if err := selfupdate.Update(jiri.WithX(context.TODO(), jirix), true); err != nil {
		return fmt.Errorf("Update failed: %s", err)
	}
	fmt.Println("Tool updated.")
	return nil
}
