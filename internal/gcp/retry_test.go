// SPDX-License-Identifier: Apache-2.0
package gcp

import (
	"context"
	"errors"
	"testing"
)

func TestIsRetryable(t *testing.T) {
	tests := []struct {
		err  string
		want bool
	}{
		{"googleapi: Error 429: Rate limit exceeded", true},
		{"googleapi: Error 500: Internal error", true},
		{"googleapi: Error 502: Bad Gateway", true},
		{"googleapi: Error 503: Service unavailable", true},
		{"googleapi: Error 504: Gateway timeout", true},
		{"connection refused", true},
		{"i/o timeout", true},
		{"disk not found", false},
		{"", false},
		{"GoogleAPI 404 not found", false},
	}
	for _, tt := range tests {
		got := isRetryable(errors.New(tt.err))
		if got != tt.want {
			t.Errorf("isRetryable(%q) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

func TestIsRetryableNil(t *testing.T) {
	if isRetryable(nil) {
		t.Error("isRetryable(nil) = true, want false")
	}
}

func TestRetrySuccessOnFirst(t *testing.T) {
	calls := 0
	fn := func(ctx context.Context) error {
		calls++
		return nil
	}
	if err := retry(context.Background(), fn); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if calls != 1 {
		t.Errorf("expected 1 call, got %d", calls)
	}
}

func TestRetrySucceedsAfterTransient(t *testing.T) {
	calls := 0
	fn := func(ctx context.Context) error {
		calls++
		if calls < 3 {
			return errors.New("googleapi: Error 503: unavailable")
		}
		return nil
	}
	if err := retry(context.Background(), fn); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if calls != 3 {
		t.Errorf("expected 3 calls, got %d", calls)
	}
}

func TestRetryExhausted(t *testing.T) {
	fn := func(ctx context.Context) error {
		return errors.New("googleapi: Error 429: rate limit")
	}
	err := retry(context.Background(), fn)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !isRetryable(err) {
		t.Errorf("expected retryable error, got: %v", err)
	}
}

func TestRetryNonRetryable(t *testing.T) {
	fn := func(ctx context.Context) error {
		return errors.New("not found")
	}
	err := retry(context.Background(), fn)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if isRetryable(err) {
		t.Error("expected non-retryable error to pass through")
	}
}
