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
	if !MarkOverridesWarned(derived) {
		t.Errorf("first MarkOverridesWarned() = false, want true")
	}
	RecordCIPDReadAccess(derived, "fuchsia/internal/allowed", true)
	RecordCIPDReadAccess(derived, "fuchsia/internal/denied", false)

	if got := Failures(ctx); got != 1 {
		t.Errorf("Failures() = %d, want 1", got)
	}
	if MarkOverridesWarned(ctx) {
		t.Errorf("second MarkOverridesWarned() = true, want false")
	}
	if access, ok := CIPDReadAccess(ctx, "fuchsia/internal/allowed"); !ok || !access {
		t.Errorf("CIPDReadAccess(allowed) = (%v, %v), want (true, true)", access, ok)
	}
	if access, ok := CIPDReadAccess(ctx, "fuchsia/internal/denied"); !ok || access {
		t.Errorf("CIPDReadAccess(denied) = (%v, %v), want (false, true)", access, ok)
	}
	if access, ok := CIPDReadAccess(ctx, "fuchsia/internal/unknown"); ok || access {
		t.Errorf("CIPDReadAccess(unknown) = (%v, %v), want (false, false)", access, ok)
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
	RecordCIPDReadAccess(ctx, "fuchsia/internal/pkg", true)

	fresh := WithRunState(ctx)
	if got := Failures(fresh); got != 0 {
		t.Errorf("Failures() = %d, want 0", got)
	}
	if access, ok := CIPDReadAccess(fresh, "fuchsia/internal/pkg"); ok || access {
		t.Errorf("CIPDReadAccess() = (%v, %v), want (false, false)", access, ok)
	}
}
