package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOpenAICompatibleRejectsOversizedChatResponse(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, _ = w.Write([]byte(strings.Repeat("x", 128)))
	}))
	defer server.Close()

	_, err := (OpenAICompatible{
		BaseURL:          server.URL,
		Model:            "test-model",
		MaxResponseBytes: 32,
		MaxRetries:       2,
	}).Chat(context.Background(), []Message{{Role: "user", Content: "hi"}})
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("error = %v, want ErrResponseTooLarge", err)
	}
	if requests != 1 {
		t.Fatalf("oversized response was retried %d times", requests)
	}
}

func TestProviderErrorPublicMessageDoesNotExposeUpstreamDetail(t *testing.T) {
	err := &Error{
		Op:     "chat",
		Status: http.StatusUnauthorized,
		Kind:   ErrorClient,
		Err:    errors.New("Authorization: Bearer secret-token; postgres://user:pass@db/app"),
	}
	code, message, status := err.PublicError()
	if code != "provider_rejected" || message != "model provider rejected the request" || status != http.StatusBadGateway {
		t.Fatalf("public error = %q %q %d", code, message, status)
	}
	if strings.Contains(message, "secret-token") || strings.Contains(message, "postgres://") {
		t.Fatalf("public provider message leaked detail: %q", message)
	}
}

func TestOpenAICompatibleRejectsOversizedStreamError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(strings.Repeat("x", 128)))
	}))
	defer server.Close()

	_, err := (OpenAICompatible{BaseURL: server.URL, Model: "test-model", MaxResponseBytes: 32}).ChatStream(
		context.Background(), []Message{{Role: "user", Content: "hi"}}, func(string) error { return nil },
	)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("error = %v, want ErrResponseTooLarge", err)
	}
}

func TestOpenAICompatibleDoesNotRetryClientError(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"bad request"}`))
	}))
	defer server.Close()

	_, err := (OpenAICompatible{BaseURL: server.URL, Model: "test", MaxRetries: 3}).Chat(
		context.Background(), []Message{{Role: "user", Content: "hi"}},
	)
	var providerErr *Error
	if !errors.As(err, &providerErr) || providerErr.Kind != ErrorClient || providerErr.Attempts != 1 {
		t.Fatalf("error = %#v", err)
	}
	if requests != 1 {
		t.Fatalf("400 response was retried: requests=%d", requests)
	}
}

func TestOpenAICompatibleHonorsRetryAfterWithinTotalDeadline(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := (OpenAICompatible{BaseURL: server.URL, Model: "test", MaxRetries: 3, RetryBackoff: time.Nanosecond}).Chat(
		ctx, []Message{{Role: "user", Content: "hi"}},
	)
	var providerErr *Error
	if !errors.As(err, &providerErr) || providerErr.Kind != ErrorTimeout || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %#v", err)
	}
	if requests != 1 {
		t.Fatalf("request retried before Retry-After elapsed: requests=%d", requests)
	}
}

func TestRetryAfterParsesSecondsAndHTTPDate(t *testing.T) {
	now := time.Date(2026, time.September, 22, 12, 0, 0, 0, time.UTC)
	if got := parseRetryAfter("2", now); got != 2*time.Second {
		t.Fatalf("seconds Retry-After = %v", got)
	}
	if got := parseRetryAfter(now.Add(3*time.Second).Format(http.TimeFormat), now); got != 3*time.Second {
		t.Fatalf("date Retry-After = %v", got)
	}
}

func TestOpenAICompatibleChatUsesOpenAIWireFormat(t *testing.T) {
	var requestBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("authorization = %q", got)
		}
		if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model":"response-model",
			"choices":[{"message":{"role":"assistant","content":"你好"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}
		}`))
	}))
	defer server.Close()

	got, err := OpenAICompatible{BaseURL: server.URL, APIKey: "test-key", Model: "test-model"}.Chat(
		context.Background(),
		[]Message{{Role: "user", Content: "hi"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content != "你好" {
		t.Fatalf("response = %#v", got)
	}
	if got.Model != "response-model" || got.FinishReason != "stop" {
		t.Fatalf("unexpected metadata: %#v", got)
	}
	if got.Usage != (Usage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10}) {
		t.Fatalf("unexpected usage: %#v", got.Usage)
	}
	if requestBody["model"] != "test-model" {
		t.Errorf("model = %#v", requestBody["model"])
	}
	messages, ok := requestBody["messages"].([]any)
	if !ok || len(messages) != 1 {
		t.Fatalf("messages = %#v", requestBody["messages"])
	}
	encoded, _ := json.Marshal(messages[0])
	var message struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(encoded, &message); err != nil {
		t.Fatal(err)
	}
	if message.Role != "user" || message.Content != "hi" {
		t.Fatalf("message wire format = %s", encoded)
	}
}

func TestOpenAICompatibleChatRetriesServerErrors(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer server.Close()

	got, err := OpenAICompatible{
		BaseURL:      server.URL,
		Model:        "test-model",
		MaxRetries:   1,
		RetryBackoff: time.Nanosecond,
	}.Chat(
		context.Background(),
		[]Message{{Role: "user", Content: "hi"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content != "ok" || requests != 2 {
		t.Fatalf("response = %#v, requests = %d", got, requests)
	}
}

func TestOpenAICompatibleChatStreamConsumesDeltas(t *testing.T) {
	var requestBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"你\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"model\":\"response-model\",\"choices\":[{\"delta\":{\"content\":\"好\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":2,\"total_tokens\":9}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	var output strings.Builder
	result, err := OpenAICompatible{BaseURL: server.URL, Model: "test-model"}.ChatStream(
		context.Background(),
		[]Message{{Role: "user", Content: "hi"}},
		func(delta string) error {
			output.WriteString(delta)
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if output.String() != "你好" || result.Content != "你好" {
		t.Fatalf("stream output = %q", output.String())
	}
	if result.Model != "response-model" || result.FinishReason != "stop" {
		t.Fatalf("unexpected stream metadata: %#v", result)
	}
	if result.Usage != (Usage{PromptTokens: 7, CompletionTokens: 2, TotalTokens: 9}) {
		t.Fatalf("unexpected stream usage: %#v", result.Usage)
	}
	if requestBody["stream"] != true {
		t.Fatalf("stream was not requested: %#v", requestBody)
	}
	streamOptions, ok := requestBody["stream_options"].(map[string]any)
	if !ok || streamOptions["include_usage"] != true {
		t.Fatalf("stream options = %#v", requestBody["stream_options"])
	}
}

func TestOpenAICompatibleChatStreamRetriesServerErrors(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	var output strings.Builder
	_, err := OpenAICompatible{
		BaseURL:      server.URL,
		Model:        "test-model",
		MaxRetries:   1,
		RetryBackoff: time.Nanosecond,
	}.ChatStream(
		context.Background(),
		[]Message{{Role: "user", Content: "hi"}},
		func(delta string) error {
			output.WriteString(delta)
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if output.String() != "ok" || requests != 2 {
		t.Fatalf("output = %q, requests = %d", output.String(), requests)
	}
}

func TestOpenAICompatibleChatDecodesToolCalls(t *testing.T) {
	var requestBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		_, _ = w.Write([]byte(`{
			"model":"response-model",
			"choices":[{
				"message":{
					"role":"assistant",
					"tool_calls":[{
						"id":"call-1",
						"type":"function",
						"function":{"name":"current_time","arguments":"{}"}
					}]
				},
				"finish_reason":"tool_calls"
			}]
		}`))
	}))
	defer server.Close()

	result, err := OpenAICompatible{BaseURL: server.URL, Model: "test-model"}.ChatWithOptions(
		context.Background(),
		[]Message{{Role: "user", Content: "现在几点"}},
		ChatOptions{Tools: []Tool{{
			Name:        "current_time",
			Description: "Get the current UTC time",
			Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
		}}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if result.Content != "" || result.FinishReason != "tool_calls" || len(result.ToolCalls) != 1 {
		t.Fatalf("unexpected result: %#v", result)
	}
	call := result.ToolCalls[0]
	if call.ID != "call-1" || call.Type != "function" || call.Function.Name != "current_time" || call.Function.Arguments != "{}" {
		t.Fatalf("unexpected tool call: %#v", call)
	}
	tools, ok := requestBody["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("tools = %#v", requestBody["tools"])
	}
	function, ok := tools[0].(map[string]any)["function"].(map[string]any)
	if !ok || function["name"] != "current_time" || function["description"] != "Get the current UTC time" {
		t.Fatalf("function tool = %#v", tools[0])
	}
	parameters, ok := function["parameters"].(map[string]any)
	if !ok || parameters["type"] != "object" {
		t.Fatalf("parameters = %#v", function["parameters"])
	}
}

func TestOpenAICompatibleChatStreamAggregatesToolCalls(t *testing.T) {
	var requestBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"model":"response-model","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call-1","type":"function","function":{"name":"current_time","arguments":"{\"format\":"}}]}}]}`)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"rfc3339\"}"}}]}}]}`)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"finish_reason":"tool_calls"}]}`)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	result, err := OpenAICompatible{BaseURL: server.URL, Model: "test-model"}.ChatStreamWithOptions(
		context.Background(),
		[]Message{{Role: "user", Content: "现在几点"}},
		func(string) error { return nil },
		ChatOptions{Tools: []Tool{{
			Name:        "current_time",
			Description: "Get the current UTC time",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"format":{"type":"string"}}}`),
		}}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.ToolCalls) != 1 {
		t.Fatalf("tool calls = %#v", result.ToolCalls)
	}
	call := result.ToolCalls[0]
	if call.ID != "call-1" || call.Function.Name != "current_time" || call.Function.Arguments != `{"format":"rfc3339"}` {
		t.Fatalf("unexpected aggregated call: %#v", call)
	}
	if _, ok := requestBody["tools"].([]any); !ok {
		t.Fatalf("tools were not sent: %#v", requestBody["tools"])
	}
}

func TestOpenAICompatibleChatHonorsRequestTimeout(t *testing.T) {
	transport := &blockingRoundTripper{started: make(chan struct{})}

	_, err := OpenAICompatible{
		BaseURL:        "https://unit.test",
		Model:          "test-model",
		RequestTimeout: time.Millisecond,
		HTTPClient:     &http.Client{Transport: transport},
	}.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}})
	if err == nil {
		t.Fatal("expected timeout error")
	}
}

type blockingRoundTripper struct {
	started chan struct{}
	once    sync.Once
}

func (b *blockingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	b.once.Do(func() { close(b.started) })
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestOpenAICompatibleRequiresConfiguration(t *testing.T) {
	if _, err := (OpenAICompatible{}).Chat(context.Background(), nil); err == nil {
		t.Fatal("expected Chat configuration error")
	}
	if _, err := (OpenAICompatible{}).ChatStream(context.Background(), nil, nil); err == nil {
		t.Fatal("expected ChatStream configuration error")
	}
}
