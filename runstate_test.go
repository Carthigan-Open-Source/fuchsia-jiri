// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package jiri

import (
	"slices"
	"testing"
)

func TestRunStateSharedByDerivedContexts(t *testing.T) {
	ctx := WithRunState(t.Context())
	var ran []string
	AddCleanup(ctx, func() { ran = append(ran, "original") })

	// Re-rooting at another checkout must not lose failures or cleanups
	// registered against the derived context.
	derived := WithCheckout(ctx, &Checkout{Root: "/other"})
	IncrementFailures(derived)
	AddCleanup(derived, func() { ran = append(ran, "derived") })
	MarkOverridesWarned(derived)

	if got := Failures(ctx); got != 1 {
		t.Errorf("Failures() = %d, want 1", got)
	}
	if !OverridesWarned(ctx) {
		t.Errorf("OverridesWarned() = false, want true")
	}
	RunCleanup(ctx)
	want := []string{"derived", "original"}
	if !slices.Equal(ran, want) {
		t.Errorf("cleanups ran in order %q, want %q", ran, want)
	}

	// Cleanups only run once.
	RunCleanup(ctx)
	if !slices.Equal(ran, want) {
		t.Errorf("cleanups ran again: %q", ran)
	}
}

func TestCleanupCanAddCleanup(t *testing.T) {
	ctx := WithRunState(t.Context())
	var ran []string
	AddCleanup(ctx, func() { ran = append(ran, "first") })
	AddCleanup(ctx, func() {
		ran = append(ran, "outer")
		AddCleanup(ctx, func() { ran = append(ran, "inner") })
	})
	RunCleanup(ctx)
	want := []string{"outer", "inner", "first"}
	if !slices.Equal(ran, want) {
		t.Errorf("cleanups ran in order %q, want %q", ran, want)
	}
}

func TestWithRunStateStartsFresh(t *testing.T) {
	ctx := WithRunState(t.Context())
	IncrementFailures(ctx)
	if got := Failures(WithRunState(ctx)); got != 0 {
		t.Errorf("Failures() = %d, want 0", got)
	}
}
