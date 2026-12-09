package reliability

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func BenchmarkAdmissionAcquireSettle(b *testing.B) {
	c := NewAdmissionController(nil, AdmissionLimit{MaxConcurrent: 1 << 20, MaxTokens: 1 << 50, MaxCostUSD: 1e12})
	ctx := context.Background()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		p, err := c.Acquire(ctx, AdmissionRequest{Tenant: "t", EstimatedTokens: 10, EstimatedCostUSD: .001})
		if err != nil {
			b.Fatal(err)
		}
		_ = p.Settle(8, .001)
	}
}

// BenchmarkAdmissionRequestWindow exercises the sliding request window with a
// full window of hits, which is the steady state for busy tenants.
func BenchmarkAdmissionRequestWindow(b *testing.B) {
	c := NewAdmissionController(nil, AdmissionLimit{Requests: 1000, Window: time.Second})
	now := time.Unix(0, 0)
	c.now = func() time.Time { return now }
	ctx := context.Background()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		now = now.Add(time.Millisecond)
		p, err := c.Acquire(ctx, AdmissionRequest{Tenant: "t"})
		if err != nil {
			b.Fatal(err)
		}
		_ = p.Settle(0, 0)
	}
}

func BenchmarkAdmissionParallel(b *testing.B) {
	c := NewAdmissionController(nil, AdmissionLimit{Requests: 1 << 30, MaxConcurrent: 1 << 20, MaxTokens: 1 << 50})
	ctx := context.Background()
	var next int64
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		tenant := "tenant-" + strconv.FormatInt(atomic.AddInt64(&next, 1)%8, 10)
		for pb.Next() {
			p, err := c.Acquire(ctx, AdmissionRequest{Tenant: tenant, EstimatedTokens: 10})
			if err != nil {
				b.Fatal(err)
			}
			_ = p.Settle(10, 0)
		}
	})
}
