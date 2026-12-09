package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

var ErrResponseTooLarge = errors.New("provider: response body exceeds limit")

// Error adds stable operation/status context while preserving the underlying error.
type Error struct {
	Op         string
	Status     int
	Kind       ErrorKind
	Attempts   int
	RetryAfter time.Duration
	Err        error
}

type ErrorKind string

const (
	ErrorNetwork   ErrorKind = "network"
	ErrorTimeout   ErrorKind = "timeout"
	ErrorCanceled  ErrorKind = "canceled"
	ErrorRateLimit ErrorKind = "rate_limit"
	ErrorServer    ErrorKind = "server"
	ErrorClient    ErrorKind = "client"
	ErrorResponse  ErrorKind = "response"
)

func (e *Error) Error() string {
	detail := ""
	if e.Attempts > 0 {
		detail = fmt.Sprintf(", attempts=%d", e.Attempts)
	}
	if e.Status != 0 {
		return fmt.Sprintf("provider: %s (http %d%s): %v", e.Op, e.Status, detail, e.Err)
	}
	return fmt.Sprintf("provider: %s%s: %v", e.Op, detail, e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// PublicError returns a stable, client-safe description without the upstream
// response body, URL, credentials or retry diagnostics.
func (e *Error) PublicError() (string, string, int) {
	if e == nil {
		return "provider_error", "model provider request failed", http.StatusBadGateway
	}
	switch e.Kind {
	case ErrorRateLimit:
		return "rate_limited", "model provider rate limit exceeded", http.StatusTooManyRequests
	case ErrorTimeout:
		return "provider_timeout", "model provider request timed out", http.StatusGatewayTimeout
	case ErrorCanceled:
		return "request_canceled", "request was canceled", http.StatusRequestTimeout
	case ErrorClient:
		return "provider_rejected", "model provider rejected the request", http.StatusBadGateway
	case ErrorResponse:
		return "provider_invalid_response", "model provider returned an invalid response", http.StatusBadGateway
	default:
		return "provider_unavailable", "model provider is unavailable", http.StatusServiceUnavailable
	}
}

func httpStatusError(op string, status int, data []byte, retryAfter time.Duration) *Error {
	kind := ErrorClient
	if status == http.StatusTooManyRequests {
		kind = ErrorRateLimit
	} else if status >= 500 {
		kind = ErrorServer
	}
	detail := strings.TrimSpace(string(data))
	if detail == "" {
		detail = http.StatusText(status)
	}
	return &Error{Op: op, Status: status, Kind: kind, RetryAfter: retryAfter, Err: errors.New(detail)}
}

func classifiedError(op string, err error, attempts int) *Error {
	kind := ErrorNetwork
	if errors.Is(err, context.DeadlineExceeded) {
		kind = ErrorTimeout
	} else if errors.Is(err, context.Canceled) {
		kind = ErrorCanceled
	}
	return &Error{Op: op, Kind: kind, Attempts: attempts, Err: err}
}

// responseError reports a failure while consuming an upstream response. When
// the request context has already ended the failure is a timeout or
// cancellation rather than a malformed response.
func responseError(ctx context.Context, op string, err error, attempts int) *Error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return classifiedError(op, ctxErr, attempts)
	}
	return &Error{Op: op, Kind: ErrorResponse, Attempts: attempts, Err: err}
}

func contextRetryable(ctx context.Context, err error) bool {
	return ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}
