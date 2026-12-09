package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/tenant"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// MemorySession is the database representation of one conversation. The
// composite key keeps the same session ID isolated across tenants.
type MemorySession struct {
	TenantID       string     `gorm:"primaryKey;size:128"`
	SessionID      string     `gorm:"primaryKey;size:512"`
	Version        uint64     `gorm:"not null"`
	Messages       []byte     `gorm:"type:jsonb;not null"`
	MessageCount   int        `gorm:"not null;default:0"`
	CreatedAt      time.Time  `gorm:"not null"`
	UpdatedAt      time.Time  `gorm:"not null"`
	LastAccessedAt time.Time  `gorm:"not null;index"`
	ArchivedAt     *time.Time `gorm:"index"`
}

// GORMStore provides an optimistic-concurrency conversation store for
// PostgreSQL and other GORM-supported databases. PostgreSQL is the production
// target; FOR UPDATE is used to serialize writes to each session row.
type GORMStore struct {
	DB     *gorm.DB
	policy LifecyclePolicy
	now    func() time.Time
}

func NewGORMStore(db *gorm.DB, policies ...LifecyclePolicy) *GORMStore {
	policy := LifecyclePolicy{MaxMessages: DefaultMaxSessionMessages}
	if len(policies) > 0 {
		policy = normalizePolicy(policies[0])
	}
	return &GORMStore{DB: db, policy: policy, now: time.Now}
}

func (s *GORMStore) Migrate(ctx context.Context) error {
	if s == nil || s.DB == nil {
		return fmt.Errorf("memory: database is required")
	}
	db := s.DB.WithContext(normalizeContext(ctx))
	if err := db.AutoMigrate(&MemorySession{}); err != nil {
		return err
	}
	// Give rows from the pre-lifecycle schema a full TTL window instead of
	// treating their newly added zero timestamp as immediately expired.
	now := s.currentTime()
	return db.Model(&MemorySession{}).
		Where("last_accessed_at = ?", time.Time{}).
		Updates(map[string]any{"created_at": now, "updated_at": now, "last_accessed_at": now}).Error
}

func (s *GORMStore) Append(ctx context.Context, sessionID string, messages ...provider.Message) error {
	_, err := s.mutate(ctx, sessionID, nil, false, messages...)
	return err
}

func (s *GORMStore) List(ctx context.Context, sessionID string) ([]provider.Message, error) {
	snapshot, err := s.Load(ctx, sessionID)
	return snapshot.Messages, err
}

func (s *GORMStore) Replace(ctx context.Context, sessionID string, messages ...provider.Message) error {
	_, err := s.mutate(ctx, sessionID, nil, true, messages...)
	return err
}

func (s *GORMStore) Load(ctx context.Context, sessionID string) (Snapshot, error) {
	if err := s.validateSession(sessionID); err != nil {
		return Snapshot{}, err
	}
	ctx = normalizeContext(ctx)
	var row MemorySession
	err := s.DB.WithContext(ctx).Where("tenant_id = ? AND session_id = ?", tenant.ID(ctx), sessionID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Snapshot{}, nil
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("memory: load session: %w", err)
	}
	messages, err := decodeStoredMessages(row.Messages)
	if err != nil {
		return Snapshot{}, err
	}
	now := s.currentTime()
	// The touch runs outside the write transaction, so guard it with the
	// version that was read: a writer that committed in between has already
	// refreshed last_accessed_at and must not get its message_count replaced
	// with this stale value.
	if err := s.DB.WithContext(ctx).Model(&MemorySession{}).
		Where("tenant_id = ? AND session_id = ? AND version = ?", tenant.ID(ctx), sessionID, row.Version).
		UpdateColumns(map[string]any{"last_accessed_at": now, "message_count": len(messages)}).Error; err != nil {
		return Snapshot{}, fmt.Errorf("memory: touch session: %w", err)
	}
	row.LastAccessedAt = now
	row.MessageCount = len(messages)
	return Snapshot{Messages: messages, Version: row.Version, Metadata: metadataFromRow(row)}, nil
}

func (s *GORMStore) AppendIfVersion(ctx context.Context, sessionID string, expected uint64, messages ...provider.Message) (uint64, error) {
	return s.mutate(ctx, sessionID, &expected, false, messages...)
}

func (s *GORMStore) ReplaceIfVersion(ctx context.Context, sessionID string, expected uint64, messages ...provider.Message) (uint64, error) {
	return s.mutate(ctx, sessionID, &expected, true, messages...)
}

// Delete keeps a versioned tombstone so writers holding an older snapshot
// cannot recreate deleted history without observing the deletion.
func (s *GORMStore) Delete(ctx context.Context, sessionID string) error {
	_, err := s.mutate(ctx, sessionID, nil, true)
	return err
}

func (s *GORMStore) mutate(ctx context.Context, sessionID string, expected *uint64, replace bool, messages ...provider.Message) (uint64, error) {
	if err := s.validateSession(sessionID); err != nil {
		return 0, err
	}
	ctx = normalizeContext(ctx)
	tenantID := tenant.ID(ctx)
	now := s.currentTime()
	var version uint64
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		empty, err := json.Marshal([]provider.Message{})
		if err != nil {
			return fmt.Errorf("memory: encode empty session: %w", err)
		}
		row := MemorySession{
			TenantID: tenantID, SessionID: sessionID, Messages: empty,
			CreatedAt: now, UpdatedAt: now, LastAccessedAt: now,
		}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "session_id"}},
			DoNothing: true,
		}).Create(&row).Error; err != nil {
			return fmt.Errorf("memory: initialize session: %w", err)
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("tenant_id = ? AND session_id = ?", tenantID, sessionID).
			First(&row).Error; err != nil {
			return fmt.Errorf("memory: lock session: %w", err)
		}
		if expected != nil && row.Version != *expected {
			return &VersionConflictError{SessionID: sessionID, Expected: *expected, Actual: row.Version}
		}
		if row.ArchivedAt != nil {
			return &SessionArchivedError{SessionID: sessionID}
		}
		current, err := decodeStoredMessages(row.Messages)
		if err != nil {
			return err
		}
		var next []provider.Message
		if replace {
			next = cloneMessages(messages)
		} else {
			next = append(current, messages...)
		}
		next = trimOwned(next, s.policy.MaxMessages)
		encoded, err := json.Marshal(next)
		if err != nil {
			return fmt.Errorf("memory: encode session: %w", err)
		}
		version = row.Version + 1
		result := tx.Model(&MemorySession{}).
			Where("tenant_id = ? AND session_id = ? AND version = ?", tenantID, sessionID, row.Version).
			Updates(map[string]any{
				"messages": encoded, "version": version, "message_count": len(next),
				"last_accessed_at": now, "updated_at": now,
			})
		if result.Error != nil {
			return fmt.Errorf("memory: update session: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			var actual MemorySession
			if loadErr := tx.Where("tenant_id = ? AND session_id = ?", tenantID, sessionID).First(&actual).Error; loadErr == nil {
				return &VersionConflictError{SessionID: sessionID, Expected: row.Version, Actual: actual.Version}
			}
			return fmt.Errorf("memory: update session affected %d rows", result.RowsAffected)
		}
		return nil
	})
	return version, err
}

func metadataFromRow(row MemorySession) SessionMetadata {
	return SessionMetadata{
		TenantID: row.TenantID, SessionID: row.SessionID, Version: row.Version,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, LastAccessedAt: row.LastAccessedAt,
		MessageCount: row.MessageCount, ArchivedAt: row.ArchivedAt,
	}
}

func (s *GORMStore) Metadata(ctx context.Context, sessionID string) (SessionMetadata, error) {
	if err := s.validateSession(sessionID); err != nil {
		return SessionMetadata{}, err
	}
	ctx = normalizeContext(ctx)
	var row MemorySession
	err := s.DB.WithContext(ctx).Where("tenant_id = ? AND session_id = ?", tenant.ID(ctx), sessionID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return SessionMetadata{}, nil
	}
	if err != nil {
		return SessionMetadata{}, fmt.Errorf("memory: load session metadata: %w", err)
	}
	return metadataFromRow(row), nil
}

func (s *GORMStore) ListPage(ctx context.Context, sessionID string, request PageRequest) (MessagePage, error) {
	messages, err := s.List(ctx, sessionID)
	if err != nil {
		return MessagePage{}, err
	}
	return pageMessages(messages, request), nil
}

func (s *GORMStore) Archive(ctx context.Context, sessionID string) error {
	if err := s.validateSession(sessionID); err != nil {
		return err
	}
	ctx = normalizeContext(ctx)
	now := s.currentTime()
	result := s.DB.WithContext(ctx).Model(&MemorySession{}).
		Where("tenant_id = ? AND session_id = ?", tenant.ID(ctx), sessionID).
		Updates(map[string]any{"archived_at": now, "updated_at": now})
	if result.Error != nil {
		return fmt.Errorf("memory: archive session: %w", result.Error)
	}
	return nil
}

func (s *GORMStore) CleanupExpired(ctx context.Context, before time.Time) (int64, error) {
	if s == nil || s.DB == nil {
		return 0, fmt.Errorf("memory: database is required")
	}
	result := s.DB.WithContext(normalizeContext(ctx)).
		Where("last_accessed_at < ?", before.UTC()).Delete(&MemorySession{})
	if result.Error != nil {
		return 0, fmt.Errorf("memory: cleanup expired sessions: %w", result.Error)
	}
	return result.RowsAffected, nil
}

func (s *GORMStore) LifecyclePolicy() LifecyclePolicy { return s.policy }

func (s *GORMStore) currentTime() time.Time {
	if s.now == nil {
		return time.Now().UTC()
	}
	return s.now().UTC()
}

func (s *GORMStore) validateSession(sessionID string) error {
	if s == nil || s.DB == nil {
		return fmt.Errorf("memory: database is required")
	}
	if strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("memory: session ID is required")
	}
	return nil
}

func decodeStoredMessages(data []byte) ([]provider.Message, error) {
	if len(data) == 0 {
		return nil, nil
	}
	var messages []provider.Message
	if err := json.Unmarshal(data, &messages); err != nil {
		return nil, fmt.Errorf("memory: decode stored messages: %w", err)
	}
	return messages, nil
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

var _ VersionedStore = (*GORMStore)(nil)
var _ LifecycleStore = (*GORMStore)(nil)
