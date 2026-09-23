package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/tenant"
)

// FileStore persists conversation sessions as a versioned JSON document. A
// sidecar advisory lock coordinates multiple processes using the same path.
type FileStore struct {
	mu       sync.Mutex
	path     string
	sessions map[string][]provider.Message
	versions map[string]uint64
	metadata map[string]SessionMetadata
	policy   LifecyclePolicy
	now      func() time.Time
}

type fileStoreData struct {
	Sessions map[string][]provider.Message `json:"sessions"`
	Versions map[string]uint64             `json:"versions"`
	Metadata map[string]SessionMetadata    `json:"metadata,omitempty"`
}

func OpenFileStore(path string, policies ...LifecyclePolicy) (*FileStore, error) {
	if path == "" {
		return nil, fmt.Errorf("memory: file path is required")
	}
	policy := LifecyclePolicy{MaxMessages: DefaultMaxSessionMessages}
	if len(policies) > 0 {
		policy = normalizePolicy(policies[0])
	}
	store := &FileStore{
		path: path, sessions: make(map[string][]provider.Message), versions: make(map[string]uint64),
		metadata: make(map[string]SessionMetadata), policy: policy, now: time.Now,
	}
	if err := store.withDiskLock(context.Background(), func() error { return nil }); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FileStore) Append(ctx context.Context, sessionID string, messages ...provider.Message) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if sessionID == "" {
		return fmt.Errorf("memory: session ID is required")
	}
	_, err := s.append(ctx, sessionID, nil, messages...)
	return err
}

func (s *FileStore) List(ctx context.Context, sessionID string) ([]provider.Message, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	snapshot, err := s.Load(ctx, sessionID)
	return snapshot.Messages, err
}

func (s *FileStore) Delete(ctx context.Context, sessionID string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withDiskLock(ctx, func() error {
		key := tenant.ScopeID(ctx, sessionID)
		delete(s.sessions, key)
		s.versions[key]++
		delete(s.metadata, key)
		return s.persistLocked()
	})
}

func (s *FileStore) Replace(ctx context.Context, sessionID string, messages ...provider.Message) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	_, err := s.replace(ctx, sessionID, nil, messages...)
	return err
}

func (s *FileStore) Load(ctx context.Context, sessionID string) (Snapshot, error) {
	if err := contextError(ctx); err != nil {
		return Snapshot{}, err
	}
	if sessionID == "" {
		return Snapshot{}, fmt.Errorf("memory: session ID is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var snapshot Snapshot
	err := s.withDiskLock(ctx, func() error {
		key := tenant.ScopeID(ctx, sessionID)
		if _, exists := s.metadata[key]; exists {
			s.updateMetadataLocked(ctx, key, sessionID, false)
		}
		snapshot = Snapshot{Messages: cloneMessages(s.sessions[key]), Version: s.versions[key], Metadata: s.metadata[key]}
		if snapshot.Metadata.CreatedAt.IsZero() {
			return nil
		}
		return s.persistLocked()
	})
	return snapshot, err
}

func (s *FileStore) AppendIfVersion(ctx context.Context, sessionID string, expected uint64, messages ...provider.Message) (uint64, error) {
	return s.append(ctx, sessionID, &expected, messages...)
}

func (s *FileStore) ReplaceIfVersion(ctx context.Context, sessionID string, expected uint64, messages ...provider.Message) (uint64, error) {
	return s.replace(ctx, sessionID, &expected, messages...)
}

func (s *FileStore) append(ctx context.Context, sessionID string, expected *uint64, messages ...provider.Message) (uint64, error) {
	if err := contextError(ctx); err != nil {
		return 0, err
	}
	if sessionID == "" {
		return 0, fmt.Errorf("memory: session ID is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var version uint64
	err := s.withDiskLock(ctx, func() error {
		key := tenant.ScopeID(ctx, sessionID)
		if expected != nil && s.versions[key] != *expected {
			return &VersionConflictError{SessionID: sessionID, Expected: *expected, Actual: s.versions[key]}
		}
		if metadata := s.metadata[key]; metadata.ArchivedAt != nil {
			return &SessionArchivedError{SessionID: sessionID}
		}
		s.sessions[key] = trimMessages(append(s.sessions[key], cloneMessages(messages)...), s.policy.MaxMessages)
		s.versions[key]++
		s.updateMetadataLocked(ctx, key, sessionID, true)
		version = s.versions[key]
		return s.persistLocked()
	})
	return version, err
}

func (s *FileStore) replace(ctx context.Context, sessionID string, expected *uint64, messages ...provider.Message) (uint64, error) {
	if err := contextError(ctx); err != nil {
		return 0, err
	}
	if sessionID == "" {
		return 0, fmt.Errorf("memory: session ID is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var version uint64
	err := s.withDiskLock(ctx, func() error {
		key := tenant.ScopeID(ctx, sessionID)
		if expected != nil && s.versions[key] != *expected {
			return &VersionConflictError{SessionID: sessionID, Expected: *expected, Actual: s.versions[key]}
		}
		if metadata := s.metadata[key]; metadata.ArchivedAt != nil {
			return &SessionArchivedError{SessionID: sessionID}
		}
		s.sessions[key] = trimMessages(messages, s.policy.MaxMessages)
		s.versions[key]++
		s.updateMetadataLocked(ctx, key, sessionID, true)
		version = s.versions[key]
		return s.persistLocked()
	})
	return version, err
}

func (s *FileStore) updateMetadataLocked(ctx context.Context, key, sessionID string, write bool) {
	now := s.now().UTC()
	metadata := s.metadata[key]
	if metadata.CreatedAt.IsZero() {
		metadata = SessionMetadata{TenantID: tenant.ID(ctx), SessionID: sessionID, CreatedAt: now}
	}
	metadata.LastAccessedAt = now
	if write {
		metadata.UpdatedAt = now
	}
	metadata.MessageCount = len(s.sessions[key])
	metadata.Version = s.versions[key]
	s.metadata[key] = metadata
}

func (s *FileStore) populateMissingMetadataLocked() {
	now := s.now().UTC()
	for key, messages := range s.sessions {
		if metadata := s.metadata[key]; !metadata.CreatedAt.IsZero() {
			continue
		}
		tenantID, sessionID := "", key
		if parts := strings.SplitN(key, "\x00", 2); len(parts) == 2 {
			tenantID, sessionID = parts[0], parts[1]
		}
		s.metadata[key] = SessionMetadata{
			TenantID: tenantID, SessionID: sessionID, CreatedAt: now,
			UpdatedAt: now, LastAccessedAt: now, MessageCount: len(messages), Version: s.versions[key],
		}
	}
}

func (s *FileStore) Metadata(ctx context.Context, sessionID string) (SessionMetadata, error) {
	if err := contextError(ctx); err != nil {
		return SessionMetadata{}, err
	}
	if sessionID == "" {
		return SessionMetadata{}, fmt.Errorf("memory: session ID is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var metadata SessionMetadata
	err := s.withDiskLock(ctx, func() error {
		metadata = s.metadata[tenant.ScopeID(ctx, sessionID)]
		return nil
	})
	return metadata, err
}

func (s *FileStore) ListPage(ctx context.Context, sessionID string, request PageRequest) (MessagePage, error) {
	messages, err := s.List(ctx, sessionID)
	if err != nil {
		return MessagePage{}, err
	}
	return pageMessages(messages, request), nil
}

func (s *FileStore) Archive(ctx context.Context, sessionID string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if sessionID == "" {
		return fmt.Errorf("memory: session ID is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withDiskLock(ctx, func() error {
		key := tenant.ScopeID(ctx, sessionID)
		s.updateMetadataLocked(ctx, key, sessionID, false)
		now := s.now().UTC()
		metadata := s.metadata[key]
		metadata.ArchivedAt = &now
		metadata.UpdatedAt = now
		s.metadata[key] = metadata
		return s.persistLocked()
	})
}

func (s *FileStore) CleanupExpired(ctx context.Context, before time.Time) (int64, error) {
	if err := contextError(ctx); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var deleted int64
	err := s.withDiskLock(ctx, func() error {
		for key, metadata := range s.metadata {
			if !metadata.LastAccessedAt.IsZero() && metadata.LastAccessedAt.Before(before) {
				delete(s.sessions, key)
				delete(s.versions, key)
				delete(s.metadata, key)
				deleted++
			}
		}
		if deleted == 0 {
			return nil
		}
		return s.persistLocked()
	})
	return deleted, err
}

func (s *FileStore) LifecyclePolicy() LifecyclePolicy { return s.policy }

func (s *FileStore) withDiskLock(ctx context.Context, fn func() error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("memory: create store directory: %w", err)
	}
	lock, err := os.OpenFile(s.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("memory: open store lock: %w", err)
	}
	defer lock.Close()
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return fmt.Errorf("memory: acquire store lock: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if err := s.reloadLocked(); err != nil {
		return err
	}
	return fn()
}

func (s *FileStore) reloadLocked() error {
	data, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		s.sessions = make(map[string][]provider.Message)
		s.versions = make(map[string]uint64)
		s.metadata = make(map[string]SessionMetadata)
		return nil
	}
	if err != nil {
		return fmt.Errorf("memory: read store: %w", err)
	}
	var stored fileStoreData
	if err := json.Unmarshal(data, &stored); err == nil && stored.Sessions != nil {
		s.sessions = stored.Sessions
		s.versions = stored.Versions
		s.metadata = stored.Metadata
		if s.versions == nil {
			s.versions = make(map[string]uint64)
		}
		if s.metadata == nil {
			s.metadata = make(map[string]SessionMetadata)
		}
		s.populateMissingMetadataLocked()
		return nil
	}
	var legacy map[string][]provider.Message
	if err := json.Unmarshal(data, &legacy); err != nil {
		return fmt.Errorf("memory: decode store: %w", err)
	}
	s.sessions = legacy
	s.versions = make(map[string]uint64, len(legacy))
	s.metadata = make(map[string]SessionMetadata, len(legacy))
	for key := range legacy {
		s.versions[key] = 1
	}
	s.populateMissingMetadataLocked()
	return nil
}

func (s *FileStore) persistLocked() error {
	data, err := json.MarshalIndent(fileStoreData{Sessions: s.sessions, Versions: s.versions, Metadata: s.metadata}, "", "  ")
	if err != nil {
		return fmt.Errorf("memory: encode store: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".memory-*")
	if err != nil {
		return fmt.Errorf("memory: create store temp: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("memory: secure store temp: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("memory: write store: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("memory: sync store: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("memory: close store: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("memory: commit store: %w", err)
	}
	if dir, err := os.Open(filepath.Dir(s.path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func contextError(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}

func cloneMessages(messages []provider.Message) []provider.Message {
	if messages == nil {
		return nil
	}
	clone := make([]provider.Message, len(messages))
	for n, message := range messages {
		clone[n] = message
		if message.ToolCalls != nil {
			clone[n].ToolCalls = append([]provider.ToolCall(nil), message.ToolCalls...)
		}
	}
	return clone
}
