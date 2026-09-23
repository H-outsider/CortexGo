package memory

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/tenant"
)

// Store 保存和读取会话消息。接口刻意保持简单，便于替换为 PostgreSQL、Redis 或向量记忆。
type Store interface {
	Append(ctx context.Context, sessionID string, messages ...provider.Message) error
	List(ctx context.Context, sessionID string) ([]provider.Message, error)
}

// ReplaceStore optionally supports replacing a session after compaction.
type ReplaceStore interface {
	Store
	Replace(ctx context.Context, sessionID string, messages ...provider.Message) error
}

var ErrVersionConflict = errors.New("memory: version conflict")

type VersionConflictError struct {
	SessionID string
	Expected  uint64
	Actual    uint64
}

func (e *VersionConflictError) Error() string {
	return fmt.Sprintf("memory: session %q version conflict: expected %d, actual %d", e.SessionID, e.Expected, e.Actual)
}

func (e *VersionConflictError) Unwrap() error { return ErrVersionConflict }

func (e *VersionConflictError) PublicError() (string, string, int) {
	return "session_conflict", "session was updated concurrently; retry the request", 409
}

type Snapshot struct {
	Messages []provider.Message
	Version  uint64
	Metadata SessionMetadata
}

// VersionedStore supports optimistic concurrency control across Agent or
// process boundaries. Implementations must update the session only when the
// current version equals expectedVersion.
type VersionedStore interface {
	Store
	Load(context.Context, string) (Snapshot, error)
	AppendIfVersion(context.Context, string, uint64, ...provider.Message) (uint64, error)
	ReplaceIfVersion(context.Context, string, uint64, ...provider.Message) (uint64, error)
}

type InMemory struct {
	mu       sync.RWMutex
	sessions map[string][]provider.Message
	versions map[string]uint64
	metadata map[string]SessionMetadata
	policy   LifecyclePolicy
	now      func() time.Time
}

func NewInMemory(policies ...LifecyclePolicy) *InMemory {
	policy := LifecyclePolicy{MaxMessages: DefaultMaxSessionMessages}
	if len(policies) > 0 {
		policy = normalizePolicy(policies[0])
	}
	return &InMemory{
		sessions: make(map[string][]provider.Message), versions: make(map[string]uint64), metadata: make(map[string]SessionMetadata), policy: policy, now: time.Now,
	}
}

func (m *InMemory) Append(ctx context.Context, sessionID string, messages ...provider.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := tenant.ScopeID(ctx, sessionID)
	if metadata := m.metadata[key]; metadata.ArchivedAt != nil {
		return &SessionArchivedError{SessionID: sessionID}
	}
	m.sessions[key] = trimMessages(append(m.sessions[key], cloneMessages(messages)...), m.policy.MaxMessages)
	m.versions[key]++
	m.updateMetadata(ctx, key, sessionID, true)
	return nil
}

func (m *InMemory) List(ctx context.Context, sessionID string) ([]provider.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := tenant.ScopeID(ctx, sessionID)
	if _, exists := m.metadata[key]; exists {
		m.updateMetadata(ctx, key, sessionID, false)
	}
	result := cloneMessages(m.sessions[key])
	return result, nil
}

func (m *InMemory) Replace(ctx context.Context, sessionID string, messages ...provider.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := tenant.ScopeID(ctx, sessionID)
	if metadata := m.metadata[key]; metadata.ArchivedAt != nil {
		return &SessionArchivedError{SessionID: sessionID}
	}
	m.sessions[key] = trimMessages(messages, m.policy.MaxMessages)
	m.versions[key]++
	m.updateMetadata(ctx, key, sessionID, true)
	return nil
}

func (m *InMemory) Load(ctx context.Context, sessionID string) (Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := tenant.ScopeID(ctx, sessionID)
	if _, exists := m.metadata[key]; exists {
		m.updateMetadata(ctx, key, sessionID, false)
	}
	return Snapshot{Messages: cloneMessages(m.sessions[key]), Version: m.versions[key], Metadata: m.metadata[key]}, nil
}

func (m *InMemory) AppendIfVersion(ctx context.Context, sessionID string, expected uint64, messages ...provider.Message) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := tenant.ScopeID(ctx, sessionID)
	if actual := m.versions[key]; actual != expected {
		return actual, &VersionConflictError{SessionID: sessionID, Expected: expected, Actual: actual}
	}
	if metadata := m.metadata[key]; metadata.ArchivedAt != nil {
		return m.versions[key], &SessionArchivedError{SessionID: sessionID}
	}
	m.sessions[key] = trimMessages(append(m.sessions[key], cloneMessages(messages)...), m.policy.MaxMessages)
	m.versions[key]++
	m.updateMetadata(ctx, key, sessionID, true)
	return m.versions[key], nil
}

func (m *InMemory) ReplaceIfVersion(ctx context.Context, sessionID string, expected uint64, messages ...provider.Message) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := tenant.ScopeID(ctx, sessionID)
	if actual := m.versions[key]; actual != expected {
		return actual, &VersionConflictError{SessionID: sessionID, Expected: expected, Actual: actual}
	}
	if metadata := m.metadata[key]; metadata.ArchivedAt != nil {
		return m.versions[key], &SessionArchivedError{SessionID: sessionID}
	}
	m.sessions[key] = trimMessages(messages, m.policy.MaxMessages)
	m.versions[key]++
	m.updateMetadata(ctx, key, sessionID, true)
	return m.versions[key], nil
}

func (m *InMemory) updateMetadata(ctx context.Context, key, sessionID string, write bool) {
	now := m.now().UTC()
	metadata := m.metadata[key]
	if metadata.CreatedAt.IsZero() {
		metadata = SessionMetadata{TenantID: tenant.ID(ctx), SessionID: sessionID, CreatedAt: now}
	}
	metadata.LastAccessedAt = now
	if write {
		metadata.UpdatedAt = now
	}
	metadata.MessageCount = len(m.sessions[key])
	metadata.Version = m.versions[key]
	m.metadata[key] = metadata
}

func (m *InMemory) Metadata(ctx context.Context, sessionID string) (SessionMetadata, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.metadata[tenant.ScopeID(ctx, sessionID)], nil
}

func (m *InMemory) ListPage(ctx context.Context, sessionID string, request PageRequest) (MessagePage, error) {
	messages, err := m.List(ctx, sessionID)
	if err != nil {
		return MessagePage{}, err
	}
	return pageMessages(messages, request), nil
}

func (m *InMemory) Archive(ctx context.Context, sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := tenant.ScopeID(ctx, sessionID)
	now := m.now().UTC()
	m.updateMetadata(ctx, key, sessionID, false)
	metadata := m.metadata[key]
	metadata.ArchivedAt = &now
	metadata.UpdatedAt = now
	m.metadata[key] = metadata
	return nil
}

func (m *InMemory) CleanupExpired(ctx context.Context, before time.Time) (int64, error) {
	if err := contextError(ctx); err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var deleted int64
	for key, metadata := range m.metadata {
		if !metadata.LastAccessedAt.IsZero() && metadata.LastAccessedAt.Before(before) {
			delete(m.sessions, key)
			delete(m.versions, key)
			delete(m.metadata, key)
			deleted++
		}
	}
	return deleted, nil
}

func (m *InMemory) LifecyclePolicy() LifecyclePolicy { return m.policy }

var _ LifecycleStore = (*InMemory)(nil)
