package reliability

import (
	"context"
	"math"
	"sync"
	"time"
)

// admissionSweepInterval is how many Acquire calls may pass between sweeps
// that forget idle tenants. Sweeps also run at least once per window, so
// memory is bounded even when tenant IDs are caller-controlled.
const admissionSweepInterval = 1024

// tenantAdmission is all mutable per-tenant state, kept in one map entry so
// each admission decision costs a single map lookup.
type tenantAdmission struct {
	windowStarted time.Time
	tokens        int
	costUSD       float64
	// hits holds request timestamps inside the sliding window in ascending
	// order. Expired entries are dropped by reslicing; append reallocates
	// only when the backing array is exhausted, so trimming is amortized O(1).
	hits     []time.Time
	inFlight int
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
	maxWindow    time.Duration
	tenants      map[string]*tenantAdmission
	acquires     uint64
	lastSweep    time.Time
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
		tenants:      make(map[string]*tenantAdmission),
		now:          time.Now,
	}
	if len(defaults) > 0 {
		c.defaultLimit = normalizeAdmissionLimit(defaults[0])
	}
	c.maxWindow = c.defaultLimit.Window
	for _, limit := range copied {
		if limit.Window > c.maxWindow {
			c.maxWindow = limit.Window
		}
	}
	return c
}

func normalizeAdmissionLimit(limit AdmissionLimit) AdmissionLimit {
	if limit.Window <= 0 {
		limit.Window = time.Minute
	}
	return limit
}

// addTokens adds non-negative token counts without wrapping on overflow.
func addTokens(a, b int) int {
	if b > math.MaxInt-a {
		return math.MaxInt
	}
	return a + b
}

// finiteCost maps NaN and negative values to fallback. NaN would otherwise
// make every later budget comparison false and silently disable the limit.
func finiteCost(v, fallback float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return fallback
	}
	return v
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
	request.EstimatedCostUSD = finiteCost(request.EstimatedCostUSD, 0)

	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now().UTC()
	c.maybeSweepLocked(now)
	limit := c.limit(request.Tenant)
	state := c.stateLocked(request.Tenant, limit, now)
	reject := func(reason AdmissionReason, retry time.Duration) (*AdmissionPermit, error) {
		return nil, &AdmissionError{Tenant: request.Tenant, Reason: reason, RetryAfter: retry}
	}
	if limit.Requests > 0 && len(state.hits) >= limit.Requests {
		return reject(AdmissionRequests, state.hits[0].Add(limit.Window).Sub(now))
	}
	if limit.MaxConcurrent > 0 && state.inFlight >= limit.MaxConcurrent {
		return reject(AdmissionConcurrency, 0)
	}
	budgetRetryAfter := state.windowStarted.Add(limit.Window).Sub(now)
	if limit.MaxTokens > 0 && addTokens(state.tokens, request.EstimatedTokens) > limit.MaxTokens {
		return reject(AdmissionTokens, budgetRetryAfter)
	}
	if limit.MaxCostUSD > 0 && state.costUSD+request.EstimatedCostUSD > limit.MaxCostUSD {
		return reject(AdmissionCost, budgetRetryAfter)
	}

	state.tokens = addTokens(state.tokens, request.EstimatedTokens)
	state.costUSD += request.EstimatedCostUSD
	state.hits = append(state.hits, now)
	state.inFlight++
	return &AdmissionPermit{
		controller:    c,
		tenant:        request.Tenant,
		windowStart:   state.windowStarted,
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

// stateLocked returns the tenant's state with the budget window rolled over
// and expired request hits trimmed as of now.
func (c *AdmissionController) stateLocked(tenant string, limit AdmissionLimit, now time.Time) *tenantAdmission {
	state, ok := c.tenants[tenant]
	if !ok {
		state = &tenantAdmission{windowStarted: now}
		c.tenants[tenant] = state
	} else if now.Sub(state.windowStarted) >= limit.Window {
		state.windowStarted, state.tokens, state.costUSD = now, 0, 0
	}
	cutoff := now.Add(-limit.Window)
	first := 0
	for first < len(state.hits) && !state.hits[first].After(cutoff) {
		first++
	}
	if first == len(state.hits) {
		state.hits = state.hits[:0]
	} else if first > 0 {
		state.hits = state.hits[first:]
	}
	return state
}

// maybeSweepLocked forgets tenants with no in-flight requests whose budget
// window and request hits have all expired, bounding memory when tenant IDs
// are attacker-influenced (for example via an unauthenticated tenant header).
func (c *AdmissionController) maybeSweepLocked(now time.Time) {
	c.acquires++
	if c.acquires%admissionSweepInterval != 0 && now.Sub(c.lastSweep) < c.maxWindow {
		return
	}
	c.lastSweep = now
	for tenant, state := range c.tenants {
		if state.inFlight > 0 {
			continue
		}
		window := c.limit(tenant).Window
		if now.Sub(state.windowStarted) < window {
			continue
		}
		if n := len(state.hits); n > 0 && state.hits[n-1].After(now.Add(-window)) {
			continue
		}
		delete(c.tenants, tenant)
	}
}

// Snapshot returns current usage for observability and tests.
func (c *AdmissionController) Snapshot(tenant string) AdmissionUsage {
	c.mu.Lock()
	defer c.mu.Unlock()
	limit := c.limit(tenant)
	now := c.now().UTC()
	if _, ok := c.tenants[tenant]; !ok {
		return AdmissionUsage{WindowStarted: now}
	}
	state := c.stateLocked(tenant, limit, now)
	return AdmissionUsage{
		WindowStarted: state.windowStarted,
		Requests:      len(state.hits),
		InFlight:      state.inFlight,
		Tokens:        state.tokens,
		CostUSD:       state.costUSD,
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

// Release settles the permit with no usage if it has not been settled yet.
// It is safe to defer unconditionally after Acquire so a panic or early
// return can never leak a concurrency slot.
func (p *AdmissionPermit) Release() {
	_ = p.Settle(0, 0)
}

func (p *AdmissionPermit) Settle(actualTokens int, actualCostUSD float64) error {
	if p == nil || p.controller == nil {
		return nil
	}
	if actualTokens < 0 {
		actualTokens = 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.settled {
		return nil
	}
	p.settled = true
	actualCostUSD = finiteCost(actualCostUSD, p.reservedCost)

	c := p.controller
	c.mu.Lock()
	defer c.mu.Unlock()
	limit := c.limit(p.tenant)
	now := c.now().UTC()
	state := c.stateLocked(p.tenant, limit, now)
	if state.inFlight > 0 {
		state.inFlight--
	}
	if state.windowStarted.Equal(p.windowStart) {
		state.tokens -= p.reservedToken
		state.costUSD -= p.reservedCost
		if state.tokens < 0 {
			state.tokens = 0
		}
		if state.costUSD < 0 {
			state.costUSD = 0
		}
	}
	state.tokens = addTokens(state.tokens, actualTokens)
	state.costUSD += actualCostUSD
	retryAfter := state.windowStarted.Add(limit.Window).Sub(now)
	if limit.MaxTokens > 0 && state.tokens > limit.MaxTokens {
		return &AdmissionError{Tenant: p.tenant, Reason: AdmissionTokens, RetryAfter: retryAfter}
	}
	if limit.MaxCostUSD > 0 && state.costUSD > limit.MaxCostUSD {
		return &AdmissionError{Tenant: p.tenant, Reason: AdmissionCost, RetryAfter: retryAfter}
	}
	return nil
}
