// Copyright 2015 The Vanadium Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cmdline

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/google/subcommands"
	_ "go.fuchsia.dev/jiri/metadata" // for the -metadata flag
	"go.fuchsia.dev/jiri/timing"
)

// Main implements the main function for the given commander.
func Main(env *Env, commander *subcommands.Commander) subcommands.ExitStatus {
	if env.Timer != nil && len(env.Timer.Intervals) > 0 {
		env.Timer.Intervals[0].Name = commander.Name()
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sig := cancelOnSignal(ctx, cancel)
	ctx = AddEnvToContext(ctx, env)
	var flagTime bool
	var flagTimeFile string
	// Hack to get around the fact that we can't import the flagTime and
	// flagTimeFile variables into this package as that would cause circular
	// imports.
	commander.VisitAll(func(f *flag.Flag) {
		switch f.Name {
		case "time":
			flagTime, _ = strconv.ParseBool(f.Value.String())
		case "timefile":
			flagTimeFile = f.Value.String()
		}
	})
	code := commander.Execute(ctx)
	if err := writeTiming(env, flagTime, flagTimeFile); err != nil {
		if code == 0 {
			code = subcommands.ExitStatus(ExitCode(err, env.Stderr))
		}
	}
	cancel()
	if s := <-sig; s != nil {
		return dieFromSignal(s)
	}
	return code
}

// cancelOnSignal calls cancel on the first SIGINT or SIGTERM, so that
// commands can stop subprocesses gracefully and run their cleanups. It
// restores the default signal behavior right after, so that a second signal
// still kills jiri if it's stuck.
//
// Once ctx is done, the returned channel yields the signal that was received,
// or nil if none was.
func cancelOnSignal(ctx context.Context, cancel context.CancelFunc) <-chan os.Signal {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	received := make(chan os.Signal, 1)
	go func() {
		select {
		case s := <-sigs:
			signal.Stop(sigs)
			cancel()
			received <- s
		case <-ctx.Done():
			signal.Stop(sigs)
			received <- nil
		}
	}()
	return received
}

// dieFromSignal re-sends s to the current process, whose handling of s must
// already be reset to the default. A shell running jiri as part of a script
// only stops the script on Ctrl-C if jiri is killed by the signal, rather
// than exiting normally after handling it.
func dieFromSignal(s os.Signal) subcommands.ExitStatus {
	if p, err := os.FindProcess(os.Getpid()); err == nil {
		if err := p.Signal(s); err == nil {
			// Delivery is asynchronous; give it a chance to land.
			time.Sleep(time.Second)
		}
	}
	// Fall back to the shell convention for "killed by signal", e.g. on
	// Windows, which can't send signals.
	if n, ok := s.(syscall.Signal); ok {
		return subcommands.ExitStatus(128 + int(n))
	}
	return subcommands.ExitFailure
}

func writeTiming(env *Env, timingEnabled bool, timeFile string) error {
	if !timingEnabled || env.Timer == nil {
		return nil
	}

	env.Timer.Finish()
	p := timing.IntervalPrinter{Zero: env.Timer.Zero}
	w := env.Stderr
	var cleanup func() error
	if timeFile != "" {
		f, openErr := os.OpenFile(timeFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if openErr != nil {
			return openErr
		}
		w = f
		cleanup = f.Close
	}
	err := p.Print(w, env.Timer.Intervals, env.Timer.Now())
	if cleanup != nil {
		if err2 := cleanup(); err == nil {
			err = err2
		}
	}
	return err
}

// ErrExitCode may be returned by Runner.Run to cause the program to exit with a
// specific error code.
type ErrExitCode int

// Error implements the error interface method.
func (x ErrExitCode) Error() string {
	return fmt.Sprintf("exit code %d", x)
}

// ErrUsage indicates an error in command usage; e.g. unknown flags, subcommands
// or args.  It corresponds to exit code 2.
const ErrUsage = ErrExitCode(2)

// ExitCode returns the exit code corresponding to err.
//
//	0:    if err == nil
//	code: if err is ErrExitCode(code)
//	1:    all other errors
//
// Writes the error message for "all other errors" to w, if w is non-nil.
func ExitCode(err error, w io.Writer) subcommands.ExitStatus {
	if err == nil {
		return 0
	}
	if code, ok := err.(ErrExitCode); ok {
		return subcommands.ExitStatus(code)
	}
	if w != nil {
		// We don't print "ERROR: exit code N" above to avoid cluttering the output.
		fmt.Fprintf(w, "ERROR: %v\n", err)
	}
	return 1
}
