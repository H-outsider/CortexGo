package agent

import (
	"context"
	"fmt"
	"strings"

	"github.com/cortexgo/cortexgo/internal/memory"
	"github.com/cortexgo/cortexgo/internal/provider"
)

const summaryPrefix = "Conversation summary:\n"

// conversation is the persisted history of one session together with the
// optimistic-concurrency version used to write it back.
type conversation struct {
	store     memory.Store
	versioned memory.VersionedStore // nil when the store is not versioned
	sessionID string
	version   uint64
	history   []provider.Message
}

func loadConversation(ctx context.Context, store memory.Store, sessionID string) (*conversation, error) {
	c := &conversation{store: store, sessionID: sessionID}
	if versioned, ok := store.(memory.VersionedStore); ok {
		snapshot, err := versioned.Load(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		c.versioned = versioned
		c.history = snapshot.Messages
		c.version = snapshot.Version
		return c, nil
	}
	history, err := store.List(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	c.history = history
	return c, nil
}

// replace persists a compacted history. Stores that support neither versioned
// nor plain replacement keep their history and only the request is compacted.
func (c *conversation) replace(ctx context.Context, messages []provider.Message) error {
	if c.versioned != nil {
		version, err := c.versioned.ReplaceIfVersion(ctx, c.sessionID, c.version, messages...)
		if err != nil {
			return err
		}
		c.version = version
	} else if replacer, ok := c.store.(memory.ReplaceStore); ok {
		if err := replacer.Replace(ctx, c.sessionID, messages...); err != nil {
			return err
		}
	}
	c.history = messages
	return nil
}

func (c *conversation) append(ctx context.Context, messages []provider.Message) error {
	if c.versioned != nil {
		if _, err := c.versioned.AppendIfVersion(ctx, c.sessionID, c.version, messages...); err != nil {
			return fmt.Errorf("agent: persist conversation: %w", err)
		}
		return nil
	}
	return c.store.Append(ctx, c.sessionID, messages...)
}

// compactFor shrinks the history so that it plus the new input fits the
// agent's token budget and message limit, persisting any compaction.
func (a *Agent) compactFor(ctx context.Context, c *conversation, input provider.Message) error {
	if a.tokenBudget > 0 {
		inputTokens := memory.EstimateTokens([]provider.Message{input})
		if memory.EstimateTokens(c.history)+inputTokens > a.tokenBudget {
			compacted, err := compactTokenHistory(ctx, c.history, a.tokenBudget-inputTokens, a.summarizer)
			if err != nil {
				return err
			}
			if err := c.replace(ctx, compacted); err != nil {
				return fmt.Errorf("agent: persist token-compacted history: %w", err)
			}
		}
	}
	if a.contextLimit > 0 && len(c.history)+1 > a.contextLimit {
		compacted, err := compactHistory(ctx, c.history, a.contextLimit-1, a.summarizer)
		if err != nil {
			return err
		}
		if err := c.replace(ctx, compacted); err != nil {
			return fmt.Errorf("agent: persist compacted history: %w", err)
		}
	}
	return nil
}

func hasSummary(history []provider.Message) bool {
	return len(history) > 0 && history[0].Role == "system" && strings.HasPrefix(history[0].Content, summaryPrefix)
}

// skipToolResults advances start past tool results whose assistant tool-call
// message precedes start, so a trimmed window never begins with an orphaned
// tool message (OpenAI-compatible APIs reject those requests).
func skipToolResults(history []provider.Message, start int) int {
	for start < len(history) && history[start].Role == "tool" {
		start++
	}
	return start
}

func withSummary(history []provider.Message, start int) []provider.Message {
	result := make([]provider.Message, 0, 1+len(history)-start)
	result = append(result, history[0])
	return append(result, history[start:]...)
}

func compactTokenHistory(ctx context.Context, history []provider.Message, budget int, summarize memory.SummaryFunc) ([]provider.Message, error) {
	if budget <= 0 {
		return nil, fmt.Errorf("agent: token budget is too small for the new input")
	}
	if !hasSummary(history) {
		return memory.CompactToTokenBudget(ctx, history, budget, summarize)
	}
	// Already summarized: drop the oldest messages after the summary instead
	// of summarizing again. Token estimates are per-message additive.
	total := memory.EstimateTokens(history)
	start := 1
	for total > budget {
		if start >= len(history) {
			return nil, fmt.Errorf("agent: existing conversation summary exceeds token budget %d", budget)
		}
		total -= memory.EstimateTokens(history[start : start+1])
		start++
	}
	return withSummary(history, skipToolResults(history, start)), nil
}

func compactHistory(ctx context.Context, history []provider.Message, limit int, summarize memory.SummaryFunc) ([]provider.Message, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("agent: context message limit must be greater than one")
	}
	if len(history) <= limit {
		return append([]provider.Message(nil), history...), nil
	}
	if !hasSummary(history) {
		return memory.Compact(ctx, history, limit, summarize)
	}
	keep := max(limit-1, 0)
	return withSummary(history, skipToolResults(history, len(history)-keep)), nil
}
