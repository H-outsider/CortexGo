package tool

import (
	"context"
	"encoding/json"
	"testing"
)

func BenchmarkRegistryInvoke(b *testing.B) {
	registry := NewRegistry()
	if err := registry.Register(Definition{
		Name:        "search",
		Description: "Search documents",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"limit":{"type":"integer"},"tags":{"type":"array","items":{"type":"string"}},"mode":{"type":"string","enum":["fast","full"]}},"required":["query"],"additionalProperties":false}`),
		Handler: func(context.Context, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"hits":[]}`), nil
		},
	}); err != nil {
		b.Fatal(err)
	}
	input := json.RawMessage(`{"query":"golang agents","limit":5,"tags":["a","b","c"],"mode":"fast"}`)
	ctx := context.Background()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := registry.Invoke(ctx, "search", input); err != nil {
			b.Fatal(err)
		}
	}
}
