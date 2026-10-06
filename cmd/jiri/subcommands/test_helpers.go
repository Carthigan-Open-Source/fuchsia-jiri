// Copyright 2016 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

// This file contains helper functions related to running shell commands in tests.

import (
	"context"
	"strings"

	"go.fuchsia.dev/jiri"
)

func collectStdio(ctx context.Context, args []string, f func(context.Context, []string) error) (string, string, error) {
	var stdout, stderr strings.Builder
	ctx = jiri.WithX(ctx, jiri.FromContext(ctx).Clone(jiri.ContextOpts{
		Stdout: &stdout,
		Stderr: &stderr,
	}))
	err := f(ctx, args)
	return stdout.String(), stderr.String(), err
}
