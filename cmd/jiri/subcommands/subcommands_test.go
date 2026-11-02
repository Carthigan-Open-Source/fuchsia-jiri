// Copyright 2024 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package subcommands

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/subcommands"
	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cmdline"
	"go.fuchsia.dev/jiri/jiritest"
)

func TestMain(m *testing.M) {
	jiritest.IsolateGitEnv()
	m.Run()
}

func TestErrToExitStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want subcommands.ExitStatus
	}{
		{
			name: "no error",
			want: 0,
		},
		{
			name: "generic error",
			err:  fmt.Errorf("foo"),
			want: 1,
		},
		{
			name: "exit status error",
			err:  cmdline.ErrExitCode(42),
			want: 42,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := errToExitStatus(context.Background(), tc.err)
			if got != tc.want {
				t.Errorf("Wrong exit code %d, wanted %d", got, tc.want)
			}
		})
	}
}

func TestErrToExitStatusSilentWhenCanceled(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer
	ctx, cancel := context.WithCancel(cmdline.AddEnvToContext(t.Context(), &cmdline.Env{Stderr: &stderr}))
	cancel()
	if got, want := errToExitStatus(ctx, context.Canceled), subcommands.ExitFailure; got != want {
		t.Errorf("errToExitStatus() = %d, want %d", got, want)
	}
	if stderr.Len() != 0 {
		t.Errorf("errToExitStatus() printed %q, want nothing", stderr.String())
	}
}

func setupDelegatedTestEnv(t *testing.T, subcmd, destination string) (string, string) {
	t.Helper()
	tmpDir := t.TempDir()
	jiriRootDir := filepath.Join(tmpDir, jiri.RootMetaDir)
	if err := os.Mkdir(jiriRootDir, 0755); err != nil {
		t.Fatal(err)
	}

	configContent := fmt.Sprintf(`<config>
  <delegated_commands>
    <command name="%s" destination="%s"/>
  </delegated_commands>
</config>`, subcmd, destination)

	if err := os.WriteFile(filepath.Join(jiriRootDir, jiri.ConfigFile), []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}
	return tmpDir, jiriRootDir
}

func TestDelegatedSubcommandExecution(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "args.log")
	scriptPath := filepath.Join(t.TempDir(), "target.sh")
	scriptContent := fmt.Sprintf(`#!/bin/sh
for arg in "$@"; do
  echo "$arg" >> %s
done
exit 0
`, logFile)
	if err := os.WriteFile(scriptPath, []byte(scriptContent), 0755); err != nil {
		t.Fatal(err)
	}

	tmpDir, _ := setupDelegatedTestEnv(t, "update", scriptPath)

	origExit := osExit
	defer func() { osExit = origExit }()

	var exitCode int
	var exited bool
	osExit = func(code int) {
		exitCode = code
		exited = true
	}

	cdr, err := NewCommander([]string{"--root=" + tmpDir, "update", "arg1", "--flag=val"})
	if err != nil {
		t.Fatalf("NewCommander failed: %v", err)
	}
	if cdr != nil {
		t.Errorf("expected cdr to be nil on interception, got %v", cdr)
	}
	if !exited {
		t.Fatal("expected osExit to be called")
	}
	if exitCode != 0 {
		t.Errorf("expected exit code 0, got %d", exitCode)
	}

	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("could not read log file: %v", err)
	}
	gotArgs := strings.Split(strings.TrimSpace(string(data)), "\n")
	wantArgs := []string{"arg1", "--flag=val"}
	if len(gotArgs) != len(wantArgs) {
		t.Fatalf("got args %v, want %v", gotArgs, wantArgs)
	}
	for i := range wantArgs {
		if gotArgs[i] != wantArgs[i] {
			t.Errorf("arg[%d]: got %q, want %q", i, gotArgs[i], wantArgs[i])
		}
	}
}

func TestDelegatedSubcommandCompoundDestination(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "args.log")
	scriptPath := filepath.Join(t.TempDir(), "target.sh")
	scriptContent := fmt.Sprintf(`#!/bin/sh
for arg in "$@"; do
  echo "$arg" >> %s
done
exit 0
`, logFile)
	if err := os.WriteFile(scriptPath, []byte(scriptContent), 0755); err != nil {
		t.Fatal(err)
	}

	destination := scriptPath + " sync --sub-arg"
	tmpDir, _ := setupDelegatedTestEnv(t, "update", destination)

	origExit := osExit
	defer func() { osExit = origExit }()

	var exitCode int
	var exited bool
	osExit = func(code int) {
		exitCode = code
		exited = true
	}

	cdr, err := NewCommander([]string{"--root=" + tmpDir, "update", "forwarded"})
	if err != nil {
		t.Fatalf("NewCommander failed: %v", err)
	}
	if cdr != nil {
		t.Errorf("expected cdr to be nil, got %v", cdr)
	}
	if !exited || exitCode != 0 {
		t.Fatalf("exited=%t, exitCode=%d, want true, 0", exited, exitCode)
	}

	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("could not read log file: %v", err)
	}
	gotArgs := strings.Split(strings.TrimSpace(string(data)), "\n")
	wantArgs := []string{"sync", "--sub-arg", "forwarded"}
	if len(gotArgs) != len(wantArgs) {
		t.Fatalf("got args %v, want %v", gotArgs, wantArgs)
	}
	for i := range wantArgs {
		if gotArgs[i] != wantArgs[i] {
			t.Errorf("arg[%d]: got %q, want %q", i, gotArgs[i], wantArgs[i])
		}
	}
}

func TestDelegatedSubcommandExitCodePropagation(t *testing.T) {
	scriptPath := filepath.Join(t.TempDir(), "fail.sh")
	scriptContent := `#!/bin/sh
exit 42
`
	if err := os.WriteFile(scriptPath, []byte(scriptContent), 0755); err != nil {
		t.Fatal(err)
	}

	tmpDir, _ := setupDelegatedTestEnv(t, "update", scriptPath)

	origExit := osExit
	defer func() { osExit = origExit }()

	var exitCode int
	var exited bool
	osExit = func(code int) {
		exitCode = code
		exited = true
	}

	_, _ = NewCommander([]string{"--root=" + tmpDir, "update"})
	if !exited {
		t.Fatal("expected osExit to be called")
	}
	if exitCode != 42 {
		t.Errorf("expected propagated exit code 42, got %d", exitCode)
	}
}

func TestDelegatedSubcommandMissingBinary(t *testing.T) {
	tmpDir, _ := setupDelegatedTestEnv(t, "update", "/nonexistent/binary/path")

	origExit := osExit
	defer func() { osExit = origExit }()

	var exitCode int
	var exited bool
	osExit = func(code int) {
		exitCode = code
		exited = true
	}

	cdr, err := NewCommander([]string{"--root=" + tmpDir, "update"})
	if !exited {
		t.Fatal("expected osExit to be called for missing binary")
	}
	if exitCode != 1 {
		t.Errorf("expected exit code 1 for missing binary, got %d", exitCode)
	}
	if cdr != nil {
		t.Errorf("expected cdr to be nil (not falling back), got %v", cdr)
	}
	_ = err
}

func TestDelegatedSubcommandBypassNoDelegateFlag(t *testing.T) {
	scriptPath := filepath.Join(t.TempDir(), "dummy.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}

	tmpDir, _ := setupDelegatedTestEnv(t, "update", scriptPath)

	origExit := osExit
	defer func() { osExit = origExit }()

	var exited bool
	osExit = func(code int) {
		exited = true
	}

	cdr, err := NewCommander([]string{"--root=" + tmpDir, "--no-delegate-subcommands", "update"})
	if err != nil {
		t.Fatalf("NewCommander failed: %v", err)
	}
	if exited {
		t.Fatal("osExit should not be called when --no-delegate-subcommands is passed")
	}
	if cdr == nil {
		t.Fatal("expected non-nil commander when bypassed")
	}
}

func TestDelegatedSubcommandBypassEnvVar(t *testing.T) {
	scriptPath := filepath.Join(t.TempDir(), "dummy.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}

	tmpDir, _ := setupDelegatedTestEnv(t, "update", scriptPath)

	origExit := osExit
	defer func() { osExit = origExit }()

	var exited bool
	osExit = func(code int) {
		exited = true
	}

	t.Setenv(jiri.NoDelegateSubcommandsEnv, "1")

	cdr, err := NewCommander([]string{"--root=" + tmpDir, "update"})
	if err != nil {
		t.Fatalf("NewCommander failed: %v", err)
	}
	if exited {
		t.Fatal("osExit should not be called when JIRI_NO_DELEGATE_SUBCOMMANDS is set")
	}
	if cdr == nil {
		t.Fatal("expected non-nil commander when bypassed")
	}
}

func TestDelegatedSubcommandNonDelegatedCommand(t *testing.T) {
	scriptPath := filepath.Join(t.TempDir(), "dummy.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}

	tmpDir, _ := setupDelegatedTestEnv(t, "update", scriptPath)

	origExit := osExit
	defer func() { osExit = origExit }()

	var exited bool
	osExit = func(code int) {
		exited = true
	}

	cdr, err := NewCommander([]string{"--root=" + tmpDir, "version"})
	if err != nil {
		t.Fatalf("NewCommander failed: %v", err)
	}
	if exited {
		t.Fatal("osExit should not be called for non-delegated command")
	}
	if cdr == nil {
		t.Fatal("expected non-nil commander")
	}
}
