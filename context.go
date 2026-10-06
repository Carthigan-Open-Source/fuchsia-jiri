// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package jiri

import (
	"context"

	"go.fuchsia.dev/jiri/cmdline"
	"go.fuchsia.dev/jiri/color"
	"go.fuchsia.dev/jiri/log"
)

type xContextKey struct{}

// WithX returns a copy of ctx that carries x, retrievable with FromContext.
func WithX(ctx context.Context, x *X) context.Context {
	return context.WithValue(ctx, xContextKey{}, x)
}

// FromContext returns the X attached to ctx by WithX.
//
// It panics if ctx has no X, since every jiri code path that takes a ctx is
// expected to run within a jiri command invocation, and silently falling back
// to a zero-value X would hide bugs.
func FromContext(ctx context.Context) *X {
	x, ok := ctx.Value(xContextKey{}).(*X)
	if !ok || x == nil {
		panic("jiri.FromContext: context has no *jiri.X attached; use jiri.WithX")
	}
	return x
}

// NewContext returns a copy of ctx that carries the checkout enclosing the
// current directory (or the one named by flags.Root), along with the logger
// and color configured by flags. ctx must already carry a cmdline.Env.
func NewContext(ctx context.Context, flags TopLevelFlags) (context.Context, error) {
	return newContext(ctx, flags, true /* requiresRoot */)
}

// NewContextWithoutRoot is like NewContext, but doesn't search for or require
// a .jiri_root checkout root.
//
// CAUTION: This should ONLY be used in limited contexts (such as self-update)
// where a .jiri_root checkout root is intentionally not required.
func NewContextWithoutRoot(ctx context.Context, flags TopLevelFlags) (context.Context, error) {
	return newContext(ctx, flags, false /* requiresRoot */)
}

func newContext(ctx context.Context, flags TopLevelFlags, requiresRoot bool) (context.Context, error) {
	env := cmdline.EnvFromContext(ctx)
	cf := color.EnableColor(flags.Color)
	if cf != color.ColorAuto && cf != color.ColorAlways && cf != color.ColorNever {
		return nil, env.UsageErrorf("invalid value of -color flag")
	}
	c := color.NewColor(cf)

	loggerLevel := log.InfoLevel
	if flags.QuietVerbose {
		loggerLevel = log.WarningLevel
	} else if flags.TraceVerbose {
		loggerLevel = log.TraceLevel
	} else if flags.DebugVerbose {
		loggerLevel = log.DebugLevel
	}
	if flags.ProgressWindowSize < 1 {
		flags.ProgressWindowSize = 1
	} else if flags.ProgressWindowSize > 10 {
		flags.ProgressWindowSize = 10
	}
	logger := log.NewLogger(loggerLevel, c, flags.ShowProgress, flags.ProgressWindowSize, flags.TimeLogThreshold, env.Stdout, env.Stderr)

	ctx = color.WithColor(ctx, c)
	ctx = log.WithLogger(ctx, logger)
	x, err := newX(ctx, flags, requiresRoot)
	if err != nil {
		return nil, err
	}
	return WithX(ctx, x), nil
}
