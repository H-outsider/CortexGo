package tasks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cortexgo/cortexgo/internal/apperror"
	"github.com/cortexgo/cortexgo/internal/tenant"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	// ErrTaskLeaseLost means a worker no longer owns the task or its lease has
	// expired, so it must not complete or fail the task.
	ErrTaskLeaseLost = errors.New("tasks: task lease lost")
	// ErrTaskClaimContended means repeated atomic claim attempts lost races to
	// other workers. Callers may retry Claim later.
	ErrTaskClaimContended = errors.New("tasks: task claim contended")
)

const maxClaimAttempts = 16

// PersistentTask is the database representation of a queued task. Payload is
// intentionally opaque so applications can deserialize it into a core.Task.
type PersistentTask struct {
	ID            string `gorm:"primaryKey"`
	Kind          string `gorm:"index"`
	TenantID      string `gorm:"index"`
	Payload       []byte `gorm:"type:jsonb"`
	Status        Status `gorm:"index"`
	Attempts      int
	LockedBy      string `gorm:"index"`
	LockedUntil   *time.Time
	NextAttemptAt *time.Time `gorm:"index"`
	LastError     string
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

type GORMStore struct {
	DB          *gorm.DB
	RetryPolicy RetryPolicy
	ErrorLogger func(taskID string, err error)
}

func NewGORMStore(db *gorm.DB) *GORMStore {
	return &GORMStore{DB: db, RetryPolicy: DefaultRetryPolicy()}
}
func (s *GORMStore) Migrate(ctx context.Context) error {
	return s.DB.WithContext(ctx).AutoMigrate(&PersistentTask{})
}
func (s *GORMStore) Enqueue(ctx context.Context, task PersistentTask) error {
	if task.Status == "" {
		task.Status = Queued
	}
	ctxTenant := tenant.ID(ctx)
	if task.TenantID == "" {
		task.TenantID = ctxTenant
	} else if ctxTenant != "" && task.TenantID != ctxTenant {
		return fmt.Errorf("tasks: task tenant %q does not match request tenant %q", task.TenantID, ctxTenant)
	}
	// Timestamps are compared in SQL; store them in one zone so text-based
	// comparisons (SQLite) agree with chronological order.
	task.NextAttemptAt = utcPtr(task.NextAttemptAt)
	task.LockedUntil = utcPtr(task.LockedUntil)
	return s.DB.WithContext(ctx).Create(&task).Error
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	utc := t.UTC()
	return &utc
}
func (s *GORMStore) Get(ctx context.Context, id string) (PersistentTask, error) {
	var t PersistentTask
	query := s.DB.WithContext(ctx).Where("id = ?", id)
	if tenantID := tenant.ID(ctx); tenantID != "" {
		query = query.Where("tenant_id = ?", tenantID)
	}
	err := query.First(&t).Error
	return t, err
}
func (s *GORMStore) Claim(ctx context.Context, worker string, lease time.Duration) (PersistentTask, error) {
	if err := s.validateClaim(worker, lease); err != nil {
		return PersistentTask{}, err
	}
	ctx = normalizeTaskContext(ctx)
	policy := s.RetryPolicy.normalized()
	for attempt := 0; attempt < maxClaimAttempts; {
		var claimed PersistentTask
		var exhausted *PersistentTask
		err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			now := time.Now().UTC()
			var candidate PersistentTask
			query := claimableQuery(tx, now)
			if s.DB.Dialector.Name() == "postgres" {
				query = query.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
			}
			if err := query.Order("created_at ASC").First(&candidate).Error; err != nil {
				return err
			}

			if candidate.Status == Running && candidate.Attempts >= policy.MaxAttempts {
				// Every allowed execution started and none reported back before
				// its lease expired (e.g. the task crashes its worker). Stop
				// re-running it.
				lastError := fmt.Sprintf("lease_expired: task lease expired after %d attempts", candidate.Attempts)
				result := claimableQuery(tx.Model(&PersistentTask{}), now).
					Where("id = ?", candidate.ID).
					Updates(map[string]any{
						"status":          DeadLetter,
						"locked_by":       "",
						"locked_until":    nil,
						"next_attempt_at": nil,
						"last_error":      lastError,
					})
				if result.Error != nil {
					return result.Error
				}
				if result.RowsAffected != 1 {
					return ErrTaskClaimContended
				}
				candidate.LastError = lastError
				exhausted = &candidate
				return nil
			}

			expires := now.Add(lease)
			result := claimableQuery(tx.Model(&PersistentTask{}), now).
				Where("id = ?", candidate.ID).
				Updates(map[string]any{
					"status":          Running,
					"attempts":        gorm.Expr("attempts + 1"),
					"locked_by":       worker,
					"locked_until":    expires,
					"next_attempt_at": nil,
					"last_error":      "",
				})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return ErrTaskClaimContended
			}
			candidate.Status = Running
			candidate.Attempts++
			candidate.LockedBy = worker
			candidate.LockedUntil = &expires
			candidate.NextAttemptAt = nil
			candidate.LastError = ""
			claimed = candidate
			return nil
		})
		if err == nil && exhausted != nil {
			// The candidate was dead-lettered, not lost to a race; look for
			// another task without spending a contention attempt.
			if s.ErrorLogger != nil {
				s.ErrorLogger(exhausted.ID, fmt.Errorf("%w: %s", ErrTaskLeaseLost, exhausted.LastError))
			}
			continue
		}
		if err == nil {
			return claimed, nil
		}
		if errors.Is(err, ErrTaskClaimContended) {
			attempt++
			continue
		}
		return PersistentTask{}, err
	}
	return PersistentTask{}, ErrTaskClaimContended
}

// Complete finishes a task only when worker still owns a non-expired lease.
// Retryable failures move to Retrying with exponential backoff; permanent or
// exhausted failures move to DeadLetter.
func (s *GORMStore) Complete(ctx context.Context, id, worker string, errValue error) error {
	if s == nil || s.DB == nil {
		return fmt.Errorf("tasks: database is required")
	}
	if strings.TrimSpace(id) == "" || strings.TrimSpace(worker) == "" {
		return fmt.Errorf("tasks: task ID and worker are required")
	}
	ctx = normalizeTaskContext(ctx)
	now := time.Now().UTC()
	policy := s.RetryPolicy.normalized()
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var task PersistentTask
		query := tx.Where("id = ? AND locked_by = ? AND status = ? AND locked_until IS NOT NULL AND locked_until > ?", id, worker, Running, now)
		if tenantID := tenant.ID(ctx); tenantID != "" {
			query = query.Where("tenant_id = ?", tenantID)
		}
		if s.DB.Dialector.Name() == "postgres" {
			query = query.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := query.First(&task).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: task %q worker %q", ErrTaskLeaseLost, id, worker)
			}
			return err
		}

		updates := map[string]any{
			"status":          Completed,
			"locked_until":    nil,
			"locked_by":       "",
			"next_attempt_at": nil,
			"last_error":      "",
		}
		if errValue != nil {
			public := apperror.From(errValue)
			updates["last_error"] = public.Code + ": " + public.Message
			if policy.retryable(errValue) && task.Attempts < policy.MaxAttempts {
				nextAttemptAt := now.Add(policy.Delay(task.Attempts)).UTC()
				updates["status"] = Retrying
				updates["next_attempt_at"] = nextAttemptAt
			} else {
				updates["status"] = DeadLetter
			}
		}

		update := tx.Model(&PersistentTask{}).
			Where("id = ? AND locked_by = ? AND status = ? AND locked_until IS NOT NULL AND locked_until > ?", id, worker, Running, now)
		if tenantID := tenant.ID(ctx); tenantID != "" {
			update = update.Where("tenant_id = ?", tenantID)
		}
		result := update.Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("%w: task %q worker %q", ErrTaskLeaseLost, id, worker)
		}
		return nil
	})
	if err == nil && errValue != nil && s.ErrorLogger != nil {
		s.ErrorLogger(id, errValue)
	}
	return err
}

func (s *GORMStore) validateClaim(worker string, lease time.Duration) error {
	if s == nil || s.DB == nil {
		return fmt.Errorf("tasks: database is required")
	}
	if strings.TrimSpace(worker) == "" {
		return fmt.Errorf("tasks: worker is required")
	}
	if lease <= 0 {
		return fmt.Errorf("tasks: lease must be positive")
	}
	return nil
}

func normalizeTaskContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func claimableQuery(db *gorm.DB, now time.Time) *gorm.DB {
	return db.Where(
		"(status = ? AND (next_attempt_at IS NULL OR next_attempt_at <= ?)) OR "+
			"(status = ? AND (next_attempt_at IS NULL OR next_attempt_at <= ?)) OR "+
			"(status = ? AND (locked_until IS NULL OR locked_until < ?))",
		Queued,
		now,
		Retrying,
		now,
		Running,
		now,
	)
}
