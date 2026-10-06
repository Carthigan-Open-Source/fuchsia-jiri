// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package osutil

import (
	"context"
	"os"
	"os/exec"
	"runtime"
)

// CommandContext is like exec.CommandContext, except that when ctx is done it
// interrupts the process rather than killing it. Tools like git clean up lock
// files (e.g. .git/index.lock) when interrupted, but leave them behind when
// killed, which breaks later commands in the same repository.
//
// Unlike exec.CommandContext, there's no fallback to killing the process if it
// ignores the interrupt. Callers can opt into one by setting
// exec.Cmd.WaitDelay, but if the command's output goes to a non-*os.File
// writer, that also makes Wait fail whenever a grandchild (e.g. an ssh control
// master) keeps the output pipes open after the process exits successfully.
// Without it, a user can still interrupt jiri a second time to kill it.
func CommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Cancel = func() error {
		if runtime.GOOS == "windows" {
			// Windows doesn't support sending os.Interrupt.
			return cmd.Process.Kill()
		}
		return cmd.Process.Signal(os.Interrupt)
	}
	return cmd
}
