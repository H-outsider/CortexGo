package memory

import (
	"context"
	"errors"
	"fmt"
	"sync"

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
}

func NewInMemory() *InMemory {
	return &InMemory{sessions: make(map[string][]provider.Message), versions: make(map[string]uint64)}
}

func (m *InMemory) Append(ctx context.Context, sessionID string, messages ...provider.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := tenant.ScopeID(ctx, sessionID)
	m.sessions[key] = append(m.sessions[key], messages...)
	m.versions[key]++
	return nil
}

func (m *InMemory) List(ctx context.Context, sessionID string) ([]provider.Message, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := append([]provider.Message(nil), m.sessions[tenant.ScopeID(ctx, sessionID)]...)
	return result, nil
}

func (m *InMemory) Replace(ctx context.Context, sessionID string, messages ...provider.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[tenant.ScopeID(ctx, sessionID)] = append([]provider.Message(nil), messages...)
	m.versions[tenant.ScopeID(ctx, sessionID)]++
	return nil
}

func (m *InMemory) Load(ctx context.Context, sessionID string) (Snapshot, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	key := tenant.ScopeID(ctx, sessionID)
	return Snapshot{Messages: append([]provider.Message(nil), m.sessions[key]...), Version: m.versions[key]}, nil
}

func (m *InMemory) AppendIfVersion(ctx context.Context, sessionID string, expected uint64, messages ...provider.Message) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := tenant.ScopeID(ctx, sessionID)
	if actual := m.versions[key]; actual != expected {
		return actual, &VersionConflictError{SessionID: sessionID, Expected: expected, Actual: actual}
	}
	m.sessions[key] = append(m.sessions[key], messages...)
	m.versions[key]++
	return m.versions[key], nil
}

func (m *InMemory) ReplaceIfVersion(ctx context.Context, sessionID string, expected uint64, messages ...provider.Message) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := tenant.ScopeID(ctx, sessionID)
	if actual := m.versions[key]; actual != expected {
		return actual, &VersionConflictError{SessionID: sessionID, Expected: expected, Actual: actual}
	}
	m.sessions[key] = append([]provider.Message(nil), messages...)
	m.versions[key]++
	return m.versions[key], nil
}
