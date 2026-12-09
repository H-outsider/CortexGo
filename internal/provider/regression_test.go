package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func sseServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func streamTest(t *testing.T, server *httptest.Server) (ChatResult, string, error) {
	t.Helper()
	var output string
	result, err := OpenAICompatible{BaseURL: server.URL, Model: "m"}.ChatStream(
		context.Background(), []Message{{Role: "user", Content: "hi"}},
		func(delta string) error { output += delta; return nil },
	)
	return result, output, err
}

// SSE allows one event's data to span several "data:" lines which must be
// joined with "\n" before decoding.
func TestChatStreamJoinsMultiLineDataEvents(t *testing.T) {
	server := sseServer(t, "data: {\"choices\":[{\"delta\":\n"+
		"data: {\"content\":\"a\"}}]}\n\n"+
		": keep-alive comment\n\n"+
		"event: message\n"+
		"data:{\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\n\n"+
		"data: [DONE]\n\n")
	result, output, err := streamTest(t, server)
	if err != nil {
		t.Fatal(err)
	}
	if result.Content != "ab" || output != "ab" {
		t.Fatalf("content = %q output = %q", result.Content, output)
	}
}

func TestChatStreamDispatchesFinalEventWithoutTrailingBlankLine(t *testing.T) {
	server := sseServer(t, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"},\"finish_reason\":\"stop\"}]}")
	result, _, err := streamTest(t, server)
	if err != nil {
		t.Fatal(err)
	}
	if result.Content != "x" || result.FinishReason != "stop" {
		t.Fatalf("result = %#v", result)
	}
}

func TestChatStreamIgnoresEventsAfterDone(t *testing.T) {
	server := sseServer(t, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\ndata: [DONE]\n\ndata: not-json\n\n")
	result, _, err := streamTest(t, server)
	if err != nil || result.Content != "x" {
		t.Fatalf("result = %#v err = %v", result, err)
	}
}

// Some OpenAI-compatible gateways send complete tool calls without an index
// (or reuse index 0). Distinct ids must not be merged into one call.
func TestChatStreamSeparatesToolCallsWithDistinctIDs(t *testing.T) {
	server := sseServer(t,
		`data: {"choices":[{"delta":{"tool_calls":[`+
			`{"id":"a","type":"function","function":{"name":"one","arguments":"{\"x\":1}"}},`+
			`{"id":"b","type":"function","function":{"name":"two","arguments":"{\"y\":2}"}}]}}]}`+"\n\n"+
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c","function":{"name":"three","arguments":"{}"}}]}}]}`+"\n\n"+
			"data: [DONE]\n\n")
	result, _, err := streamTest(t, server)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.ToolCalls) != 3 {
		t.Fatalf("tool calls = %#v", result.ToolCalls)
	}
	for i, want := range []struct{ id, name, args string }{{"a", "one", `{"x":1}`}, {"b", "two", `{"y":2}`}, {"c", "three", `{}`}} {
		got := result.ToolCalls[i]
		if got.ID != want.id || got.Function.Name != want.name || got.Function.Arguments != want.args || got.Type != "function" {
			t.Fatalf("call %d = %#v", i, got)
		}
	}
}

func TestChatStreamOrdersInterleavedToolCallDeltasByIndex(t *testing.T) {
	server := sseServer(t,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"b","function":{"name":"two","arguments":"{\"y\""}}]}}]}`+"\n\n"+
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"one","arguments":"{"}}]}}]}`+"\n\n"+
			`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":":2}"}},{"index":0,"function":{"arguments":"}"}}]}}]}`+"\n\n"+
			"data: [DONE]\n\n")
	result, _, err := streamTest(t, server)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.ToolCalls) != 2 || result.ToolCalls[0].ID != "a" || result.ToolCalls[0].Function.Arguments != "{}" ||
		result.ToolCalls[1].ID != "b" || result.ToolCalls[1].Function.Arguments != `{"y":2}` {
		t.Fatalf("tool calls = %#v", result.ToolCalls)
	}
}

func TestChatStreamReportsAttemptsForFinalNonRetryableStatus(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "bad request", http.StatusBadRequest)
	}))
	defer server.Close()
	_, err := OpenAICompatible{BaseURL: server.URL, Model: "m", MaxRetries: 3, RetryBackoff: time.Nanosecond}.ChatStream(
		context.Background(), []Message{{Role: "user", Content: "hi"}}, func(string) error { return nil })
	var providerErr *Error
	if !errors.As(err, &providerErr) || providerErr.Status != http.StatusBadRequest || providerErr.Attempts != 2 || providerErr.Kind != ErrorClient {
		t.Fatalf("err = %#v", err)
	}
}

func TestPermanentServerStatusesAreNotRetried(t *testing.T) {
	for _, status := range []int{http.StatusNotImplemented, http.StatusHTTPVersionNotSupported} {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			w.WriteHeader(status)
		}))
		p := OpenAICompatible{BaseURL: server.URL, Model: "m", MaxRetries: 2, RetryBackoff: time.Nanosecond}
		_, chatErr := p.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}})
		_, streamErr := p.ChatStream(context.Background(), []Message{{Role: "user", Content: "hi"}}, func(string) error { return nil })
		_, embedErr := p.Embed(context.Background(), []string{"x"})
		server.Close()
		if chatErr == nil || streamErr == nil || embedErr == nil {
			t.Fatalf("status %d: expected errors, got %v %v %v", status, chatErr, streamErr, embedErr)
		}
		if got := requests.Load(); got != 3 {
			t.Fatalf("status %d retried: requests=%d", status, got)
		}
	}
}

// A deadline that fires while the body is being read is a timeout, not an
// invalid upstream response.
func TestChatBodyReadTimeoutIsClassifiedAsTimeout(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[`))
		w.(http.Flusher).Flush()
		<-release
	}))
	defer server.Close()
	defer close(release)
	_, err := OpenAICompatible{BaseURL: server.URL, Model: "m", RequestTimeout: 50 * time.Millisecond}.Chat(
		context.Background(), []Message{{Role: "user", Content: "hi"}})
	var providerErr *Error
	if !errors.As(err, &providerErr) || providerErr.Kind != ErrorTimeout {
		t.Fatalf("err = %#v", err)
	}
}

func TestChatStreamCancellationMidStreamIsClassified(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"))
		w.(http.Flusher).Flush()
		<-release
	}))
	defer server.Close()
	defer close(release)
	ctx, cancel := context.WithCancel(context.Background())
	_, err := OpenAICompatible{BaseURL: server.URL, Model: "m"}.ChatStream(ctx, []Message{{Role: "user", Content: "hi"}},
		func(string) error { cancel(); return nil })
	var providerErr *Error
	if !errors.As(err, &providerErr) || providerErr.Kind != ErrorCanceled {
		t.Fatalf("err = %#v", err)
	}
}

func TestChatStreamCallbackErrorStopsStream(t *testing.T) {
	server := sseServer(t, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\n\n")
	sentinel := errors.New("client gone")
	calls := 0
	_, err := OpenAICompatible{BaseURL: server.URL, Model: "m"}.ChatStream(context.Background(), []Message{{Role: "user", Content: "hi"}},
		func(string) error { calls++; return sentinel })
	if !errors.Is(err, sentinel) || calls != 1 {
		t.Fatalf("err = %v calls = %d", err, calls)
	}
}

func TestChatStreamRejectsMalformedEvent(t *testing.T) {
	server := sseServer(t, "data: {not json}\n\n")
	_, _, err := streamTest(t, server)
	var providerErr *Error
	if !errors.As(err, &providerErr) || providerErr.Kind != ErrorResponse {
		t.Fatalf("err = %#v", err)
	}
}

func TestChatRetryBackoffHonorsCancellation(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	p := OpenAICompatible{BaseURL: server.URL, Model: "m", MaxRetries: 5, RetryBackoff: 5 * time.Second}
	for name, call := range map[string]func() error{
		"chat": func() error { _, err := p.Chat(ctx, []Message{{Role: "user"}}); return err },
		"stream": func() error {
			_, err := p.ChatStream(ctx, []Message{{Role: "user"}}, func(string) error { return nil })
			return err
		},
		"embed": func() error { _, err := p.Embed(ctx, []string{"x"}); return err },
	} {
		err := call()
		var providerErr *Error
		if !errors.As(err, &providerErr) || providerErr.Kind != ErrorTimeout {
			t.Fatalf("%s: err = %#v", name, err)
		}
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("retry backoff ignored cancellation: %s", elapsed)
	}
}

func TestChatNetworkErrorsAreRetried(t *testing.T) {
	transport := &flakyTransport{failures: 2}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"model":"m","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer server.Close()
	transport.next = http.DefaultTransport
	result, err := OpenAICompatible{BaseURL: server.URL, Model: "m", MaxRetries: 2, RetryBackoff: time.Nanosecond, HTTPClient: &http.Client{Transport: transport}}.Chat(
		context.Background(), []Message{{Role: "user", Content: "hi"}})
	if err != nil || result.Content != "ok" || transport.calls != 3 {
		t.Fatalf("result = %#v err = %v calls = %d", result, err, transport.calls)
	}
}

type flakyTransport struct {
	failures int
	calls    int
	next     http.RoundTripper
}

func (f *flakyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.calls++
	if f.calls <= f.failures {
		return nil, fmt.Errorf("connection reset")
	}
	return f.next.RoundTrip(req)
}
