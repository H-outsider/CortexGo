package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/tenant"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// MemorySession is the database representation of one conversation. The
// composite key keeps the same session ID isolated across tenants.
type MemorySession struct {
	TenantID  string `gorm:"primaryKey;size:128"`
	SessionID string `gorm:"primaryKey;size:512"`
	Version   uint64 `gorm:"not null"`
	Messages  []byte `gorm:"type:jsonb;not null"`
}

// GORMStore provides an optimistic-concurrency conversation store for
// PostgreSQL and other GORM-supported databases. PostgreSQL is the production
// target; FOR UPDATE is used to serialize writes to each session row.
type GORMStore struct{ DB *gorm.DB }

func NewGORMStore(db *gorm.DB) *GORMStore { return &GORMStore{DB: db} }

func (s *GORMStore) Migrate(ctx context.Context) error {
	if s == nil || s.DB == nil {
		return fmt.Errorf("memory: database is required")
	}
	return s.DB.WithContext(normalizeContext(ctx)).AutoMigrate(&MemorySession{})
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
	return Snapshot{Messages: messages, Version: row.Version}, nil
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
	var version uint64
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		empty, err := json.Marshal([]provider.Message{})
		if err != nil {
			return fmt.Errorf("memory: encode empty session: %w", err)
		}
		row := MemorySession{TenantID: tenantID, SessionID: sessionID, Messages: empty}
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
		current, err := decodeStoredMessages(row.Messages)
		if err != nil {
			return err
		}
		var next []provider.Message
		if replace {
			next = cloneMessages(messages)
		} else {
			next = append(current, cloneMessages(messages)...)
		}
		encoded, err := json.Marshal(next)
		if err != nil {
			return fmt.Errorf("memory: encode session: %w", err)
		}
		version = row.Version + 1
		result := tx.Model(&MemorySession{}).
			Where("tenant_id = ? AND session_id = ? AND version = ?", tenantID, sessionID, row.Version).
			Updates(map[string]any{"messages": encoded, "version": version})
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
