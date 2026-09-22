package tool

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestCurrentTimeReturnsTimestamp(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(CurrentTime()); err != nil {
		t.Fatal(err)
	}

	output, err := registry.Invoke(context.Background(), "current_time", json.RawMessage(`{"format":"RFC1123"}`))
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Format   string `json:"format"`
		Time     string `json:"time"`
		Timezone string `json:"timezone"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		t.Fatal(err)
	}
	if result.Format != time.RFC1123 {
		t.Fatalf("format = %q", result.Format)
	}
	if result.Timezone != "UTC" {
		t.Fatalf("timezone = %q", result.Timezone)
	}
	if _, err := time.Parse(time.RFC1123, result.Time); err != nil {
		t.Fatalf("time = %q: %v", result.Time, err)
	}
}

func TestCurrentTimeSupportsTimezone(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(CurrentTime()); err != nil {
		t.Fatal(err)
	}

	output, err := registry.Invoke(context.Background(), "current_time", json.RawMessage(`{"timezone":"Asia/Shanghai"}`))
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Time     string `json:"time"`
		Timezone string `json:"timezone"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		t.Fatal(err)
	}
	if result.Timezone != "Asia/Shanghai" {
		t.Fatalf("timezone = %q", result.Timezone)
	}
	if _, err := time.Parse(time.RFC3339, result.Time); err != nil {
		t.Fatalf("time = %q: %v", result.Time, err)
	}
}
