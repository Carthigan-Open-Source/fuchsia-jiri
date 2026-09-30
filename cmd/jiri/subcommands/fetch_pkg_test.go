// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"bytes"
	"context"
	"flag"
	"path/filepath"
	"testing"

	"github.com/google/subcommands"
	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cmdline"
)

func TestFetchPackage(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	cmd := &fetchPkgCmd{
		cmdBase: cmdBase{
			topLevelFlags: jiri.TopLevelFlags{Root: rootDir},
		},
	}

	runExecute := func(args []string) (subcommands.ExitStatus, string, string) {
		var stdout, stderr bytes.Buffer
		env := &cmdline.Env{
			Stdout: &stdout,
			Stderr: &stderr,
		}
		ctx := cmdline.AddEnvToContext(context.Background(), env)
		fs := flag.NewFlagSet("fetch-package", flag.ContinueOnError)
		cmd.SetFlags(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatalf("fs.Parse(%v) failed: %v", args, err)
		}
		status := cmd.Execute(ctx, fs)
		return status, stdout.String(), stderr.String()
	}

	t.Run("no args fails", func(t *testing.T) {
		status, _, stderr := runExecute(nil)
		if status == subcommands.ExitSuccess {
			t.Fatalf("expected non-zero exit status when no arguments are passed, got %v", status)
		}
		if stderr == "" {
			t.Errorf("expected error message on stderr when no arguments are passed")
		}
	})

	t.Run("empty arg fails", func(t *testing.T) {
		status, _, _ := runExecute([]string{""})
		if status == subcommands.ExitSuccess {
			t.Fatalf("expected non-zero exit status for empty path argument, got %v", status)
		}
	})

	t.Run("non-prebuilt path fails", func(t *testing.T) {
		invalid := [][]string{
			{"tools/devshell/jq.fx"},
			{"//tools/devshell/jq.fx"},
			{"prebuilt/../tools/devshell/jq.fx"},
			{"prebuilts/third_party/jq/linux-x64/bin/jq"},
			{filepath.Join(rootDir, "tools", "devshell", "jq.fx")},
			{"/tmp/outside/prebuilt/jq"},
		}
		for _, args := range invalid {
			status, _, _ := runExecute(args)
			if status == subcommands.ExitSuccess {
				t.Errorf("Execute(%v) succeeded, expected failure", args)
			}
		}
	})

	t.Run("single and multiple valid prebuilt paths succeed", func(t *testing.T) {
		valid := [][]string{
			{"prebuilt/third_party/jq/linux-x64/bin/jq"},
			{"//prebuilt/third_party/jq/linux-x64/bin/jq"},
			{filepath.Join(rootDir, "prebuilt", "third_party", "jq", "linux-x64", "bin", "jq")},
			{
				"prebuilt/third_party/jq/linux-x64/bin/jq",
				"//prebuilt/third_party/shac/linux-x64/shac",
				filepath.Join(rootDir, "prebuilt", "third_party", "python3", "linux-x64", "bin", "python3"),
			},
		}
		for _, args := range valid {
			status, stdout, stderr := runExecute(args)
			if status != subcommands.ExitSuccess {
				t.Errorf("Execute(%v) returned status %v (stderr=%q), want ExitSuccess", args, status, stderr)
			}
			if stdout != "" || stderr != "" {
				t.Errorf("Execute(%v) produced unexpected output: stdout=%q stderr=%q", args, stdout, stderr)
			}
		}
	})
}
