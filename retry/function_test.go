// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// This is an external test package because xtest transitively imports retry.
package retry_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/jiritest/xtest"
	"go.fuchsia.dev/jiri/retry"
)

func TestFunctionStopsWaitingWhenContextIsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancelCause(jiri.WithX(t.Context(), xtest.NewX(t)))
	stop := errors.New("stop")
	fnErr := errors.New("failed")

	calls := 0
	fn := func() error {
		calls++
		cancel(stop)
		return fnErr
	}

	// The interval is long enough that the test would time out if the backoff
	// sleep ignored cancellation.
	err := retry.Function(ctx, fn, "task", retry.AttemptsOpt(3), retry.IntervalOpt(time.Hour))
	if !errors.Is(err, stop) {
		t.Errorf("Function() returned %s, want it to wrap %s", err, stop)
	}
	if !errors.Is(err, fnErr) {
		t.Errorf("Function() returned %s, want it to wrap %s", err, fnErr)
	}
	if calls != 1 {
		t.Errorf("fn called %d times, want 1", calls)
	}
}

func TestFunctionReportsCancellationOnLastAttempt(t *testing.T) {
	for _, attempts := range []int{1, 3} {
		ctx, cancel := context.WithCancelCause(jiri.WithX(t.Context(), xtest.NewX(t)))
		stop := errors.New("stop")
		fnErr := errors.New("failed")

		calls := 0
		fn := func() error {
			calls++
			if calls == attempts {
				cancel(stop)
			}
			return fnErr
		}

		err := retry.Function(ctx, fn, "task", retry.AttemptsOpt(attempts), retry.IntervalOpt(0))
		if !errors.Is(err, stop) {
			t.Errorf("attempts=%d: Function() returned %s, want it to wrap %s", attempts, err, stop)
		}
		if !errors.Is(err, fnErr) {
			t.Errorf("attempts=%d: Function() returned %s, want it to wrap %s", attempts, err, fnErr)
		}
		if calls != attempts {
			t.Errorf("attempts=%d: fn called %d times, want %d", attempts, calls, attempts)
		}
	}
}
