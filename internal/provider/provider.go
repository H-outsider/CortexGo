package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"
)

// Message 是模型上下文中的一条消息。
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

type ToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function ToolCallFunction `json:"function"`
}

type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type ChatOptions struct {
	Tools []Tool
}

type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type ChatResult struct {
	Content      string
	Model        string
	FinishReason string
	Usage        Usage
	ToolCalls    []ToolCall
}

// ChatModel 是所有 LLM 适配器必须实现的最小接口。
// 后续可以在此之上接入 OpenAI、Anthropic、本地模型或企业网关。
type ChatModel interface {
	Chat(ctx context.Context, messages []Message) (ChatResult, error)
}

// ToolChatModel is the optional extension implemented by providers that accept tool definitions.
type ToolChatModel interface {
	ChatWithOptions(ctx context.Context, messages []Message, options ...ChatOptions) (ChatResult, error)
}

// StreamChatModel is implemented by providers that can emit tokens as they arrive.
type StreamChatModel interface {
	ChatStream(ctx context.Context, messages []Message, onDelta func(string) error) (ChatResult, error)
}

// ToolStreamChatModel is the optional streaming extension for tool definitions.
type ToolStreamChatModel interface {
	ChatStreamWithOptions(ctx context.Context, messages []Message, onDelta func(string) error, options ...ChatOptions) (ChatResult, error)
}

type OpenAICompatible struct {
	BaseURL        string
	APIKey         string
	Model          string
	EmbeddingModel string
	HTTPClient     *http.Client
	MaxRetries     int
	RequestTimeout time.Duration
	RetryBackoff   time.Duration
	// MaxResponseBytes limits buffered non-stream responses and error bodies.
	// Values <= 0 use the default 8 MiB limit.
	MaxResponseBytes int64
	Logger           *log.Logger
}

const defaultMaxResponseBytes int64 = 8 << 20

func (p OpenAICompatible) logf(format string, args ...any) {
	if p.Logger != nil {
		p.Logger.Printf(format, args...)
	}
}

func (p OpenAICompatible) client() *http.Client {
	if p.HTTPClient != nil {
		return p.HTTPClient
	}
	return http.DefaultClient
}

func (p OpenAICompatible) timeout(fallback time.Duration) time.Duration {
	if p.RequestTimeout > 0 {
		return p.RequestTimeout
	}
	return fallback
}

func (p OpenAICompatible) responseLimit() int64 {
	if p.MaxResponseBytes > 0 {
		return p.MaxResponseBytes
	}
	return defaultMaxResponseBytes
}

func (p OpenAICompatible) requireChatConfig() error {
	if p.BaseURL == "" || p.Model == "" {
		return fmt.Errorf("provider: BaseURL and Model are required")
	}
	return nil
}

func nonNegative(value int) int {
	if value < 0 {
		return 0
	}
	return value
}

// Echo 是本地可运行的开发模型，用于验证 Agent 编排链路。
type Echo struct{}

func (Echo) Chat(_ context.Context, messages []Message) (ChatResult, error) {
	if len(messages) == 0 {
		return ChatResult{Model: "echo", FinishReason: "stop"}, nil
	}
	last := messages[len(messages)-1]
	return ChatResult{
		Content:      "收到：" + last.Content,
		Model:        "echo",
		FinishReason: "stop",
	}, nil
}

func (Echo) ChatStream(ctx context.Context, messages []Message, onDelta func(string) error) (ChatResult, error) {
	if onDelta == nil {
		return ChatResult{}, fmt.Errorf("provider: onDelta is required")
	}
	result, err := Echo{}.Chat(ctx, messages)
	if err != nil {
		return ChatResult{}, err
	}
	if err := onDelta(result.Content); err != nil {
		return ChatResult{}, err
	}
	return result, nil
}
