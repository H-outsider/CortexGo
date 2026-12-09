package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/memory"
	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/tool"
)

// A model without streaming support used to return an empty Content from
// ChatStream and never invoke onDelta, although the reply was persisted.
func TestChatStreamFallsBackToNonStreamingModel(t *testing.T) {
	store := memory.NewInMemory()
	model := &captureModel{result: provider.ChatResult{Content: "plain reply", Model: "plain", FinishReason: "stop"}}
	var output strings.Builder
	result, err := New(model, store).ChatStreamWithResult(context.Background(), "fallback", "hi", func(delta string) error {
		output.WriteString(delta)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Content != "plain reply" || output.String() != "plain reply" {
		t.Fatalf("result = %#v output = %q", result, output.String())
	}
	history, _ := store.List(context.Background(), "fallback")
	if len(history) != 2 || history[1].Content != "plain reply" {
		t.Fatalf("history = %#v", history)
	}
}

func TestChatStreamFallbackPropagatesCallbackError(t *testing.T) {
	store := memory.NewInMemory()
	model := &captureModel{result: provider.ChatResult{Content: "plain reply"}}
	sentinel := errors.New("client gone")
	_, err := New(model, store).ChatStream(context.Background(), "fallback-err", "hi", func(string) error { return sentinel })
	if !errors.Is(err, sentinel) {
		t.Fatalf("err = %v", err)
	}
	if history, _ := store.List(context.Background(), "fallback-err"); len(history) != 0 {
		t.Fatalf("history persisted after callback failure: %#v", history)
	}
}

// ctxIgnoringToolModel requests a tool once and then answers, ignoring ctx.
type ctxIgnoringToolModel struct{ calls int }

func (m *ctxIgnoringToolModel) Chat(_ context.Context, messages []provider.Message) (provider.ChatResult, error) {
	m.calls++
	if messages[len(messages)-1].Role == "tool" {
		return provider.ChatResult{Content: "final"}, nil
	}
	return provider.ChatResult{ToolCalls: []provider.ToolCall{{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "work", Arguments: "{}"}}}}, nil
}

func registryWith(t *testing.T, name string, handler func(context.Context, json.RawMessage) (json.RawMessage, error)) *tool.Registry {
	t.Helper()
	registry := tool.NewRegistry()
	if err := registry.Register(tool.Definition{Name: name, Description: "test tool", InputSchema: json.RawMessage(`{"type":"object"}`), Handler: handler}); err != nil {
		t.Fatal(err)
	}
	return registry
}

// Cancellation that happens during tool execution must stop the ReAct loop
// instead of issuing another model call and persisting its answer.
func TestCancellationDuringToolStopsLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	registry := registryWith(t, "work", func(context.Context, json.RawMessage) (json.RawMessage, error) {
		cancel()
		return json.RawMessage(`{}`), nil
	})
	store := memory.NewInMemory()
	model := &ctxIgnoringToolModel{}
	_, err := New(model, store, WithTools(registry)).Chat(ctx, "cancel-tool", "go")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if model.calls != 1 {
		t.Fatalf("model called after cancellation: calls=%d", model.calls)
	}
	if history, _ := store.List(context.Background(), "cancel-tool"); len(history) != 0 {
		t.Fatalf("history persisted after cancellation: %#v", history)
	}
}

// With a free lock and an already-canceled context, select used to pick
// between the two ready cases at random and sometimes granted the lock.
func TestLocalSessionLockerRejectsCanceledContext(t *testing.T) {
	locker := NewLocalSessionLocker()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < 200; i++ {
		release, err := locker.Acquire(ctx, "key")
		if err == nil {
			release()
			t.Fatalf("iteration %d: lock granted for canceled context", i)
		}
	}
	if len(locker.locks) != 0 {
		t.Fatalf("lock entries leaked: %d", len(locker.locks))
	}
}

func TestLocalSessionLockerReleaseIsIdempotent(t *testing.T) {
	locker := NewLocalSessionLocker()
	release, err := locker.Acquire(context.Background(), "key")
	if err != nil {
		t.Fatal(err)
	}
	release()
	release()
	if len(locker.locks) != 0 {
		t.Fatalf("entries = %d", len(locker.locks))
	}
	again, err := locker.Acquire(context.Background(), "key")
	if err != nil {
		t.Fatal(err)
	}
	again()
	if empty, err := locker.Acquire(context.Background(), ""); err != nil {
		t.Fatal(err)
	} else {
		empty()
	}
}

func summaryHistory() []provider.Message {
	return []provider.Message{
		{Role: "system", Content: "Conversation summary:\nearlier"},
		{Role: "user", Content: "look it up"},
		{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "lookup", Arguments: "{}"}}}},
		{Role: "tool", ToolCallID: "c1", Content: `{"found":true}`},
		{Role: "assistant", Content: "found it"},
	}
}

func assertNoOrphanToolResults(t *testing.T, messages []provider.Message) {
	t.Helper()
	pending := map[string]bool{}
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			pending[call.ID] = true
		}
		if message.Role == "tool" && !pending[message.ToolCallID] {
			t.Fatalf("tool result %q has no preceding tool call: %#v", message.ToolCallID, messages)
		}
	}
}

// Trimming a summarized history must not keep a tool result whose assistant
// tool-call message was dropped; OpenAI-compatible APIs reject such requests.
func TestSummaryCompactionDoesNotOrphanToolResults(t *testing.T) {
	compacted, err := compactHistory(context.Background(), summaryHistory(), 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertNoOrphanToolResults(t, compacted)
	if len(compacted) > 3 || compacted[0].Role != "system" || compacted[len(compacted)-1].Content != "found it" {
		t.Fatalf("compacted = %#v", compacted)
	}

	history := summaryHistory()
	budget := memory.EstimateTokens(history[:1]) + memory.EstimateTokens(history[3:])
	compacted, err = compactTokenHistory(context.Background(), history, budget, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertNoOrphanToolResults(t, compacted)
	if memory.EstimateTokens(compacted) > budget || compacted[len(compacted)-1].Content != "found it" {
		t.Fatalf("compacted = %#v", compacted)
	}
}

func TestCompactTokenHistoryErrors(t *testing.T) {
	if _, err := compactTokenHistory(context.Background(), nil, 0, nil); err == nil {
		t.Fatal("expected error for non-positive budget")
	}
	history := summaryHistory()
	if _, err := compactTokenHistory(context.Background(), history, 1, nil); err == nil {
		t.Fatal("expected error when the summary alone exceeds the budget")
	}
	if _, err := compactHistory(context.Background(), history, 0, nil); err == nil {
		t.Fatal("expected error for non-positive limit")
	}
}

func TestToolTimeoutIsReportedToModel(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	registry := registryWith(t, "work", func(context.Context, json.RawMessage) (json.RawMessage, error) {
		<-release // ignores ctx on purpose
		return json.RawMessage(`{}`), nil
	})
	var audited atomic.Value
	model := &ctxIgnoringToolModel{}
	a := New(model, memory.NewInMemory(), WithTools(registry), WithToolTimeout(10*time.Millisecond),
		WithToolAuditLogger(func(_ context.Context, event ToolAuditEvent) { audited.Store(event) }))
	content, err := a.Chat(context.Background(), "timeout", "go")
	if err != nil || content != "final" {
		t.Fatalf("content = %q err = %v", content, err)
	}
	event, _ := audited.Load().(ToolAuditEvent)
	if !strings.Contains(event.Error, "deadline") {
		t.Fatalf("audit event = %#v", event)
	}
}

func TestToolDeniedAndUnregisteredErrorsReachModel(t *testing.T) {
	model := &ctxIgnoringToolModel{}
	denied := New(model, memory.NewInMemory(), WithTools(registryWith(t, "work", func(context.Context, json.RawMessage) (json.RawMessage, error) {
		t.Fatal("denied tool executed")
		return nil, nil
	})), WithToolAuthorizer(func(context.Context, string) error { return errors.New("forbidden") }),
		WithToolAuditLogger(func(context.Context, ToolAuditEvent) { panic("audit sink failure") }))
	if content, err := denied.Chat(context.Background(), "denied", "go"); err != nil || content != "final" {
		t.Fatalf("content = %q err = %v", content, err)
	}
	store := memory.NewInMemory()
	if _, err := New(&ctxIgnoringToolModel{}, store).Chat(context.Background(), "no-registry", "go"); err != nil {
		t.Fatal(err)
	}
	history, _ := store.List(context.Background(), "no-registry")
	if len(history) != 4 || !strings.Contains(history[2].Content, "error") {
		t.Fatalf("history = %#v", history)
	}
}

func TestInvalidToolCallsAreRejected(t *testing.T) {
	for name, calls := range map[string][]provider.ToolCall{
		"missing id":   {{Type: "function", Function: provider.ToolCallFunction{Name: "x"}}},
		"duplicate id": {{ID: "a", Type: "function", Function: provider.ToolCallFunction{Name: "x"}}, {ID: "a", Type: "function", Function: provider.ToolCallFunction{Name: "x"}}},
		"bad type":     {{ID: "a", Type: "custom", Function: provider.ToolCallFunction{Name: "x"}}},
		"no name":      {{ID: "a", Type: "function"}},
		"bad json":     {{ID: "a", Type: "function", Function: provider.ToolCallFunction{Name: "x", Arguments: "{"}}},
	} {
		model := &captureModel{result: provider.ChatResult{ToolCalls: calls}}
		if _, err := New(model, memory.NewInMemory()).Chat(context.Background(), "invalid", "go"); err == nil {
			t.Fatalf("%s: expected error", name)
		}
	}
}

type failingModel struct{ err error }

func (m failingModel) Chat(context.Context, []provider.Message) (provider.ChatResult, error) {
	return provider.ChatResult{}, m.err
}

func TestModelErrorIsReturnedAndNotPersisted(t *testing.T) {
	sentinel := errors.New("upstream down")
	store := memory.NewInMemory()
	if _, err := New(failingModel{err: sentinel}, store).Chat(context.Background(), "fail", "hi"); !errors.Is(err, sentinel) {
		t.Fatalf("err = %v", err)
	}
	if history, _ := store.List(context.Background(), "fail"); len(history) != 0 {
		t.Fatalf("history = %#v", history)
	}
}
