package telemetry

import (
	"context"
	"testing"

	"github.com/cortexgo/cortexgo/internal/provider"
)

type recorder struct{ event ModelEvent }

func (r *recorder) RecordModel(_ context.Context, event ModelEvent) { r.event = event }

func TestCostRates(t *testing.T) {
	r := &recorder{}
	m := CostMonitor{Recorder: r, Rates: map[string]CostRates{"m": {PromptPer1KUSD: 1, CompletionPer1KUSD: 2}}}
	m.Record(context.Background(), ModelEvent{Model: "m", Usage: provider.Usage{PromptTokens: 500, CompletionTokens: 250}})
	if r.event.CostUSD != 1 {
		t.Fatalf("cost=%v", r.event.CostUSD)
	}
}

func TestCostMonitorKeepsCostForUnknownModelAndToleratesNilRecorder(t *testing.T) {
	r := &recorder{}
	CostMonitor{Recorder: r}.Record(context.Background(), ModelEvent{Model: "unknown", CostUSD: 0.5})
	if r.event.CostUSD != 0.5 {
		t.Fatalf("cost=%v, want caller-provided cost", r.event.CostUSD)
	}
	CostMonitor{}.Record(context.Background(), ModelEvent{Model: "m"})
}
