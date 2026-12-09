package memory

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cortexgo/cortexgo/internal/provider"
)

var ErrSessionArchived = errors.New("memory: session is archived")

const DefaultMaxSessionMessages = 1000

type SessionArchivedError struct{ SessionID string }

func (e *SessionArchivedError) Error() string {
	return fmt.Sprintf("memory: session %q is archived", e.SessionID)
}
func (e *SessionArchivedError) Unwrap() error { return ErrSessionArchived }
func (e *SessionArchivedError) PublicError() (string, string, int) {
	return "session_archived", "session is archived", 409
}

// LifecyclePolicy bounds the amount of conversation data retained by a store.
// A zero value disables the corresponding policy.
type LifecyclePolicy struct {
	MaxMessages int
	TTL         time.Duration
}

type SessionMetadata struct {
	TenantID       string     `json:"tenant_id,omitempty"`
	SessionID      string     `json:"session_id"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	LastAccessedAt time.Time  `json:"last_accessed_at"`
	MessageCount   int        `json:"message_count"`
	Version        uint64     `json:"version"`
	ArchivedAt     *time.Time `json:"archived_at,omitempty"`
}

type PageRequest struct {
	Offset int
	Limit  int
}

type MessagePage struct {
	Messages   []provider.Message `json:"messages"`
	Offset     int                `json:"offset"`
	Limit      int                `json:"limit"`
	Total      int                `json:"total"`
	NextOffset int                `json:"next_offset,omitempty"`
}

// LifecycleStore is the optional production lifecycle extension implemented
// by CortexGo conversation stores.
type LifecycleStore interface {
	Store
	Metadata(context.Context, string) (SessionMetadata, error)
	ListPage(context.Context, string, PageRequest) (MessagePage, error)
	Archive(context.Context, string) error
	CleanupExpired(context.Context, time.Time) (int64, error)
}

func normalizePolicy(policy LifecyclePolicy) LifecyclePolicy {
	if policy.MaxMessages < 0 {
		policy.MaxMessages = 0
	}
	if policy.TTL < 0 {
		policy.TTL = 0
	}
	return policy
}

// trimOwned enforces the retention cap by reslicing, without copying. Use it
// only on slices the caller exclusively owns.
func trimOwned(messages []provider.Message, max int) []provider.Message {
	if max > 0 && len(messages) > max {
		start := len(messages) - max
		// Do not retain an orphaned tool result without its assistant tool call.
		for start < len(messages) && messages[start].Role == "tool" {
			start++
		}
		messages = messages[start:]
	}
	return messages
}

func pageMessages(messages []provider.Message, request PageRequest) MessagePage {
	offset := request.Offset
	if offset < 0 {
		offset = 0
	}
	limit := request.Limit
	if limit <= 0 {
		limit = 100
	}
	if offset > len(messages) {
		offset = len(messages)
	}
	end := offset + limit
	if end > len(messages) {
		end = len(messages)
	}
	page := MessagePage{
		Messages: cloneMessages(messages[offset:end]), Offset: offset,
		Limit: limit, Total: len(messages),
	}
	if end < len(messages) {
		page.NextOffset = end
	}
	return page
}

// LifecycleCleaner periodically removes sessions whose last access is older
// than the configured TTL. Run returns when ctx is cancelled.
type LifecycleCleaner struct {
	Store    LifecycleStore
	TTL      time.Duration
	Interval time.Duration
	Now      func() time.Time
	OnError  func(error)
}

func (c LifecycleCleaner) CleanupOnce(ctx context.Context) (int64, error) {
	if c.Store == nil {
		return 0, fmt.Errorf("memory: lifecycle store is required")
	}
	ttl := c.TTL
	if ttl <= 0 {
		if provider, ok := c.Store.(interface{ LifecyclePolicy() LifecyclePolicy }); ok {
			ttl = provider.LifecyclePolicy().TTL
		}
	}
	if ttl <= 0 {
		return 0, fmt.Errorf("memory: session TTL must be positive")
	}
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	return c.Store.CleanupExpired(ctx, now().UTC().Add(-ttl))
}

func (c LifecycleCleaner) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	interval := c.Interval
	if interval <= 0 {
		interval = time.Minute
	}
	if _, err := c.CleanupOnce(ctx); err != nil {
		return err
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if _, err := c.CleanupOnce(ctx); err != nil {
				if c.OnError == nil {
					return err
				}
				c.OnError(err)
			}
		}
	}
}
