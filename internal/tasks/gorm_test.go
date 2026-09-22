package tasks

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestGORMStoreClaimIsAtomicAcrossWorkers(t *testing.T) {
	store := newTestGORMStore(t)
	if err := store.Enqueue(context.Background(), PersistentTask{ID: "task-1", Kind: "test", Status: Queued}); err != nil {
		t.Fatal(err)
	}

	const workers = 20
	start := make(chan struct{})
	results := make(chan error, workers)
	var executions int32
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			task, err := store.Claim(context.Background(), fmt.Sprintf("worker-%d", worker), time.Minute)
			if err == nil && task.ID == "task-1" {
				atomic.AddInt32(&executions, 1)
			}
			results <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)

	winners := 0
	for err := range results {
		if err == nil {
			winners++
		}
	}
	if winners != 1 || atomic.LoadInt32(&executions) != 1 {
		t.Fatalf("winners=%d executions=%d", winners, executions)
	}

	var task PersistentTask
	if err := store.DB.First(&task, "id = ?", "task-1").Error; err != nil {
		t.Fatal(err)
	}
	if task.Status != Running || task.Attempts != 1 || task.LockedBy == "" || task.LockedUntil == nil || !task.LockedUntil.After(time.Now()) {
		t.Fatalf("claimed task = %#v", task)
	}
}

func TestGORMStoreReclaimsExpiredLeaseAndRejectsStaleWorker(t *testing.T) {
	store := newTestGORMStore(t)
	ctx := context.Background()
	if err := store.Enqueue(ctx, PersistentTask{ID: "task-1", Kind: "test", Status: Queued}); err != nil {
		t.Fatal(err)
	}

	first, err := store.Claim(ctx, "worker-a", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	expired := time.Now().Add(-time.Minute).UTC()
	if err := store.DB.Model(&PersistentTask{}).Where("id = ?", first.ID).Update("locked_until", expired).Error; err != nil {
		t.Fatal(err)
	}

	second, err := store.Claim(ctx, "worker-b", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID || second.Attempts != 2 || second.LockedBy != "worker-b" {
		t.Fatalf("reclaimed task = %#v", second)
	}
	if err := store.Complete(ctx, first.ID, "worker-a", nil); !errors.Is(err, ErrTaskLeaseLost) {
		t.Fatalf("stale complete error = %v", err)
	}
	if err := store.Complete(ctx, second.ID, "worker-b", nil); err != nil {
		t.Fatal(err)
	}

	var task PersistentTask
	if err := store.DB.First(&task, "id = ?", second.ID).Error; err != nil {
		t.Fatal(err)
	}
	if task.Status != Completed || task.LockedBy != "" || task.LockedUntil != nil || task.Attempts != 2 {
		t.Fatalf("completed task = %#v", task)
	}
}

func TestGORMStoreRetriesAndDeadLettersAfterMaxAttempts(t *testing.T) {
	store := newTestGORMStore(t)
	store.RetryPolicy = RetryPolicy{MaxAttempts: 3, BaseDelay: time.Hour, MaxDelay: 2 * time.Hour}
	var logged error
	store.ErrorLogger = func(_ string, err error) { logged = err }
	ctx := context.Background()
	if err := store.Enqueue(ctx, PersistentTask{ID: "task-1", Kind: "test", Status: Queued}); err != nil {
		t.Fatal(err)
	}

	for attempt := 1; attempt <= 3; attempt++ {
		task, err := store.Claim(ctx, fmt.Sprintf("worker-%d", attempt), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if task.Attempts != attempt {
			t.Fatalf("attempt=%d claimed attempts=%d", attempt, task.Attempts)
		}
		errValue := Retryable(errors.New("temporary backend failure"))
		if err := store.Complete(ctx, task.ID, task.LockedBy, errValue); err != nil {
			t.Fatal(err)
		}
		stored := loadTask(t, store, task.ID)
		if attempt < 3 {
			if stored.Status != Retrying || stored.NextAttemptAt == nil || !stored.NextAttemptAt.After(time.Now()) {
				t.Fatalf("attempt=%d stored task=%#v", attempt, stored)
			}
			expireNextAttempt(t, store, task.ID)
		} else if stored.Status != DeadLetter || stored.NextAttemptAt != nil {
			t.Fatalf("dead-letter task=%#v", stored)
		}
	}
	if logged == nil {
		t.Fatal("retry failures were not logged")
	}
	if _, err := store.Claim(ctx, "worker-after-dead-letter", time.Minute); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("dead-letter task was claimed: %v", err)
	}
}

func TestGORMStorePermanentErrorGoesDirectlyToDeadLetter(t *testing.T) {
	store := newTestGORMStore(t)
	store.RetryPolicy = RetryPolicy{MaxAttempts: 5, BaseDelay: time.Hour, MaxDelay: 2 * time.Hour}
	ctx := context.Background()
	if err := store.Enqueue(ctx, PersistentTask{ID: "task-1", Kind: "test", Status: Queued}); err != nil {
		t.Fatal(err)
	}
	task, err := store.Claim(ctx, "worker-1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Complete(ctx, task.ID, task.LockedBy, Permanent(errors.New("invalid configuration"))); err != nil {
		t.Fatal(err)
	}
	stored := loadTask(t, store, task.ID)
	if stored.Status != DeadLetter || stored.Attempts != 1 || stored.NextAttemptAt != nil {
		t.Fatalf("dead-letter task = %#v", stored)
	}
}

func loadTask(t *testing.T, store *GORMStore, id string) PersistentTask {
	t.Helper()
	var task PersistentTask
	if err := store.DB.First(&task, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	return task
}

func expireNextAttempt(t *testing.T, store *GORMStore, id string) {
	t.Helper()
	if err := store.DB.Model(&PersistentTask{}).Where("id = ?", id).Update("next_attempt_at", time.Now().Add(-time.Minute).UTC()).Error; err != nil {
		t.Fatal(err)
	}
}

func newTestGORMStore(t *testing.T) *GORMStore {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tasks.db")
	dsn := "file:" + path + "?_busy_timeout=10000&_journal_mode=WAL&_txlock=immediate"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(8)
	store := NewGORMStore(db)
	if err := store.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return store
}
