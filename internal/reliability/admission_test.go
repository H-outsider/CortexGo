package reliability

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"
)

func TestAdmissionTokenAccountingDoesNotOverflow(t *testing.T) {
	c := NewAdmissionController(nil, AdmissionLimit{MaxTokens: 100})
	first, err := c.Acquire(context.Background(), AdmissionRequest{Tenant: "t", EstimatedTokens: 10})
	if err != nil {
		t.Fatal(err)
	}
	// 10 + MaxInt wraps negative with plain int addition and would be admitted.
	if _, err := c.Acquire(context.Background(), AdmissionRequest{Tenant: "t", EstimatedTokens: math.MaxInt}); err == nil {
		t.Fatal("overflowing token estimate was admitted")
	}
	if err := first.Settle(math.MaxInt, 0); err == nil {
		t.Fatal("overflowing settlement was not reported over budget")
	}
	if usage := c.Snapshot("t"); usage.Tokens < 100 {
		t.Fatalf("settled usage wrapped around: %#v", usage)
	}
	if _, err := c.Acquire(context.Background(), AdmissionRequest{Tenant: "t", EstimatedTokens: 1}); err == nil {
		t.Fatal("request admitted after budget was exhausted")
	}
}

func TestAdmissionNonFiniteCostDoesNotDisableBudget(t *testing.T) {
	c := NewAdmissionController(nil, AdmissionLimit{MaxCostUSD: 1})
	nan, err := c.Acquire(context.Background(), AdmissionRequest{Tenant: "t", EstimatedCostUSD: math.NaN()})
	if err == nil {
		// A NaN estimate must not poison the window total.
		if err := nan.Settle(0, math.NaN()); err != nil {
			t.Fatal(err)
		}
	}
	if usage := c.Snapshot("t"); math.IsNaN(usage.CostUSD) {
		t.Fatalf("cost became NaN: %#v", usage)
	}
	p, err := c.Acquire(context.Background(), AdmissionRequest{Tenant: "t", EstimatedCostUSD: 0.5})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Settle(0, 2); err == nil {
		t.Fatal("over-budget settlement not reported")
	}
	if _, err := c.Acquire(context.Background(), AdmissionRequest{Tenant: "t", EstimatedCostUSD: 0.01}); err == nil {
		t.Fatal("cost budget no longer enforced")
	}
	if _, err := c.Acquire(context.Background(), AdmissionRequest{Tenant: "u", EstimatedCostUSD: math.Inf(1)}); err == nil {
		t.Fatal("infinite cost estimate admitted")
	}
}

func TestAdmissionForgetsIdleTenants(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := NewAdmissionController(nil, AdmissionLimit{Requests: 10, Window: time.Second})
	c.now = func() time.Time { return now }
	for i := 0; i < 5000; i++ {
		p, err := c.Acquire(context.Background(), AdmissionRequest{Tenant: fmt.Sprintf("tenant-%d", i), EstimatedTokens: 1})
		if err != nil {
			t.Fatal(err)
		}
		_ = p.Settle(1, 0)
		now = now.Add(time.Millisecond)
	}
	now = now.Add(time.Hour)
	held, err := c.Acquire(context.Background(), AdmissionRequest{Tenant: "active"})
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	retained := len(c.tenants)
	c.mu.Unlock()
	if retained > 1 {
		t.Fatalf("idle tenant state retained for %d tenants", retained)
	}
	if usage := c.Snapshot("active"); usage.InFlight != 1 {
		t.Fatalf("active tenant state lost: %#v", usage)
	}
	_ = held.Settle(0, 0)
}

func TestAdmissionConcurrentAcquireSettleIsConsistent(t *testing.T) {
	c := NewAdmissionController(nil, AdmissionLimit{MaxConcurrent: 4, MaxTokens: math.MaxInt / 2})
	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted := 0
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				p, err := c.Acquire(context.Background(), AdmissionRequest{Tenant: "t", EstimatedTokens: 5})
				if err != nil {
					var ae *AdmissionError
					if !errors.As(err, &ae) || ae.Reason != AdmissionConcurrency {
						t.Errorf("unexpected rejection: %v", err)
					}
					continue
				}
				if usage := c.Snapshot("t"); usage.InFlight > 4 {
					t.Errorf("in-flight exceeded limit: %#v", usage)
				}
				_ = p.Settle(3, 0)
				_ = p.Settle(3, 0) // second settle is a no-op
				mu.Lock()
				admitted++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	usage := c.Snapshot("t")
	if usage.InFlight != 0 || usage.Tokens != admitted*3 {
		t.Fatalf("usage=%#v admitted=%d", usage, admitted)
	}
}

func TestAdmissionPermitNilAndContextHandling(t *testing.T) {
	var p *AdmissionPermit
	if err := p.Settle(1, 1); err != nil {
		t.Fatal(err)
	}
	if tokens, cost := p.ReservedUsage(); tokens != 0 || cost != 0 {
		t.Fatal("nil permit reported reservation")
	}
	p.Release()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := NewAdmissionController(nil)
	if _, err := c.Acquire(ctx, AdmissionRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	permit, err := c.Acquire(context.Background(), AdmissionRequest{EstimatedTokens: -5, EstimatedCostUSD: -1})
	if err != nil {
		t.Fatal(err)
	}
	if tokens, cost := permit.ReservedUsage(); tokens != 0 || cost != 0 {
		t.Fatalf("negative estimate reserved: %d %f", tokens, cost)
	}
	permit.Release()
	if usage := c.Snapshot("default"); usage.InFlight != 0 || usage.Tokens != 0 {
		t.Fatalf("usage after release = %#v", usage)
	}
}

func TestAdmissionErrorPublicMapping(t *testing.T) {
	for reason, code := range map[AdmissionReason]string{
		AdmissionRequests: "request_limit_exceeded", AdmissionConcurrency: "concurrency_limit_exceeded",
		AdmissionTokens: "token_budget_exceeded", AdmissionCost: "cost_budget_exceeded",
	} {
		err := &AdmissionError{Tenant: "t", Reason: reason}
		got, _, status := err.PublicError()
		if got != code || status != 429 || !errors.Is(err, ErrAdmissionRejected) || err.Error() == "" {
			t.Fatalf("%s -> %s %d", reason, got, status)
		}
	}
}
