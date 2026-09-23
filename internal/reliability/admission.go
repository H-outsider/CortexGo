package reliability

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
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

type admissionWindow struct {
	started time.Time
	tokens  int
	costUSD float64
}

// AdmissionUsage is a point-in-time view of a tenant's current window.
type AdmissionUsage struct {
	WindowStarted time.Time
	Requests      int
	InFlight      int
	Tokens        int
	CostUSD       float64
}

// AdmissionController atomically evaluates request rate, concurrency, token,
// and cost limits for each tenant.
type AdmissionController struct {
	mu           sync.Mutex
	limits       map[string]AdmissionLimit
	defaultLimit AdmissionLimit
	windows      map[string]admissionWindow
	requestHits  map[string][]time.Time
	inFlight     map[string]int
	now          func() time.Time
}

// NewAdmissionController creates a controller. An optional default limit is
// used for tenants without an explicit entry; otherwise they are unlimited.
func NewAdmissionController(limits map[string]AdmissionLimit, defaults ...AdmissionLimit) *AdmissionController {
	copied := make(map[string]AdmissionLimit, len(limits))
	for tenant, limit := range limits {
		copied[tenant] = normalizeAdmissionLimit(limit)
	}
	c := &AdmissionController{
		limits:       copied,
		defaultLimit: normalizeAdmissionLimit(AdmissionLimit{}),
		windows:      make(map[string]admissionWindow),
		requestHits:  make(map[string][]time.Time),
		inFlight:     make(map[string]int),
		now:          time.Now,
	}
	if len(defaults) > 0 {
		c.defaultLimit = normalizeAdmissionLimit(defaults[0])
	}
	return c
}

func normalizeAdmissionLimit(limit AdmissionLimit) AdmissionLimit {
	if limit.Window <= 0 {
		limit.Window = time.Minute
	}
	return limit
}

// Acquire evaluates every configured limit under one lock and, when allowed,
// reserves estimated token/cost usage and one concurrency slot.
func (c *AdmissionController) Acquire(ctx context.Context, request AdmissionRequest) (*AdmissionPermit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if request.Tenant == "" {
		request.Tenant = "default"
	}
	if request.EstimatedTokens < 0 {
		request.EstimatedTokens = 0
	}
	if request.EstimatedCostUSD < 0 {
		request.EstimatedCostUSD = 0
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	limit := c.limit(request.Tenant)
	now := c.now().UTC()
	window := c.currentWindow(request.Tenant, limit, now)
	budgetRetryAfter := window.started.Add(limit.Window).Sub(now)
	hits := c.currentRequestHits(request.Tenant, limit.Window, now)
	reject := func(reason AdmissionReason, retry time.Duration) (*AdmissionPermit, error) {
		return nil, &AdmissionError{Tenant: request.Tenant, Reason: reason, RetryAfter: retry}
	}
	if limit.Requests > 0 && len(hits) >= limit.Requests {
		return reject(AdmissionRequests, hits[0].Add(limit.Window).Sub(now))
	}
	if limit.MaxConcurrent > 0 && c.inFlight[request.Tenant] >= limit.MaxConcurrent {
		return reject(AdmissionConcurrency, 0)
	}
	if limit.MaxTokens > 0 && window.tokens+request.EstimatedTokens > limit.MaxTokens {
		return reject(AdmissionTokens, budgetRetryAfter)
	}
	if limit.MaxCostUSD > 0 && window.costUSD+request.EstimatedCostUSD > limit.MaxCostUSD {
		return reject(AdmissionCost, budgetRetryAfter)
	}

	window.tokens += request.EstimatedTokens
	window.costUSD += request.EstimatedCostUSD
	c.windows[request.Tenant] = window
	c.requestHits[request.Tenant] = append(hits, now)
	c.inFlight[request.Tenant]++
	return &AdmissionPermit{
		controller:    c,
		tenant:        request.Tenant,
		windowStart:   window.started,
		reservedToken: request.EstimatedTokens,
		reservedCost:  request.EstimatedCostUSD,
	}, nil
}

func (c *AdmissionController) limit(tenant string) AdmissionLimit {
	if limit, ok := c.limits[tenant]; ok {
		return limit
	}
	return c.defaultLimit
}

func (c *AdmissionController) currentWindow(tenant string, limit AdmissionLimit, now time.Time) admissionWindow {
	window, ok := c.windows[tenant]
	if !ok || now.Sub(window.started) >= limit.Window {
		window = admissionWindow{started: now}
		c.windows[tenant] = window
	}
	return window
}

func (c *AdmissionController) currentRequestHits(tenant string, window time.Duration, now time.Time) []time.Time {
	hits := c.requestHits[tenant]
	cutoff := now.Add(-window)
	first := 0
	for first < len(hits) && !hits[first].After(cutoff) {
		first++
	}
	if first > 0 {
		hits = append([]time.Time(nil), hits[first:]...)
		c.requestHits[tenant] = hits
	}
	return hits
}

// Snapshot returns current usage for observability and tests.
func (c *AdmissionController) Snapshot(tenant string) AdmissionUsage {
	c.mu.Lock()
	defer c.mu.Unlock()
	limit := c.limit(tenant)
	now := c.now().UTC()
	window := c.currentWindow(tenant, limit, now)
	hits := c.currentRequestHits(tenant, limit.Window, now)
	return AdmissionUsage{
		WindowStarted: window.started,
		Requests:      len(hits),
		InFlight:      c.inFlight[tenant],
		Tokens:        window.tokens,
		CostUSD:       window.costUSD,
	}
}

// AdmissionPermit represents an accepted request. Settle must be called once;
// it releases concurrency and replaces the estimate with actual usage.
type AdmissionPermit struct {
	mu            sync.Mutex
	controller    *AdmissionController
	tenant        string
	windowStart   time.Time
	reservedToken int
	reservedCost  float64
	settled       bool
}

// ReservedUsage returns the estimate held by this permit. It lets adapters
// retain the reservation when a provider does not report actual usage.
func (p *AdmissionPermit) ReservedUsage() (tokens int, costUSD float64) {
	if p == nil {
		return 0, 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reservedToken, p.reservedCost
}

func (p *AdmissionPermit) Settle(actualTokens int, actualCostUSD float64) error {
	if p == nil || p.controller == nil {
		return nil
	}
	if actualTokens < 0 {
		actualTokens = 0
	}
	if actualCostUSD < 0 {
		actualCostUSD = 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.settled {
		return nil
	}
	p.settled = true

	c := p.controller
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inFlight[p.tenant] > 1 {
		c.inFlight[p.tenant]--
	} else {
		delete(c.inFlight, p.tenant)
	}
	limit := c.limit(p.tenant)
	now := c.now().UTC()
	window := c.currentWindow(p.tenant, limit, now)
	if window.started.Equal(p.windowStart) {
		window.tokens -= p.reservedToken
		window.costUSD -= p.reservedCost
		if window.tokens < 0 {
			window.tokens = 0
		}
		if window.costUSD < 0 {
			window.costUSD = 0
		}
	}
	window.tokens += actualTokens
	window.costUSD += actualCostUSD
	c.windows[p.tenant] = window
	retryAfter := window.started.Add(limit.Window).Sub(now)
	if limit.MaxTokens > 0 && window.tokens > limit.MaxTokens {
		return &AdmissionError{Tenant: p.tenant, Reason: AdmissionTokens, RetryAfter: retryAfter}
	}
	if limit.MaxCostUSD > 0 && window.costUSD > limit.MaxCostUSD {
		return &AdmissionError{Tenant: p.tenant, Reason: AdmissionCost, RetryAfter: retryAfter}
	}
	return nil
}
