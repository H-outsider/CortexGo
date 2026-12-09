package memory

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/tenant"
)

// sessionTable holds the tenant-scoped session state shared by InMemory and
// FileStore. It is not synchronized; callers must hold their store's lock.
// Stored message slices are owned exclusively by the table: every value
// entering or leaving it is cloned.
type sessionTable struct {
	sessions map[string][]provider.Message
	versions map[string]uint64
	metadata map[string]SessionMetadata
}

func newSessionTable() sessionTable {
	return sessionTable{
		sessions: make(map[string][]provider.Message),
		versions: make(map[string]uint64),
		metadata: make(map[string]SessionMetadata),
	}
}

// write appends or replaces messages after checking the optional expected
// version and the archived flag, all under the caller's lock.
func (t *sessionTable) write(ctx context.Context, sessionID string, expected *uint64, replace bool, messages []provider.Message, maxMessages int, now time.Time) (uint64, error) {
	key := tenant.ScopeID(ctx, sessionID)
	actual := t.versions[key]
	if expected != nil && actual != *expected {
		return actual, &VersionConflictError{SessionID: sessionID, Expected: *expected, Actual: actual}
	}
	if t.metadata[key].ArchivedAt != nil {
		return actual, &SessionArchivedError{SessionID: sessionID}
	}
	var next []provider.Message
	if replace {
		next = cloneMessages(messages)
	} else {
		// The stored slice is never exposed, so appending into its spare
		// capacity avoids copying the whole conversation on every write.
		next = append(t.sessions[key], cloneMessages(messages)...)
	}
	t.sessions[key] = trimOwned(next, maxMessages)
	t.versions[key] = actual + 1
	t.touch(ctx, key, sessionID, now, true)
	return actual + 1, nil
}

// touch records an access (and optionally a write) in the session metadata.
func (t *sessionTable) touch(ctx context.Context, key, sessionID string, now time.Time, write bool) {
	metadata := t.metadata[key]
	if metadata.CreatedAt.IsZero() {
		metadata = SessionMetadata{TenantID: tenant.ID(ctx), SessionID: sessionID, CreatedAt: now}
	}
	metadata.LastAccessedAt = now
	if write {
		metadata.UpdatedAt = now
	}
	metadata.MessageCount = len(t.sessions[key])
	metadata.Version = t.versions[key]
	t.metadata[key] = metadata
}

// load returns a copy of the session and refreshes its access time. It reports
// whether the session exists (and therefore whether state changed).
func (t *sessionTable) load(ctx context.Context, sessionID string, now time.Time) (Snapshot, bool) {
	key := tenant.ScopeID(ctx, sessionID)
	_, exists := t.metadata[key]
	if exists {
		t.touch(ctx, key, sessionID, now, false)
	}
	return Snapshot{
		Messages: cloneMessages(t.sessions[key]),
		Version:  t.versions[key],
		Metadata: cloneMetadata(t.metadata[key]),
	}, exists
}

func (t *sessionTable) metadataFor(ctx context.Context, sessionID string) SessionMetadata {
	return cloneMetadata(t.metadata[tenant.ScopeID(ctx, sessionID)])
}

func (t *sessionTable) archive(ctx context.Context, sessionID string, now time.Time) {
	key := tenant.ScopeID(ctx, sessionID)
	t.touch(ctx, key, sessionID, now, false)
	metadata := t.metadata[key]
	archivedAt := now
	metadata.ArchivedAt = &archivedAt
	metadata.UpdatedAt = now
	t.metadata[key] = metadata
}

// remove deletes a session but bumps its version so writers holding an older
// snapshot observe the deletion as a conflict.
func (t *sessionTable) remove(ctx context.Context, sessionID string) {
	key := tenant.ScopeID(ctx, sessionID)
	delete(t.sessions, key)
	t.versions[key]++
	delete(t.metadata, key)
}

func (t *sessionTable) cleanupExpired(before time.Time) int64 {
	var deleted int64
	for key, metadata := range t.metadata {
		if !metadata.LastAccessedAt.IsZero() && metadata.LastAccessedAt.Before(before) {
			delete(t.sessions, key)
			delete(t.versions, key)
			delete(t.metadata, key)
			deleted++
		}
	}
	return deleted
}

// validateSessionID rejects NUL, the tenant scope separator. Without this an
// unscoped caller could address "<tenant>\x00<session>" directly.
func validateSessionID(sessionID string) error {
	if strings.Contains(sessionID, "\x00") {
		return fmt.Errorf("memory: session ID must not contain NUL")
	}
	return nil
}

func cloneMetadata(metadata SessionMetadata) SessionMetadata {
	if metadata.ArchivedAt != nil {
		archivedAt := *metadata.ArchivedAt
		metadata.ArchivedAt = &archivedAt
	}
	return metadata
}
