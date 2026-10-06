// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package jiri

import "testing"

func TestFromContext(t *testing.T) {
	x := &X{Root: "/root"}
	ctx := WithX(t.Context(), x)
	if got := FromContext(ctx); got != x {
		t.Errorf("FromContext() = %p, want %p", got, x)
	}

	other := &X{Root: "/other"}
	if got := FromContext(WithX(ctx, other)); got != other {
		t.Errorf("FromContext() after re-attaching = %p, want %p", got, other)
	}
}

func TestFromContextPanicsWithoutX(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Errorf("FromContext() didn't panic for a context with no X")
		}
	}()
	FromContext(t.Context())
}
