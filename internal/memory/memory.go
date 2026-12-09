package memory

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/cortexgo/cortexgo/internal/provider"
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
	mu     sync.Mutex
	table  sessionTable
	policy LifecyclePolicy
	now    func() time.Time
}

func NewInMemory(policies ...LifecyclePolicy) *InMemory {
	policy := LifecyclePolicy{MaxMessages: DefaultMaxSessionMessages}
	if len(policies) > 0 {
		policy = normalizePolicy(policies[0])
	}
	return &InMemory{table: newSessionTable(), policy: policy, now: time.Now}
}

func (m *InMemory) Append(ctx context.Context, sessionID string, messages ...provider.Message) error {
	_, err := m.write(ctx, sessionID, nil, false, messages)
	return err
}

func (m *InMemory) List(ctx context.Context, sessionID string) ([]provider.Message, error) {
	snapshot, err := m.Load(ctx, sessionID)
	return snapshot.Messages, err
}

func (m *InMemory) Replace(ctx context.Context, sessionID string, messages ...provider.Message) error {
	_, err := m.write(ctx, sessionID, nil, true, messages)
	return err
}

func (m *InMemory) Load(ctx context.Context, sessionID string) (Snapshot, error) {
	if err := validateSessionID(sessionID); err != nil {
		return Snapshot{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	snapshot, _ := m.table.load(ctx, sessionID, m.now().UTC())
	return snapshot, nil
}

func (m *InMemory) AppendIfVersion(ctx context.Context, sessionID string, expected uint64, messages ...provider.Message) (uint64, error) {
	return m.write(ctx, sessionID, &expected, false, messages)
}

func (m *InMemory) ReplaceIfVersion(ctx context.Context, sessionID string, expected uint64, messages ...provider.Message) (uint64, error) {
	return m.write(ctx, sessionID, &expected, true, messages)
}

func (m *InMemory) write(ctx context.Context, sessionID string, expected *uint64, replace bool, messages []provider.Message) (uint64, error) {
	if err := validateSessionID(sessionID); err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.table.write(ctx, sessionID, expected, replace, messages, m.policy.MaxMessages, m.now().UTC())
}

func (m *InMemory) Metadata(ctx context.Context, sessionID string) (SessionMetadata, error) {
	if err := validateSessionID(sessionID); err != nil {
		return SessionMetadata{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.table.metadataFor(ctx, sessionID), nil
}

func (m *InMemory) ListPage(ctx context.Context, sessionID string, request PageRequest) (MessagePage, error) {
	messages, err := m.List(ctx, sessionID)
	if err != nil {
		return MessagePage{}, err
	}
	return pageMessages(messages, request), nil
}

func (m *InMemory) Archive(ctx context.Context, sessionID string) error {
	if err := validateSessionID(sessionID); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.table.archive(ctx, sessionID, m.now().UTC())
	return nil
}

func (m *InMemory) CleanupExpired(ctx context.Context, before time.Time) (int64, error) {
	if err := contextError(ctx); err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.table.cleanupExpired(before), nil
}

func (m *InMemory) LifecyclePolicy() LifecyclePolicy { return m.policy }

var _ LifecycleStore = (*InMemory)(nil)
var _ VersionedStore = (*InMemory)(nil)
