package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/cortexgo/cortexgo/internal/apperror"
	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/tool"
)

type ToolAuthorizer func(context.Context, string) error

type ToolAuditEvent struct {
	SessionID  string
	CallID     string
	ToolName   string
	StartedAt  time.Time
	FinishedAt time.Time
	Duration   time.Duration
	Error      string
}

type ToolAuditLogger func(context.Context, ToolAuditEvent)

type toolResult struct {
	output json.RawMessage
	err    error
}

// invokeTool authorizes and runs one tool call under the agent's tool timeout.
// Every attempt, including denied ones, is reported to the audit logger.
func (a *Agent) invokeTool(ctx context.Context, sessionID string, call provider.ToolCall) (output json.RawMessage, err error) {
	startedAt := time.Now()
	defer func() {
		if a.auditLogger == nil {
			return
		}
		event := ToolAuditEvent{
			SessionID: sessionID, CallID: call.ID, ToolName: call.Function.Name,
			StartedAt: startedAt, FinishedAt: time.Now(), Error: errorString(err),
		}
		event.Duration = event.FinishedAt.Sub(event.StartedAt)
		safeAudit(a.auditLogger, ctx, event)
	}()

	if a.authorizer != nil {
		if err := a.authorizer(ctx, call.Function.Name); err != nil {
			return nil, fmt.Errorf("authorize tool %q: %w", call.Function.Name, err)
		}
	}
	if a.tools == nil {
		return nil, fmt.Errorf("tool %q is not registered", call.Function.Name)
	}
	toolCtx, cancel := context.WithTimeout(ctx, a.toolTimeout)
	defer cancel()
	// The handler runs in its own goroutine so a handler that ignores ctx cannot
	// block the loop past the timeout; the buffered channel lets it exit later.
	result := make(chan toolResult, 1)
	go func() {
		output, err := a.tools.Invoke(toolCtx, call.Function.Name, json.RawMessage(call.Function.Arguments))
		result <- toolResult{output: output, err: err}
	}()
	select {
	case response := <-result:
		return response.output, response.err
	case <-toolCtx.Done():
		return nil, toolCtx.Err()
	}
}

// toolMessage converts a tool outcome into the transcript message sent back to
// the model. Failures are reduced to their client-safe message.
func toolMessage(call provider.ToolCall, output json.RawMessage, err error) provider.Message {
	if err != nil {
		output, _ = json.Marshal(map[string]string{"error": apperror.From(err).Message})
	}
	return provider.Message{Role: "tool", ToolCallID: call.ID, Content: string(output)}
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return apperror.Detail(err)
}

func safeAudit(logger ToolAuditLogger, ctx context.Context, event ToolAuditEvent) {
	defer func() { _ = recover() }()
	logger(ctx, event)
}

func providerTools(registry *tool.Registry) []provider.Tool {
	if registry == nil {
		return nil
	}
	definitions := registry.Definitions()
	if len(definitions) == 0 {
		return nil
	}
	tools := make([]provider.Tool, 0, len(definitions))
	for _, definition := range definitions {
		tools = append(tools, provider.Tool{
			Name:        definition.Name,
			Description: definition.Description,
			Parameters:  definition.InputSchema,
		})
	}
	return tools
}

func validateToolCalls(calls []provider.ToolCall) error {
	seen := make(map[string]struct{}, len(calls))
	for _, call := range calls {
		if call.ID == "" {
			return fmt.Errorf("agent: tool call has no id")
		}
		if _, exists := seen[call.ID]; exists {
			return fmt.Errorf("agent: duplicate tool call id %q", call.ID)
		}
		seen[call.ID] = struct{}{}
		if call.Type != "function" {
			return fmt.Errorf("agent: unsupported tool call type %q", call.Type)
		}
		if strings.TrimSpace(call.Function.Name) == "" {
			return fmt.Errorf("agent: tool call %q has no function name", call.ID)
		}
		arguments := strings.TrimSpace(call.Function.Arguments)
		if arguments != "" && !json.Valid([]byte(arguments)) {
			return fmt.Errorf("agent: tool call %q has invalid JSON arguments", call.ID)
		}
	}
	return nil
}
