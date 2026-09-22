package main

import (
	"strings"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/provider"
)

func TestNewModelUsesDeepSeekPreset(t *testing.T) {
	model, err := newModel("deepseek", provider.OpenAICompatible{
		APIKey:         "test-key",
		MaxRetries:     3,
		RetryBackoff:   200 * time.Millisecond,
		RequestTimeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	compatible, ok := model.(provider.OpenAICompatible)
	if !ok {
		t.Fatalf("model = %#v", model)
	}
	if compatible.BaseURL != "https://api.deepseek.com" || compatible.APIKey != "test-key" || compatible.Model != "deepseek-chat" {
		t.Fatalf("compatible = %#v", compatible)
	}
	if compatible.MaxRetries != 3 || compatible.RetryBackoff != 200*time.Millisecond || compatible.RequestTimeout != 30*time.Second {
		t.Fatalf("transport options were not applied: %#v", compatible)
	}
}

func TestNewModelRequiresDeepSeekAPIKey(t *testing.T) {
	_, err := newModel("deepseek", provider.OpenAICompatible{})
	if err == nil || !strings.Contains(err.Error(), "CORTEXGO_API_KEY") {
		t.Fatalf("err = %v", err)
	}
}
