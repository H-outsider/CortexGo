package tasks

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRetryPolicyDelayUsesExponentialBackoffAndCap(t *testing.T) {
	policy := RetryPolicy{MaxAttempts: 5, BaseDelay: 100 * time.Millisecond, MaxDelay: 500 * time.Millisecond}
	tests := []struct {
		attempt int
		want    time.Duration
	}{
		{attempt: 1, want: 100 * time.Millisecond},
		{attempt: 2, want: 200 * time.Millisecond},
		{attempt: 3, want: 400 * time.Millisecond},
		{attempt: 4, want: 500 * time.Millisecond},
		{attempt: 10, want: 500 * time.Millisecond},
	}
	for _, test := range tests {
		if got := policy.Delay(test.attempt); got != test.want {
			t.Fatalf("attempt %d delay=%s want=%s", test.attempt, got, test.want)
		}
	}
}

func TestRetryabilityClassification(t *testing.T) {
	unknown := errors.New("permanent application error")
	if IsRetryable(unknown) {
		t.Fatal("unknown errors should be permanent by default")
	}
	if !IsRetryable(Retryable(unknown)) {
		t.Fatal("Retryable marker was ignored")
	}
	if IsRetryable(Permanent(Retryable(unknown))) {
		t.Fatal("Permanent marker did not override Retryable marker")
	}
	if !IsRetryable(Retryable(Permanent(unknown))) {
		t.Fatal("outer Retryable marker did not override inner Permanent marker")
	}
	if !IsRetryable(context.DeadlineExceeded) {
		t.Fatal("deadline exceeded should be retryable")
	}
	if IsRetryable(context.Canceled) {
		t.Fatal("canceled should not be retryable")
	}
}
