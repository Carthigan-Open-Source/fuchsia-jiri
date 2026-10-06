// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package jiri

import (
	"context"
	"sync"
	"sync/atomic"

	"go.fuchsia.dev/jiri/analytics_util"
)

// runState holds state that accumulates over a single jiri command
// invocation. It lives in the context rather than on the checkout so that
// code operating on a different checkout (e.g. a worktree's parent) still
// reports failures and registers cleanups for the command as a whole.
type runState struct {
	failures        atomic.Uint32
	overridesWarned atomic.Bool

	mu        sync.Mutex
	cleanups  []func()
	analytics *analytics_util.AnalyticsSession
}

type runStateContextKey struct{}

// WithRunState returns a copy of ctx that tracks failures, cleanups and other
// state for a new command invocation.
func WithRunState(ctx context.Context) context.Context {
	return context.WithValue(ctx, runStateContextKey{}, &runState{})
}

func runStateFromContext(ctx context.Context) *runState {
	s, ok := ctx.Value(runStateContextKey{}).(*runState)
	if !ok {
		panic("context has no jiri run state attached; use jiri.WithRunState")
	}
	return s
}

// IncrementFailures records a failure that should make the command exit
// non-zero once it finishes.
func IncrementFailures(ctx context.Context) {
	runStateFromContext(ctx).failures.Add(1)
}

// Failures returns the number of failures recorded by IncrementFailures.
func Failures(ctx context.Context) uint32 {
	return runStateFromContext(ctx).failures.Load()
}

// AddCleanup registers a function to be run by RunCleanup.
func AddCleanup(ctx context.Context, f func()) {
	s := runStateFromContext(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanups = append(s.cleanups, f)
}

// RunCleanup runs the functions registered by AddCleanup in LIFO order.
func RunCleanup(ctx context.Context) {
	s := runStateFromContext(ctx)
	// Pop one cleanup at a time instead of holding the lock while they run,
	// so a cleanup that calls AddCleanup doesn't deadlock and the cleanup it
	// adds still runs.
	for {
		s.mu.Lock()
		n := len(s.cleanups)
		if n == 0 {
			s.mu.Unlock()
			return
		}
		f := s.cleanups[n-1]
		s.cleanups = s.cleanups[:n-1]
		s.mu.Unlock()
		f()
	}
}

// OverridesWarned reports whether the user has already been warned about
// manifest overrides, so that loading several manifests in one command
// doesn't repeat the warning.
func OverridesWarned(ctx context.Context) bool {
	return runStateFromContext(ctx).overridesWarned.Load()
}

// MarkOverridesWarned records that the user has been warned about manifest
// overrides.
func MarkOverridesWarned(ctx context.Context) {
	runStateFromContext(ctx).overridesWarned.Store(true)
}

// AnalyticsSession returns the analytics session for the current command, or
// nil if the command doesn't run within a checkout.
func AnalyticsSession(ctx context.Context) *analytics_util.AnalyticsSession {
	s := runStateFromContext(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.analytics
}

func setAnalyticsSession(ctx context.Context, as *analytics_util.AnalyticsSession) {
	s := runStateFromContext(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.analytics = as
}
