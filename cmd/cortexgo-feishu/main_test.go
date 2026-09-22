package main

import (
	"strings"
	"testing"

	"github.com/cortexgo/cortexgo/internal/provider"
)

func TestNewModelRequiresExplicitProvider(t *testing.T) {
	clearModelEnv(t)

	_, err := newModel()
	if err == nil || !strings.Contains(err.Error(), "CORTEXGO_PROVIDER") {
		t.Fatalf("err = %v", err)
	}
}

func TestNewModelAllowsExplicitEcho(t *testing.T) {
	clearModelEnv(t)
	t.Setenv("CORTEXGO_PROVIDER", "echo")

	model, err := newModel()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := model.(provider.Echo); !ok {
		t.Fatalf("model = %#v", model)
	}
}

func TestNewModelUsesOpenAIBaseURLDefault(t *testing.T) {
	clearModelEnv(t)
	t.Setenv("CORTEXGO_PROVIDER", "openai")
	t.Setenv("CORTEXGO_API_KEY", "test-key")
	t.Setenv("CORTEXGO_MODEL", "test-model")

	model, err := newModel()
	if err != nil {
		t.Fatal(err)
	}
	compatible, ok := model.(provider.OpenAICompatible)
	if !ok {
		t.Fatalf("model = %#v", model)
	}
	if compatible.BaseURL != "https://api.openai.com" || compatible.APIKey != "test-key" || compatible.Model != "test-model" {
		t.Fatalf("compatible = %#v", compatible)
	}
}

func TestFeishuSystemPromptIncludesExtraPrompt(t *testing.T) {
	t.Setenv("CORTEXGO_FEISHU_EXTRA_PROMPT", "回答时优先结合内部知识库。")

	prompt := feishuSystemPrompt()
	if !strings.Contains(prompt, defaultFeishuSystemPrompt) || !strings.Contains(prompt, "回答时优先结合内部知识库。") {
		t.Fatalf("prompt = %q", prompt)
	}
}

func clearModelEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"CORTEXGO_PROVIDER",
		"CORTEXGO_BASE_URL",
		"CORTEXGO_API_KEY",
		"CORTEXGO_MODEL",
		"CORTEXGO_MAX_RETRIES",
		"CORTEXGO_RETRY_BACKOFF",
		"CORTEXGO_TIMEOUT",
	} {
		t.Setenv(key, "")
	}
}
