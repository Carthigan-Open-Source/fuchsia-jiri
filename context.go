// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package jiri

import "context"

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
