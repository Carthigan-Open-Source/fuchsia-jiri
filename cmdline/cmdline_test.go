// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cmdline

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"

	"github.com/google/subcommands"
)

const signalHelperEnv = "JIRI_CMDLINE_SIGNAL_HELPER"

// waitCmd prints "ready", blocks until its ctx is canceled, then prints
// "canceled".
type waitCmd struct{}

func (waitCmd) Name() string           { return "wait" }
func (waitCmd) Synopsis() string       { return "wait for cancellation" }
func (waitCmd) Usage() string          { return "wait\n" }
func (waitCmd) SetFlags(*flag.FlagSet) {}
func (waitCmd) Execute(ctx context.Context, _ *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	env := EnvFromContext(ctx)
	fmt.Fprintln(env.Stdout, "ready")
	<-ctx.Done()
	fmt.Fprintln(env.Stdout, "canceled")
	return subcommands.ExitFailure
}

// TestMain lets the test binary double as a fake jiri when signalHelperEnv
// is set. Main installs process-wide signal handlers and kills itself with
// the received signal, so it has to run in a child process rather than in
// the test runner.
func TestMain(m *testing.M) {
	if os.Getenv(signalHelperEnv) != "" {
		fs := flag.NewFlagSet("jiri", flag.ContinueOnError)
		cdr := subcommands.NewCommander(fs, "jiri")
		cdr.Register(waitCmd{}, "")
		if err := fs.Parse([]string{"wait"}); err != nil {
			panic(err)
		}
		os.Exit(int(Main(EnvFromOS(), cdr)))
	}
	os.Exit(m.Run())
}

func TestMainCancelsAndDiesOnSignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals aren't supported on Windows")
	}
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), os.Args[0])
			cmd.Env = append(os.Environ(), signalHelperEnv+"=1")
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			r := bufio.NewReader(stdout)
			if line, err := r.ReadString('\n'); err != nil || line != "ready\n" {
				t.Fatalf("first line = %q, %s; want %q", line, err, "ready\n")
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			rest, err := io.ReadAll(r)
			if err != nil {
				t.Fatal(err)
			}
			err = cmd.Wait()

			// The command must see the cancellation and get to finish...
			if string(rest) != "canceled\n" {
				t.Errorf("output after signal = %q, want %q", rest, "canceled\n")
			}
			// ...and then jiri must still die from the signal.
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("Wait() = %s, want an *exec.ExitError", err)
			}
			ws := exitErr.Sys().(syscall.WaitStatus)
			if !ws.Signaled() || ws.Signal() != sig {
				t.Errorf("wait status = %v, want killed by %s", ws, sig)
			}
		})
	}
}
