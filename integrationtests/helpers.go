// Copyright 2024 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package integrationtests

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/google/subcommands"
	"go.fuchsia.dev/jiri"
	jirisubcommands "go.fuchsia.dev/jiri/cmd/jiri/subcommands"
	"go.fuchsia.dev/jiri/cmdline"
	"go.fuchsia.dev/jiri/envvar"
	"go.fuchsia.dev/jiri/gitutil"
	"go.fuchsia.dev/jiri/jiritest/xtest"
	"go.fuchsia.dev/jiri/project"
)

func runJiri(t *testing.T, root, cwd string, args ...string) (string, string, error) {
	t.Helper()

	finalArgs := slices.Clone(args)

	if len(args) > 0 {
		var subcommand string
		subcommandIdx := -1
		hasAttempts := false
		for i, arg := range args {
			if arg == "-attempts" || strings.HasPrefix(arg, "-attempts=") {
				hasAttempts = true
			}
			// Skip over global flags.
			if subcommand == "" && !strings.HasPrefix(arg, "-") {
				subcommand = arg
				subcommandIdx = i
			}
		}
		if !hasAttempts {
			switch subcommand {
			case "update", "run-hooks", "fetch-packages":
				// Don't do retries with backoff. They make tests slower and
				// aren't necessary since tests should be hermetic and
				// deterministic.
				finalArgs = slices.Insert(finalArgs, subcommandIdx+1, "-attempts", "1")
			}
		}
	}

	if cwd == "" {
		cwd = root
	}
	var stdout, stderr bytes.Buffer
	vars := envvar.SliceToMap(os.Environ())
	vars[jiri.PreservePathEnv] = "true"
	env := &cmdline.Env{
		Stdout:     &stdout,
		Stderr:     &stderr,
		Vars:       vars,
		WorkingDir: cwd,
	}
	if root != "" {
		finalArgs = append([]string{"--root", root}, finalArgs...)
	}
	commander, err := jirisubcommands.NewCommander(finalArgs)
	if err != nil {
		return "", "", err
	}
	retcode := cmdline.Main(env, commander)
	if retcode != subcommands.ExitSuccess {
		return stdout.String(), stderr.String(), fmt.Errorf("%q failed:\n%s",
			strings.Join(append([]string{"jiri"}, finalArgs...), " "),
			stderr.String(),
		)
	}
	return stdout.String(), stderr.String(), nil
}

// jiriInit returns a function that can be called to run jiri commands.
//
// For example:
//
//	jiri := jiriInit(t, root)
//	stdout := jiri("update", "-gc")
func jiriInit(t *testing.T, root string, initArgs ...string) func(args ...string) string {
	t.Helper()

	run := func(args ...string) string {
		t.Helper()
		stdout, _, err := runJiri(t, root, root, args...)
		if err != nil {
			t.Fatal(err)
		}
		return stdout
	}

	initArgs = append([]string{"init", "-analytics-opt=false"}, initArgs...)
	initArgs = append(initArgs, root)
	run(initArgs...)
	xtest.EnsureCIPDBinary(t, filepath.Join(root, jiri.RootMetaDir, "bin", "cipd"))

	return run
}

func jiriRunInDir(t *testing.T, root, cwd string, args ...string) string {
	t.Helper()
	stdout, _, err := runJiri(t, root, cwd, args...)
	if err != nil {
		t.Fatal(err)
	}
	return stdout
}

func jiriMustFail(t *testing.T, root string, args ...string) string {
	t.Helper()
	return jiriMustFailInDir(t, root, root, args...)
}

func jiriMustFailInDir(t *testing.T, root, cwd string, args ...string) string {
	t.Helper()
	stdout, stderr, err := runJiri(t, root, cwd, args...)
	if err == nil {
		t.Fatalf("expected %q to fail, but it succeeded with stdout:\n%s", strings.Join(args, " "), stdout)
	}
	if stderr != "" {
		return stderr
	}
	return stdout
}

func runSubprocess(t *testing.T, dir string, args ...string) string {
	t.Helper()

	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = os.Environ()
	gitConfig := map[string]string{
		"init.defaultbranch": "main",
	}
	for k, v := range gitutil.GitConfigEnvVars(gitConfig) {
		cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", k, v))
	}
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		cmdline := strings.Join(args, " ")
		msg := stderr.String()
		if msg == "" && stdout.String() != "" {
			msg = stdout.String()
		}
		t.Fatalf("%q failed: %s\n%s", cmdline, err, msg)
	}
	return string(stdout.Bytes())
}

func writeFile(t *testing.T, path string, contents string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func fileExists(t *testing.T, path string) bool {
	t.Helper()

	if _, err := os.Stat(path); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return false
	}
	return true
}

func writeRepoFiles(t *testing.T, dir string, files map[string]any) {
	t.Helper()

	for path, contents := range files {
		var s string
		switch x := contents.(type) {
		case []byte:
			s = string(x)
		case string:
			s = x
		case project.Manifest:
			b, err := x.ToBytes()
			if err != nil {
				t.Fatal(err)
			}
			s = string(b)
		default:
			t.Fatalf("Invalid type for git repo file %s", path)
		}

		writeFile(t, filepath.Join(dir, path), s)
	}
}

func setupGitRepo(t *testing.T, dir string, files map[string]any) {
	t.Helper()

	runSubprocess(t, dir, "git", "init")
	writeRepoFiles(t, dir, files)
	runSubprocess(t, dir, "git", "add", ".")
	runSubprocess(t, dir, "git", "commit", "-m", "Initial commit")
}

func updateGitRepo(t *testing.T, dir string, files map[string]any) {
	t.Helper()

	writeRepoFiles(t, dir, files)
	runSubprocess(t, dir, "git", "add", ".")
	runSubprocess(t, dir, "git", "commit", "-m", "Update commit")
}

func listDirRecursive(t *testing.T, dir string) []string {
	t.Helper()

	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// Ignore hidden files.
		if strings.HasPrefix(d.Name(), ".") {
			if d.Type().IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type().IsDir() {
			return nil
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		files = append(files, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(files)
	return files
}

// checkDirContents asserts that the given `dir` contains the given `files`,
// including files in subdirectories.
func checkDirContents(t *testing.T, dir string, files []string) {
	t.Helper()

	got := listDirRecursive(t, dir)
	if diff := cmp.Diff(files, got, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
		t.Errorf("Wrong directory contents (-want +got):\n%s", diff)
	}
}

func currentRevision(t *testing.T, dir string) string {
	t.Helper()

	stdout := runSubprocess(t, dir, "git", "rev-parse", "HEAD")
	return strings.TrimSpace(stdout)
}
