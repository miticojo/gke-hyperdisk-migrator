// SPDX-License-Identifier: Apache-2.0
package gcp

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"time"
)

const (
	maxRetries = 4
	baseDelay  = 200 * time.Millisecond
	maxDelay   = 10 * time.Second
)

type retryableFunc func(context.Context) error

// isRetryable returns true for GCP transient/rate-limit errors that are safe
// to retry: 429 (rate limit), 500/502/503/504 (server-side), and
// connection-level failures (context deadline without user cancel).
func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, pat := range []string{
		"429", "rate_limit", "rate limit",
		"500", "502", "503", "504",
		"internal error",
		"unavailable",
		"connection refused",
		"connection reset",
		"tls handshake timeout",
		"i/o timeout",
		"deadline exceeded",
	} {
		if strings.Contains(s, pat) {
			return true
		}
	}
	return false
}

// retry executes fn with exponential backoff + jitter. It does not retry
// context cancellation from the caller (context.Canceled).
func retry(ctx context.Context, fn retryableFunc) error {
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			delay := backoff(attempt)
			select {
			case <-ctx.Done():
				return fmt.Errorf("retry cancelled after %d attempt(s): %w", attempt, ctx.Err())
			case <-time.After(delay):
			}
		}

		lastErr = fn(ctx)
		if lastErr == nil {
			return nil
		}

		if ctx.Err() != nil {
			return lastErr
		}
		if !isRetryable(lastErr) {
			return lastErr
		}
	}
	return fmt.Errorf("exhausted %d retries: %w", maxRetries, lastErr)
}

// backoff calculates delay for a retry attempt (1-indexed).
func backoff(attempt int) time.Duration {
	delay := float64(baseDelay) * math.Pow(2, float64(attempt-1))
	if delay > float64(maxDelay) {
		delay = float64(maxDelay)
	}
	jitter := rand.Float64() * float64(baseDelay) // #nosec G404 -- non-cryptographic backoff jitter
	return time.Duration(delay + jitter)
}
