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
)

// FileStore persists conversation sessions as a versioned JSON document. A
// sidecar advisory lock coordinates multiple processes using the same path.
type FileStore struct {
	mu     sync.Mutex
	path   string
	table  sessionTable
	policy LifecyclePolicy
	now    func() time.Time
	// loaded identifies the on-disk document that table currently mirrors.
	// While the advisory lock is held and the file still matches it, the
	// document does not need to be reread and decoded.
	loaded fileStamp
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
	store := &FileStore{path: path, table: newSessionTable(), policy: policy, now: time.Now}
	if err := store.withDiskLock(context.Background(), func() (bool, error) { return false, nil }); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FileStore) Append(ctx context.Context, sessionID string, messages ...provider.Message) error {
	_, err := s.write(ctx, sessionID, nil, false, messages)
	return err
}

func (s *FileStore) List(ctx context.Context, sessionID string) ([]provider.Message, error) {
	snapshot, err := s.Load(ctx, sessionID)
	return snapshot.Messages, err
}

// Delete removes a session while keeping a version tombstone.
func (s *FileStore) Delete(ctx context.Context, sessionID string) error {
	return s.locked(ctx, sessionID, func() (bool, error) {
		s.table.remove(ctx, sessionID)
		return true, nil
	})
}

func (s *FileStore) Replace(ctx context.Context, sessionID string, messages ...provider.Message) error {
	_, err := s.write(ctx, sessionID, nil, true, messages)
	return err
}

func (s *FileStore) Load(ctx context.Context, sessionID string) (Snapshot, error) {
	var snapshot Snapshot
	err := s.locked(ctx, sessionID, func() (bool, error) {
		var exists bool
		snapshot, exists = s.table.load(ctx, sessionID, s.now().UTC())
		return exists, nil
	})
	return snapshot, err
}

func (s *FileStore) AppendIfVersion(ctx context.Context, sessionID string, expected uint64, messages ...provider.Message) (uint64, error) {
	return s.write(ctx, sessionID, &expected, false, messages)
}

func (s *FileStore) ReplaceIfVersion(ctx context.Context, sessionID string, expected uint64, messages ...provider.Message) (uint64, error) {
	return s.write(ctx, sessionID, &expected, true, messages)
}

func (s *FileStore) write(ctx context.Context, sessionID string, expected *uint64, replace bool, messages []provider.Message) (uint64, error) {
	var version uint64
	err := s.locked(ctx, sessionID, func() (bool, error) {
		var err error
		version, err = s.table.write(ctx, sessionID, expected, replace, messages, s.policy.MaxMessages, s.now().UTC())
		return err == nil, err
	})
	if err != nil {
		return 0, err
	}
	return version, nil
}

func (s *FileStore) Metadata(ctx context.Context, sessionID string) (SessionMetadata, error) {
	var metadata SessionMetadata
	err := s.locked(ctx, sessionID, func() (bool, error) {
		metadata = s.table.metadataFor(ctx, sessionID)
		return false, nil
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
	return s.locked(ctx, sessionID, func() (bool, error) {
		s.table.archive(ctx, sessionID, s.now().UTC())
		return true, nil
	})
}

func (s *FileStore) CleanupExpired(ctx context.Context, before time.Time) (int64, error) {
	if err := contextError(ctx); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var deleted int64
	err := s.withDiskLock(ctx, func() (bool, error) {
		deleted = s.table.cleanupExpired(before)
		return deleted > 0, nil
	})
	return deleted, err
}

func (s *FileStore) LifecyclePolicy() LifecyclePolicy { return s.policy }

// locked validates the session ID and runs fn with both the in-process mutex
// and the cross-process file lock held. fn reports whether it changed state
// that must be persisted.
func (s *FileStore) locked(ctx context.Context, sessionID string, fn func() (bool, error)) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if sessionID == "" {
		return fmt.Errorf("memory: session ID is required")
	}
	if err := validateSessionID(sessionID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withDiskLock(ctx, fn)
}

func (s *FileStore) withDiskLock(ctx context.Context, fn func() (bool, error)) error {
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
	defer func() { _ = lock.Close() }()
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
	// Closing the descriptor releases the lock as well, so an unlock failure
	// cannot leave the store locked.
	defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }()
	if err := s.reloadLocked(); err != nil {
		return err
	}
	changed, err := fn()
	if err == nil && changed {
		err = s.persistLocked()
	}
	if err != nil {
		// The table may hold changes that never reached disk; force the next
		// operation to reread the authoritative document.
		s.loaded = fileStamp{}
	}
	return err
}

// reloadLocked refreshes the table from disk unless the file is unchanged
// since this store last read or wrote it.
func (s *FileStore) reloadLocked() error {
	stamp, err := statFile(s.path)
	if err != nil {
		return fmt.Errorf("memory: stat store: %w", err)
	}
	if stamp.valid && stamp == s.loaded {
		return nil
	}
	s.loaded = fileStamp{}
	if stamp.valid && !stamp.exists {
		s.table = newSessionTable()
		s.loaded = stamp
		return nil
	}
	data, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		s.table = newSessionTable()
		return nil
	}
	if err != nil {
		return fmt.Errorf("memory: read store: %w", err)
	}
	table, err := decodeFileStore(data, s.now().UTC())
	if err != nil {
		return err
	}
	s.table = table
	s.loaded = stamp
	return nil
}

func decodeFileStore(data []byte, now time.Time) (sessionTable, error) {
	table := newSessionTable()
	var stored fileStoreData
	if err := json.Unmarshal(data, &stored); err == nil && stored.Sessions != nil {
		table.sessions = stored.Sessions
		if stored.Versions != nil {
			table.versions = stored.Versions
		}
		if stored.Metadata != nil {
			table.metadata = stored.Metadata
		}
		populateMissingMetadata(&table, now)
		return table, nil
	}
	var legacy map[string][]provider.Message
	if err := json.Unmarshal(data, &legacy); err != nil {
		return sessionTable{}, fmt.Errorf("memory: decode store: %w", err)
	}
	if legacy != nil {
		table.sessions = legacy
	}
	for key := range legacy {
		table.versions[key] = 1
	}
	populateMissingMetadata(&table, now)
	return table, nil
}

func populateMissingMetadata(table *sessionTable, now time.Time) {
	for key, messages := range table.sessions {
		if metadata := table.metadata[key]; !metadata.CreatedAt.IsZero() {
			continue
		}
		tenantID, sessionID := "", key
		if parts := strings.SplitN(key, "\x00", 2); len(parts) == 2 {
			tenantID, sessionID = parts[0], parts[1]
		}
		table.metadata[key] = SessionMetadata{
			TenantID: tenantID, SessionID: sessionID, CreatedAt: now,
			UpdatedAt: now, LastAccessedAt: now, MessageCount: len(messages), Version: table.versions[key],
		}
	}
}

func (s *FileStore) persistLocked() error {
	data, err := json.Marshal(fileStoreData{Sessions: s.table.sessions, Versions: s.table.versions, Metadata: s.table.metadata})
	if err != nil {
		return fmt.Errorf("memory: encode store: %w", err)
	}
	if err := writeFileAtomic(s.path, data, ".memory-*"); err != nil {
		return fmt.Errorf("memory: persist store: %w", err)
	}
	stamp, err := statFile(s.path)
	if err != nil {
		return fmt.Errorf("memory: stat store: %w", err)
	}
	s.loaded = stamp
	return nil
}

// fileStamp identifies one version of the store document. Every commit
// renames a fresh temp file into place while the previous file still exists,
// so a different inode, size or modification time means another writer
// replaced the document.
type fileStamp struct {
	valid  bool
	exists bool
	dev    uint64
	ino    uint64
	size   int64
	mtime  int64
}

func statFile(path string) (fileStamp, error) {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return fileStamp{valid: true}, nil
	}
	if err != nil {
		return fileStamp{}, err
	}
	sys, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		// Without inode identity the stamp is not trustworthy; always reload.
		return fileStamp{exists: true}, nil
	}
	return fileStamp{
		valid: true, exists: true, size: info.Size(), mtime: info.ModTime().UnixNano(),
		dev: uint64(sys.Dev), ino: uint64(sys.Ino), //nolint:unconvert // field widths differ across platforms
	}, nil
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

// cloneMessages deep-copies messages, packing all tool calls into one backing
// array. Each clone's ToolCalls is capacity-limited so appending to one
// message cannot overwrite its neighbour.
func cloneMessages(messages []provider.Message) []provider.Message {
	if messages == nil {
		return nil
	}
	clone := make([]provider.Message, len(messages))
	copy(clone, messages)
	calls := 0
	for n := range messages {
		calls += len(messages[n].ToolCalls)
	}
	var pool []provider.ToolCall
	if calls > 0 {
		pool = make([]provider.ToolCall, 0, calls)
	}
	for n := range clone {
		toolCalls := messages[n].ToolCalls
		if len(toolCalls) == 0 {
			clone[n].ToolCalls = nil
			continue
		}
		start := len(pool)
		pool = append(pool, toolCalls...)
		clone[n].ToolCalls = pool[start:len(pool):len(pool)]
	}
	return clone
}
