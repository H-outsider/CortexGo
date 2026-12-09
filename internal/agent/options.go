package agent

import (
	"strings"
	"time"

	"github.com/cortexgo/cortexgo/internal/core"
	"github.com/cortexgo/cortexgo/internal/memory"
	"github.com/cortexgo/cortexgo/internal/telemetry"
	"github.com/cortexgo/cortexgo/internal/tool"
)

type Option func(*Agent)

func WithTools(registry *tool.Registry) Option {
	return func(a *Agent) {
		a.tools = registry
	}
}

func WithMaxToolRounds(rounds int) Option {
	return func(a *Agent) {
		if rounds > 0 {
			a.maxToolRounds = rounds
		}
	}
}

func WithToolTimeout(timeout time.Duration) Option {
	return func(a *Agent) {
		if timeout > 0 {
			a.toolTimeout = timeout
		}
	}
}

func WithToolAuthorizer(authorizer ToolAuthorizer) Option {
	return func(a *Agent) { a.authorizer = authorizer }
}

func WithToolAuditLogger(logger ToolAuditLogger) Option {
	return func(a *Agent) { a.auditLogger = logger }
}

func WithContextMessageLimit(limit int) Option {
	return func(a *Agent) {
		if limit > 0 {
			a.contextLimit = limit
		}
	}
}

func WithConversationSummarizer(summarizer memory.SummaryFunc) Option {
	return func(a *Agent) { a.summarizer = summarizer }
}

func WithContextTokenBudget(budget int) Option {
	return func(a *Agent) {
		if budget > 0 {
			a.tokenBudget = budget
		}
	}
}

func WithTelemetry(recorder telemetry.Recorder) Option {
	return func(a *Agent) { a.telemetry = recorder }
}

func WithCostMonitor(monitor telemetry.CostMonitor) Option {
	return func(a *Agent) { a.costMonitor = &monitor }
}

// WithSystemPrompt adds a stable instruction to every model request.
// The prompt is sent to the model but is not persisted as conversation history.
func WithSystemPrompt(prompt string) Option {
	return func(a *Agent) { a.systemPrompt = strings.TrimSpace(prompt) }
}

func WithEventSink(sink core.EventSink) Option { return func(a *Agent) { a.eventSink = sink } }

// WithSessionLocker replaces the default in-process session serializer. A
// distributed implementation can be injected for multi-instance deployments.
func WithSessionLocker(locker SessionLocker) Option {
	return func(a *Agent) {
		if locker != nil {
			a.sessionLocker = locker
		}
	}
}
