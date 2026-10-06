// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package osutil

import (
	"bufio"
	"context"
	"errors"
	"os/exec"
	"runtime"
	"testing"
)

func TestCommandContextInterrupts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.Interrupt isn't supported on Windows")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// The script exits with a distinctive code only if it receives SIGINT; a
	// SIGKILL would end it without running the trap.
	cmd := CommandContext(ctx, "sh", "-c", `trap 'exit 3' INT; echo ready; while :; do sleep 0.1; done`)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Wait for the trap to be installed before canceling.
	if _, err := bufio.NewReader(stdout).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	cancel()

	err = cmd.Wait()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("Wait() = %s, want an *exec.ExitError", err)
	}
	if got := exitErr.ExitCode(); got != 3 {
		t.Errorf("exit code = %d, want 3 (from the SIGINT trap)", got)
	}
}
