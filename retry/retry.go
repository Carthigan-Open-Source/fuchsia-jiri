// Copyright 2015 The Vanadium Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package retry provides a facility for retrying function
// invocations.
package retry

import (
	"context"
	"fmt"
	"math"
	"time"

	"go.fuchsia.dev/jiri"
)

type RetryOpt interface {
	retryOpt()
}

type AttemptsOpt int

func (a AttemptsOpt) retryOpt() {}

type IntervalOpt time.Duration

func (i IntervalOpt) retryOpt() {}

const (
	defaultAttempts = 3
	defaultInterval = 5 * time.Second
)

type exponentialBackoff struct {
	InitialInterval time.Duration
	MaxInterval     time.Duration
	Multiplier      float64
	Iteration       int
}

func newExponentialBackoff(initialInterval time.Duration, maxInterval time.Duration, multiplier float64) *exponentialBackoff {
	e := &exponentialBackoff{
		InitialInterval: initialInterval,
		MaxInterval:     maxInterval,
		Multiplier:      multiplier,
		Iteration:       0,
	}
	return e
}

func (e *exponentialBackoff) nextBackoff() time.Duration {
	next := time.Duration(float64(e.InitialInterval) * math.Pow(e.Multiplier, float64(e.Iteration)))
	e.Iteration++
	return min(next, e.MaxInterval)
}

// Function retries the given function for the given number of
// attempts at the given interval.
func Function(ctx context.Context, fn func() error, task string, opts ...RetryOpt) error {
	jirix := jiri.FromContext(ctx)
	attempts, interval := defaultAttempts, defaultInterval
	for _, opt := range opts {
		switch typedOpt := opt.(type) {
		case AttemptsOpt:
			attempts = int(typedOpt)
		case IntervalOpt:
			interval = time.Duration(typedOpt)
		}
	}

	const maxInterval = 64 * time.Second
	backoff := newExponentialBackoff(interval, maxInterval, 2 /* multiplier */)
	var err error
	for i := 1; i <= attempts; i++ {
		if i > 1 {
			jirix.Logger.Infof("Attempt %d/%d: %s\n\n", i, attempts, task)
		}
		if err = fn(); err == nil {
			return nil
		}
		// fn most likely failed because ctx is done, so retrying (or
		// logging that we will) would be pointless.
		if ctx.Err() != nil {
			return fmt.Errorf("%q canceled after %d attempts: %w (last error: %w)", task, i, context.Cause(ctx), err)
		}
		if i < attempts {
			jirix.Logger.Errorf("%s\n\n", err)
			backoffInterval := backoff.nextBackoff()
			jirix.Logger.Infof("Wait for %s before next attempt...: %s\n\n", backoffInterval, task)
			select {
			case <-ctx.Done():
				return fmt.Errorf("%q canceled after %d attempts: %w (last error: %w)", task, i, context.Cause(ctx), err)
			case <-time.After(backoffInterval):
			}
		}
	}
	if attempts > 1 {
		return fmt.Errorf("%q failed %d times in a row, Last error: %s", task, attempts, err)
	}
	return err
}
