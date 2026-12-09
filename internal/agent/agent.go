package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/cortexgo/cortexgo/internal/core"
	"github.com/cortexgo/cortexgo/internal/memory"
	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/telemetry"
	"github.com/cortexgo/cortexgo/internal/tool"
)

const (
	defaultMaxToolRounds = 4
	defaultToolTimeout   = 15 * time.Second
)

type Agent struct {
	model         provider.ChatModel
	memory        memory.Store
	tools         *tool.Registry
	maxToolRounds int
	toolTimeout   time.Duration
	authorizer    ToolAuthorizer
	auditLogger   ToolAuditLogger
	contextLimit  int
	tokenBudget   int
	summarizer    memory.SummaryFunc
	telemetry     telemetry.Recorder
	costMonitor   *telemetry.CostMonitor
	systemPrompt  string
	eventSink     core.EventSink
	sessionLocker SessionLocker
}

type ChatResult = provider.ChatResult

func New(model provider.ChatModel, store memory.Store, options ...Option) *Agent {
	a := &Agent{
		model:         model,
		memory:        store,
		maxToolRounds: defaultMaxToolRounds,
		toolTimeout:   defaultToolTimeout,
		sessionLocker: NewLocalSessionLocker(),
	}
	for _, option := range options {
		option(a)
	}
	return a
}

// Validate checks the dependencies required to execute a chat. It is safe to
// call during application startup; Chat also calls it before doing any work.
func (a *Agent) Validate() error {
	if a == nil {
		return &ConfigError{Field: "agent"}
	}
	if isNilDependency(a.model) {
		return &ConfigError{Field: "model"}
	}
	if isNilDependency(a.memory) {
		return &ConfigError{Field: "memory"}
	}
	return nil
}

func (a *Agent) Chat(ctx context.Context, sessionID, input string) (string, error) {
	result, err := a.ChatWithResult(ctx, sessionID, input)
	return result.Content, err
}

func (a *Agent) ChatWithResult(ctx context.Context, sessionID, input string) (ChatResult, error) {
	return a.run(ctx, sessionID, input, false, nil)
}

func (a *Agent) ChatStream(ctx context.Context, sessionID, input string, onDelta func(string) error) (string, error) {
	result, err := a.ChatStreamWithResult(ctx, sessionID, input, onDelta)
	return result.Content, err
}

func (a *Agent) ChatStreamWithResult(ctx context.Context, sessionID, input string, onDelta func(string) error) (ChatResult, error) {
	return a.run(ctx, sessionID, input, true, onDelta)
}

// run executes one ReAct turn: it serializes the session, compacts history,
// then alternates model calls and tool executions until the model answers
// without tool calls or maxToolRounds is exceeded. Only a completed turn is
// persisted.
func (a *Agent) run(ctx context.Context, sessionID, input string, stream bool, onDelta func(string) error) (ChatResult, error) {
	if err := a.Validate(); err != nil {
		return ChatResult{}, err
	}
	if strings.TrimSpace(sessionID) == "" {
		return ChatResult{}, &ConfigError{Field: "sessionID"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if a.sessionLocker != nil {
		release, err := a.sessionLocker.Acquire(ctx, sessionKey(ctx, sessionID))
		if err != nil {
			return ChatResult{}, fmt.Errorf("agent: acquire session lock: %w", err)
		}
		defer release()
	}
	events := a.newRunEvents(sessionID)
	events.emit(ctx, "started", "run.started", nil)

	conv, err := loadConversation(ctx, a.memory, sessionID)
	if err != nil {
		return ChatResult{}, err
	}
	userMessage := provider.Message{Role: "user", Content: input}
	if err := a.compactFor(ctx, conv, userMessage); err != nil {
		return ChatResult{}, err
	}

	// messages is exactly what the model receives: an optional system prompt
	// followed by the transcript. Building it once and appending avoids
	// copying the whole history on every tool round.
	messages := make([]provider.Message, 0, len(conv.history)+4)
	if a.systemPrompt != "" {
		messages = append(messages, provider.Message{Role: "system", Content: a.systemPrompt})
	}
	messages = append(messages, conv.history...)
	newStart := len(messages) // first message of this turn, persisted on success
	messages = append(messages, userMessage)

	options := provider.ChatOptions{Tools: providerTools(a.tools)}
	totalUsage := provider.Usage{}
	var streamed strings.Builder
	streamDelta := onDelta
	modelCtx := ctx
	if stream {
		var cancelStream context.CancelFunc
		modelCtx, cancelStream = context.WithCancel(ctx)
		defer cancelStream()
		streamDelta = func(delta string) error {
			streamed.WriteString(delta)
			if onDelta != nil {
				if err := onDelta(delta); err != nil {
					cancelStream()
					return err
				}
			}
			return nil
		}
	}

	for round := 0; ; round++ {
		// A model that ignores ctx must not be called again (and its answer
		// persisted) after the caller has gone away, e.g. during a tool call.
		if err := ctx.Err(); err != nil {
			return ChatResult{}, err
		}
		started := time.Now()
		result, err := a.callModel(modelCtx, messages, stream, streamDelta, options)
		events.emitf(ctx, "model", round, "model.completed", result)
		a.recordModel(ctx, telemetry.ModelEvent{Operation: "chat", StartedAt: started, Duration: time.Since(started), Usage: result.Usage, Err: err, Model: result.Model})
		if err != nil {
			return ChatResult{}, err
		}
		totalUsage = addUsage(totalUsage, result.Usage)

		if len(result.ToolCalls) == 0 {
			result.Usage = totalUsage
			messages = append(messages, provider.Message{Role: "assistant", Content: result.Content})
			if stream {
				result.Content = streamed.String()
			}
			if err := conv.append(ctx, messages[newStart:]); err != nil {
				return ChatResult{}, err
			}
			events.emit(ctx, "completed", "run.completed", nil)
			return result, nil
		}

		if round >= a.maxToolRounds {
			return ChatResult{}, fmt.Errorf("agent: exceeded maximum tool rounds (%d)", a.maxToolRounds)
		}
		if err := validateToolCalls(result.ToolCalls); err != nil {
			return ChatResult{}, err
		}

		messages = append(messages, provider.Message{
			Role:      "assistant",
			Content:   result.Content,
			ToolCalls: result.ToolCalls,
		})
		for _, call := range result.ToolCalls {
			events.emit(ctx, "tool:"+call.ID+":started", "tool.started", call)
			output, invokeErr := a.invokeTool(ctx, sessionID, call)
			messages = append(messages, toolMessage(call, output, invokeErr))
			events.emit(ctx, "tool:"+call.ID+":completed", "tool.completed", map[string]any{"call_id": call.ID, "error": errorString(invokeErr)})
		}
	}
}

func (a *Agent) recordModel(ctx context.Context, event telemetry.ModelEvent) {
	if a.costMonitor != nil {
		a.costMonitor.Record(ctx, event)
	} else if a.telemetry != nil {
		a.telemetry.RecordModel(ctx, event)
	}
}

func isNilDependency(value any) bool {
	if value == nil {
		return true
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Ptr, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

// callModel dispatches to the richest interface the model implements. When
// streaming is requested from a model that cannot stream, the complete reply
// is delivered to onDelta as a single delta.
func (a *Agent) callModel(
	ctx context.Context,
	messages []provider.Message,
	stream bool,
	onDelta func(string) error,
	options provider.ChatOptions,
) (ChatResult, error) {
	if stream {
		if model, ok := a.model.(provider.ToolStreamChatModel); ok {
			return model.ChatStreamWithOptions(ctx, messages, onDelta, options)
		}
		if model, ok := a.model.(provider.StreamChatModel); ok {
			if onDelta == nil {
				onDelta = func(string) error { return nil }
			}
			return model.ChatStream(ctx, messages, onDelta)
		}
	}
	var (
		result ChatResult
		err    error
	)
	if model, ok := a.model.(provider.ToolChatModel); ok {
		result, err = model.ChatWithOptions(ctx, messages, options)
	} else {
		result, err = a.model.Chat(ctx, messages)
	}
	if err != nil || !stream || onDelta == nil || result.Content == "" {
		return result, err
	}
	if err := onDelta(result.Content); err != nil {
		return ChatResult{}, err
	}
	return result, nil
}

// runEvents publishes lifecycle events for one run. A nil *runEvents (no sink
// configured) is valid and skips ID formatting and payload encoding.
type runEvents struct {
	sink      core.EventSink
	runID     string
	sessionID string
}

func (a *Agent) newRunEvents(sessionID string) *runEvents {
	if a.eventSink == nil {
		return nil
	}
	return &runEvents{sink: a.eventSink, runID: fmt.Sprintf("run-%d", time.Now().UnixNano()), sessionID: sessionID}
}

func (e *runEvents) emit(ctx context.Context, suffix, eventType string, payload any) {
	if e == nil {
		return
	}
	event := core.Event{ID: e.runID + ":" + suffix, RunID: e.runID, TaskID: e.sessionID, Type: eventType, Time: time.Now().UTC()}
	if payload != nil {
		event.Payload = mustJSON(payload)
	}
	_ = e.sink.Publish(ctx, event)
}

func (e *runEvents) emitf(ctx context.Context, kind string, round int, eventType string, payload any) {
	if e == nil {
		return
	}
	e.emit(ctx, fmt.Sprintf("%s:%d", kind, round), eventType, payload)
}

func mustJSON(value any) json.RawMessage {
	b, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage(`null`)
	}
	return b
}

func addUsage(left, right provider.Usage) provider.Usage {
	return provider.Usage{
		PromptTokens:     left.PromptTokens + right.PromptTokens,
		CompletionTokens: left.CompletionTokens + right.CompletionTokens,
		TotalTokens:      left.TotalTokens + right.TotalTokens,
	}
}
