package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/feishu"
	"github.com/cortexgo/cortexgo/internal/memory"
	"github.com/cortexgo/cortexgo/internal/provider"
)

func envMap(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func discardLogger() *log.Logger { return log.New(io.Discard, "", 0) }

func TestNewModelRequiresExplicitProvider(t *testing.T) {
	_, err := newModel(envMap(nil), discardLogger())
	if err == nil || !strings.Contains(err.Error(), "CORTEXGO_PROVIDER") {
		t.Fatalf("err = %v", err)
	}
}

func TestNewModelAllowsExplicitEcho(t *testing.T) {
	model, err := newModel(envMap(map[string]string{"CORTEXGO_PROVIDER": " Echo "}), discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := model.(provider.Echo); !ok {
		t.Fatalf("model = %#v", model)
	}
}

func TestNewModelUsesOpenAIBaseURLDefault(t *testing.T) {
	model, err := newModel(envMap(map[string]string{
		"CORTEXGO_PROVIDER": "openai",
		"CORTEXGO_API_KEY":  "test-key",
		"CORTEXGO_MODEL":    "test-model",
	}), discardLogger())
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

func TestNewModelPresetsAndTransportOptions(t *testing.T) {
	for _, name := range []string{"deepseek", "glm", "qwen", "groq"} {
		model, err := newModel(envMap(map[string]string{
			"CORTEXGO_PROVIDER":      name,
			"CORTEXGO_API_KEY":       "k",
			"CORTEXGO_MAX_RETRIES":   "5",
			"CORTEXGO_RETRY_BACKOFF": "1s",
			"CORTEXGO_TIMEOUT":       "bogus",
		}), discardLogger())
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		compatible := model.(provider.OpenAICompatible)
		if compatible.APIKey != "k" || compatible.Model == "" || compatible.BaseURL == "" {
			t.Fatalf("%s: %#v", name, compatible)
		}
		if compatible.MaxRetries != 5 || compatible.RetryBackoff != time.Second || compatible.RequestTimeout != 120*time.Second || compatible.Logger == nil {
			t.Fatalf("%s: transport options = %#v", name, compatible)
		}
	}
}

func TestNewModelValidation(t *testing.T) {
	cases := map[string]map[string]string{
		"CORTEXGO_API_KEY":  {"CORTEXGO_PROVIDER": "openai", "CORTEXGO_MODEL": "m"},
		"CORTEXGO_MODEL":    {"CORTEXGO_PROVIDER": "openai", "CORTEXGO_API_KEY": "k"},
		"CORTEXGO_BASE_URL": {"CORTEXGO_PROVIDER": "compatible", "CORTEXGO_MODEL": "m"},
		"unsupported":       {"CORTEXGO_PROVIDER": "nope"},
	}
	for _, name := range []string{"deepseek", "glm", "qwen", "groq"} {
		cases[name+" provider requires CORTEXGO_API_KEY"] = map[string]string{"CORTEXGO_PROVIDER": name}
	}
	for want, env := range cases {
		if _, err := newModel(envMap(env), discardLogger()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("env %v: err = %v, want mention of %q", env, err, want)
		}
	}
	model, err := newModel(envMap(map[string]string{"CORTEXGO_PROVIDER": "compatible", "CORTEXGO_BASE_URL": "http://x", "CORTEXGO_MODEL": "m"}), discardLogger())
	if err != nil || model.(provider.OpenAICompatible).BaseURL != "http://x" {
		t.Fatalf("compatible: %#v %v", model, err)
	}
}

func TestFeishuSystemPromptIncludesExtraPrompt(t *testing.T) {
	prompt := feishuSystemPrompt(envMap(map[string]string{"CORTEXGO_FEISHU_EXTRA_PROMPT": "回答时优先结合内部知识库。"}))
	if !strings.Contains(prompt, defaultFeishuSystemPrompt) || !strings.Contains(prompt, "回答时优先结合内部知识库。") {
		t.Fatalf("prompt = %q", prompt)
	}
	if feishuSystemPrompt(envMap(nil)) != defaultFeishuSystemPrompt {
		t.Fatal("default prompt changed without extra prompt")
	}
}

func TestDefaultPromptHasConsistentIndentation(t *testing.T) {
	for _, line := range strings.Split(defaultFeishuSystemPrompt, "\n") {
		if strings.HasPrefix(line, "\t") {
			t.Fatalf("prompt line has stray indentation: %q", line)
		}
	}
}

func TestNewMemoryStoreUsesFileWhenConfigured(t *testing.T) {
	store, err := newMemoryStore(envMap(nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store.(*memory.FileStore); ok {
		t.Fatal("expected in-memory store by default")
	}
	path := filepath.Join(t.TempDir(), "memory.json")
	store, err = newMemoryStore(envMap(map[string]string{"CORTEXGO_MEMORY_FILE": path}))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store.(*memory.FileStore); !ok {
		t.Fatalf("store = %T", store)
	}
}

func TestRunPassesCredentialsAndAgentToStart(t *testing.T) {
	var buf bytes.Buffer
	var gotID, gotSecret string
	var gotAgent feishu.ChatAgent
	start := func(_ context.Context, appID, appSecret string, chatAgent feishu.ChatAgent, _ *log.Logger) error {
		gotID, gotSecret, gotAgent = appID, appSecret, chatAgent
		return nil
	}
	env := envMap(map[string]string{"CORTEXGO_PROVIDER": "echo", "FEISHU_APP_ID": "cli_x", "FEISHU_APP_SECRET": "s3cr3t"})
	if err := run(context.Background(), env, log.New(&buf, "", 0), start); err != nil {
		t.Fatal(err)
	}
	if gotID != "cli_x" || gotSecret != "s3cr3t" || gotAgent == nil {
		t.Fatalf("start got id=%q secret=%q agent=%v", gotID, gotSecret, gotAgent)
	}
	if strings.Contains(buf.String(), "s3cr3t") {
		t.Fatalf("secret leaked into logs: %s", buf.String())
	}
	reply, err := gotAgent.ChatWithResult(context.Background(), "s", "ping")
	if err != nil || reply.Content == "" {
		t.Fatalf("wired agent reply=%#v err=%v", reply, err)
	}
}

func TestRunReturnsConfigurationErrors(t *testing.T) {
	called := false
	start := func(context.Context, string, string, feishu.ChatAgent, *log.Logger) error { called = true; return nil }
	if err := run(context.Background(), envMap(nil), discardLogger(), start); err == nil || called {
		t.Fatalf("err=%v called=%t", err, called)
	}
	startErr := errors.New("boom")
	failing := func(context.Context, string, string, feishu.ChatAgent, *log.Logger) error { return startErr }
	if err := run(context.Background(), envMap(map[string]string{"CORTEXGO_PROVIDER": "echo"}), discardLogger(), failing); !errors.Is(err, startErr) {
		t.Fatalf("err = %v", err)
	}
}

// SIGINT/SIGTERM cancel ctx; the long connection then returns the context
// error. That is a clean shutdown and must not exit non-zero via log.Fatal.
func TestRunTreatsCancellationAsCleanShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	env := envMap(map[string]string{"CORTEXGO_PROVIDER": "echo", "FEISHU_APP_ID": "cli_x", "FEISHU_APP_SECRET": "secret"})
	if err := run(ctx, env, discardLogger(), feishu.StartLongConnection); err != nil {
		t.Fatalf("run after cancellation = %v, want nil", err)
	}
}
