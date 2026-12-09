package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/cortexgo/cortexgo/internal/memory"
	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/tool"
)

func BenchmarkEchoChat(b *testing.B) {
	ctx := context.Background()
	for i := 0; i < b.N; i++ {
		a := New(provider.Echo{}, memory.NewInMemory())
		if _, err := a.Chat(ctx, "bench", "hello"); err != nil {
			b.Fatal(err)
		}
	}
}

// benchToolModel requests one tool call on the first round of every run and
// answers on the second, so each Chat performs a full ReAct iteration.
type benchToolModel struct{}

func (benchToolModel) Chat(_ context.Context, messages []provider.Message) (provider.ChatResult, error) {
	if messages[len(messages)-1].Role == "tool" {
		return provider.ChatResult{Content: "done", Model: "bench", FinishReason: "stop"}, nil
	}
	return provider.ChatResult{Model: "bench", FinishReason: "tool_calls", ToolCalls: []provider.ToolCall{{
		ID: "call-1", Type: "function", Function: provider.ToolCallFunction{Name: "search", Arguments: `{"query":"go","limit":3}`},
	}}}, nil
}

func BenchmarkAgentToolLoop(b *testing.B) {
	registry := tool.NewRegistry()
	if err := registry.Register(tool.Definition{
		Name: "search", Description: "Search documents",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"limit":{"type":"integer"}},"required":["query"],"additionalProperties":false}`),
		Handler: func(context.Context, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"hits":["a","b"]}`), nil
		},
	}); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		a := New(benchToolModel{}, memory.NewInMemory(), WithTools(registry), WithSystemPrompt("be brief"))
		if _, err := a.Chat(ctx, "bench", "find"); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkAgentLongHistory measures history loading, token-budget checks and
// model message construction for a session that is already long.
func BenchmarkAgentLongHistory(b *testing.B) {
	ctx := context.Background()
	seed := make([]provider.Message, 0, 200)
	for i := 0; i < 200; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		seed = append(seed, provider.Message{Role: role, Content: fmt.Sprintf("message %d %s", i, strings.Repeat("x", 40))})
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		store := memory.NewInMemory(memory.LifecyclePolicy{MaxMessages: 1000})
		if err := store.Append(ctx, "bench", seed...); err != nil {
			b.Fatal(err)
		}
		a := New(provider.Echo{}, store, WithSystemPrompt("be brief"), WithContextTokenBudget(1<<20))
		b.StartTimer()
		if _, err := a.Chat(ctx, "bench", "hello"); err != nil {
			b.Fatal(err)
		}
	}
}
