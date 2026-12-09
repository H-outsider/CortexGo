package tasks

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/core"
	"github.com/cortexgo/cortexgo/internal/tenant"
	"gorm.io/gorm"
)

// Cron factories commonly reuse a task ID. When two runs with the same ID
// overlap, the older run finishing must not overwrite the newer run's record.
func TestQueueStaleRunDoesNotOverwriteNewerRecord(t *testing.T) {
	q := NewQueue(4, 2)
	q.Start(context.Background())

	first := &lifecycleTask{id: "same", entered: make(chan struct{}), release: make(chan struct{})}
	second := &lifecycleTask{id: "same", entered: make(chan struct{}), release: make(chan struct{})}
	var releaseSecond sync.Once
	defer func() {
		releaseSecond.Do(func() { close(second.release) })
		_ = q.Shutdown(context.Background())
	}()
	if err := q.Submit(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	<-first.entered
	if err := q.Submit(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	<-second.entered
	close(first.release)
	// Wait until the first run has fully finished (pending drops to one).
	deadline := time.Now().Add(2 * time.Second)
	for {
		q.mu.RLock()
		pending := q.pending
		q.mu.RUnlock()
		if pending == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first run did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	if record, _ := q.Get("same"); record.Status != Running {
		t.Fatalf("record while newer run is active = %#v", record)
	}
	releaseSecond.Do(func() { close(second.release) })
	waitForTaskStatus(t, q, "same", Completed)
}

// A task whose worker keeps dying (lease expires without Complete) must not be
// reclaimed forever; once MaxAttempts executions have started it is
// dead-lettered.
func TestGORMStoreDeadLettersTaskWhoseLeaseKeepsExpiring(t *testing.T) {
	store := newTestGORMStore(t)
	store.RetryPolicy = RetryPolicy{MaxAttempts: 2, BaseDelay: time.Millisecond}
	var logged string
	store.ErrorLogger = func(id string, _ error) { logged = id }
	ctx := context.Background()
	if err := store.Enqueue(ctx, PersistentTask{ID: "poison", Kind: "test"}); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		task, err := store.Claim(ctx, "worker", time.Minute)
		if err != nil || task.Attempts != attempt {
			t.Fatalf("attempt %d: task=%#v err=%v", attempt, task, err)
		}
		expireLease(t, store, task.ID)
	}
	if task, err := store.Claim(ctx, "worker", time.Minute); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("poison task reclaimed beyond MaxAttempts: %#v err=%v", task, err)
	}
	stored := loadTask(t, store, "poison")
	if stored.Status != DeadLetter || stored.LockedBy != "" || stored.LockedUntil != nil || stored.Attempts != 2 || stored.LastError == "" {
		t.Fatalf("poison task = %#v", stored)
	}
	if logged != "poison" {
		t.Fatalf("dead-lettered lease expiry was not logged: %q", logged)
	}
}

// SQLite compares timestamps as text, so a NextAttemptAt in a non-UTC zone
// that is already in the past compared as "in the future".
func TestGORMStoreEnqueueNormalizesScheduleToUTC(t *testing.T) {
	store := newTestGORMStore(t)
	ctx := context.Background()
	east := time.FixedZone("UTC+8", 8*60*60)
	past := time.Now().Add(-time.Minute).In(east)
	if err := store.Enqueue(ctx, PersistentTask{ID: "due", Kind: "test", NextAttemptAt: &past}); err != nil {
		t.Fatal(err)
	}
	task, err := store.Claim(ctx, "worker", time.Minute)
	if err != nil || task.ID != "due" {
		t.Fatalf("past-due task in another zone was not claimable: %#v err=%v", task, err)
	}
}

func TestGORMStoreEnqueueRejectsCrossTenantTask(t *testing.T) {
	store := newTestGORMStore(t)
	ctx := tenant.WithID(context.Background(), "tenant-a")
	err := store.Enqueue(ctx, PersistentTask{ID: "x", Kind: "test", TenantID: "tenant-b"})
	if err == nil {
		t.Fatal("tenant-a context enqueued a task for tenant-b")
	}
	if err := store.Enqueue(ctx, PersistentTask{ID: "y", Kind: "test"}); err != nil {
		t.Fatal(err)
	}
	if task, err := store.Get(ctx, "y"); err != nil || task.TenantID != "tenant-a" {
		t.Fatalf("task=%#v err=%v", task, err)
	}
	if _, err := store.Get(tenant.WithID(context.Background(), "tenant-b"), "y"); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("tenant-b read tenant-a task: %v", err)
	}
}

// Start watches its context to trigger Shutdown; that watcher must exit once
// the queue has been shut down explicitly instead of living as long as ctx.
func TestQueueShutdownReleasesContextWatcher(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	before := runtime.NumGoroutine()
	for n := 0; n < 20; n++ {
		q := NewQueue(1, 1)
		q.Start(ctx)
		if err := q.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before+2 {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			n := runtime.Stack(buf, true)
			t.Fatalf("goroutines leaked: before=%d after=%d\n%s", before, runtime.NumGoroutine(), buf[:n])
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestGORMClaimableQueryParenthesizesOrClauses(t *testing.T) {
	store := newTestGORMStore(t)
	stmt := claimableQuery(store.DB.Session(&gorm.Session{DryRun: true}).Model(&PersistentTask{}), time.Now()).
		Where("id = ?", "x").Find(&[]PersistentTask{}).Statement
	sql := stmt.SQL.String()
	if !strings.Contains(sql, "WHERE ((status") || !strings.Contains(sql, ") AND id = ?") {
		t.Fatalf("OR conditions are not grouped before AND: %s", sql)
	}
}

func expireLease(t *testing.T, store *GORMStore, id string) {
	t.Helper()
	if err := store.DB.Model(&PersistentTask{}).Where("id = ?", id).Update("locked_until", time.Now().Add(-time.Second).UTC()).Error; err != nil {
		t.Fatal(err)
	}
}

var _ core.Task = (*lifecycleTask)(nil)
