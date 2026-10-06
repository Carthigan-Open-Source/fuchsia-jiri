// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package log

import (
	"bytes"
	"strings"
	"testing"

	"go.fuchsia.dev/jiri/color"
)

func TestContextRoundTrip(t *testing.T) {
	var out bytes.Buffer
	l := NewLogger(InfoLevel, color.NewColor(color.ColorNever), false, 0, 0, &out, &out)
	ctx := WithLogger(t.Context(), l)

	if got := FromContext(ctx); got != l {
		t.Errorf("FromContext() = %p, want %p", got, l)
	}

	Infof(ctx, "hello %s", "world")
	if !strings.Contains(out.String(), "hello world") {
		t.Errorf("Infof() wrote %q, want it to contain %q", out.String(), "hello world")
	}
}

func TestFromContextPanicsWithoutLogger(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Errorf("FromContext() did not panic")
		}
	}()
	FromContext(t.Context())
}
