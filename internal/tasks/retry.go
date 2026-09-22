package tasks

import (
	"context"
	"errors"
	"net"
	"time"
)

const (
	defaultMaxAttempts = 3
	defaultBaseDelay   = time.Second
	defaultMaxDelay    = time.Minute
)

// RetryPolicy controls retry scheduling for temporary task failures.
// MaxAttempts includes the initial execution.
type RetryPolicy struct {
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
	ShouldRetry func(error) bool
}

func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{MaxAttempts: defaultMaxAttempts, BaseDelay: defaultBaseDelay, MaxDelay: defaultMaxDelay}
}

func (p RetryPolicy) normalized() RetryPolicy {
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = defaultMaxAttempts
	}
	if p.BaseDelay < 0 {
		p.BaseDelay = 0
	}
	if p.MaxDelay <= 0 {
		p.MaxDelay = defaultMaxDelay
	}
	if p.BaseDelay == 0 {
		p.BaseDelay = defaultBaseDelay
	}
	if p.MaxDelay < p.BaseDelay {
		p.MaxDelay = p.BaseDelay
	}
	return p
}

func (p RetryPolicy) retryable(err error) bool {
	if err == nil {
		return false
	}
	p = p.normalized()
	if p.ShouldRetry != nil {
		return p.ShouldRetry(err)
	}
	return IsRetryable(err)
}

// Delay returns exponential backoff for the next execution. attempt is the
// number of executions already completed and must be at least one.
func (p RetryPolicy) Delay(attempt int) time.Duration {
	p = p.normalized()
	if attempt < 1 {
		attempt = 1
	}
	delay := p.BaseDelay
	for n := 1; n < attempt; n++ {
		if delay >= p.MaxDelay/2 {
			return p.MaxDelay
		}
		delay *= 2
	}
	if delay > p.MaxDelay {
		return p.MaxDelay
	}
	return delay
}

type dispositionError struct {
	err       error
	retryable bool
}

func (e *dispositionError) Error() string { return e.err.Error() }
func (e *dispositionError) Unwrap() error { return e.err }
func (e *dispositionError) Retryable() bool {
	return e.retryable
}
func (e *dispositionError) Permanent() bool {
	return !e.retryable
}

// Retryable marks err as temporary and eligible for automatic retry.
func Retryable(err error) error {
	if err == nil {
		return nil
	}
	return &dispositionError{err: err, retryable: true}
}

// Permanent marks err as non-retryable so it goes directly to dead letter.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &dispositionError{err: err, retryable: false}
}

// IsRetryable reports whether err should be retried. Explicit Retryable or
// Permanent markers take precedence, followed by common timeout signals.
// Unknown errors are permanent by default to prevent unbounded retries.
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	if explicit, ok := err.(interface{ Retryable() bool }); ok {
		return explicit.Retryable()
	}
	var permanent interface{ Permanent() bool }
	if errors.As(err, &permanent) && permanent.Permanent() {
		return false
	}
	var explicit interface{ Retryable() bool }
	if errors.As(err, &explicit) {
		return explicit.Retryable()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return true
	}
	var temporary interface{ Temporary() bool }
	if errors.As(err, &temporary) && temporary.Temporary() {
		return true
	}
	var networkError net.Error
	return errors.As(err, &networkError) && networkError.Timeout()
}
