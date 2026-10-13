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

func TestFromContextWithoutLogger(t *testing.T) {
	ctx := t.Context()
	if got := FromContext(ctx); got != nil {
		t.Errorf("FromContext(t.Context()) = %p, want nil", got)
	}
	Infof(ctx, "info %s", "msg")
	Debugf(ctx, "debug %s", "msg")
	Tracef(ctx, "trace %s", "msg")
	Warningf(ctx, "warn %s", "msg")
	Errorf(ctx, "error %s", "msg")
}
