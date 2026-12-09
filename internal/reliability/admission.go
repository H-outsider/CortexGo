package reliability

import (
	"errors"
	"fmt"
	"net/http"
	"time"
)

// AdmissionLimit defines the per-tenant limits evaluated as one atomic
// admission decision. Zero values disable the corresponding limit.
type AdmissionLimit struct {
	Requests      int
	Window        time.Duration
	MaxConcurrent int
	MaxTokens     int
	MaxCostUSD    float64
}

// AdmissionRequest contains the resources reserved before work starts.
// Estimates should include the expected output so a request cannot knowingly
// start when it would exceed a token or cost budget.
type AdmissionRequest struct {
	Tenant           string
	EstimatedTokens  int
	EstimatedCostUSD float64
}

type AdmissionReason string

const (
	AdmissionRequests    AdmissionReason = "requests"
	AdmissionConcurrency AdmissionReason = "concurrency"
	AdmissionTokens      AdmissionReason = "tokens"
	AdmissionCost        AdmissionReason = "cost"
)

var ErrAdmissionRejected = errors.New("reliability: admission rejected")

// AdmissionError is returned when any configured tenant limit is exceeded.
// It implements apperror.Public without coupling reliability to the API layer.
type AdmissionError struct {
	Tenant     string
	Reason     AdmissionReason
	RetryAfter time.Duration
}

func (e *AdmissionError) Error() string {
	return fmt.Sprintf("reliability: tenant %q admission rejected: %s limit exceeded", e.Tenant, e.Reason)
}

func (e *AdmissionError) Unwrap() error { return ErrAdmissionRejected }

func (e *AdmissionError) PublicError() (code, message string, status int) {
	switch e.Reason {
	case AdmissionConcurrency:
		return "concurrency_limit_exceeded", "concurrent request limit exceeded", http.StatusTooManyRequests
	case AdmissionTokens:
		return "token_budget_exceeded", "token budget exceeded", http.StatusTooManyRequests
	case AdmissionCost:
		return "cost_budget_exceeded", "cost budget exceeded", http.StatusTooManyRequests
	default:
		return "request_limit_exceeded", "request rate limit exceeded", http.StatusTooManyRequests
	}
}
