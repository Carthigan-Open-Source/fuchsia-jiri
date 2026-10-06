// Copyright 2024 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package subcommands

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/google/subcommands"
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
