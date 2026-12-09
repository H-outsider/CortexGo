package memory

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/tenant"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func lifecycleMessages(count int) []provider.Message {
	messages := make([]provider.Message, count)
	for index := range messages {
		messages[index] = provider.Message{Role: "user", Content: fmt.Sprintf("message-%d", index)}
	}
	return messages
}

func verifyLifecycleStore(t *testing.T, store LifecycleStore, setNow func(time.Time), policy LifecyclePolicy) {
	t.Helper()
	ctx := tenant.WithID(context.Background(), "tenant-a")
	otherTenant := tenant.WithID(context.Background(), "tenant-b")
	started := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	setNow(started)
	if err := store.Append(ctx, "session", lifecycleMessages(5)...); err != nil {
		t.Fatal(err)
	}

	metadata, err := store.Metadata(ctx, "session")
	if err != nil {
		t.Fatal(err)
	}
	if metadata.TenantID != "tenant-a" || metadata.SessionID != "session" || metadata.MessageCount != policy.MaxMessages || metadata.CreatedAt != started || metadata.LastAccessedAt != started {
		t.Fatalf("metadata = %#v", metadata)
	}
	page, err := store.ListPage(ctx, "session", PageRequest{Offset: 1, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != policy.MaxMessages || len(page.Messages) != 1 || page.Messages[0].Content != "message-3" || page.NextOffset != 2 {
		t.Fatalf("page = %#v", page)
	}
	if other, err := store.ListPage(otherTenant, "session", PageRequest{}); err != nil || other.Total != 0 {
		t.Fatalf("tenant isolation page=%#v err=%v", other, err)
	}

	accessed := started.Add(15 * time.Minute)
	setNow(accessed)
	if _, err := store.List(ctx, "session"); err != nil {
		t.Fatal(err)
	}
	metadata, err = store.Metadata(ctx, "session")
	if err != nil || !metadata.LastAccessedAt.Equal(accessed) {
		t.Fatalf("last access metadata=%#v err=%v", metadata, err)
	}
	if err := store.Archive(ctx, "session"); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(ctx, "session", provider.Message{Role: "user", Content: "blocked"}); !errors.Is(err, ErrSessionArchived) {
		t.Fatalf("archived append error = %v", err)
	}

	setNow(accessed.Add(policy.TTL + time.Minute))
	if err := store.Append(ctx, "fresh", provider.Message{Role: "user", Content: "keep"}); err != nil {
		t.Fatal(err)
	}
	cleaner := LifecycleCleaner{Store: store, Now: func() time.Time { return accessed.Add(policy.TTL + time.Minute) }}
	deleted, err := cleaner.CleanupOnce(ctx)
	if err != nil || deleted != 1 {
		t.Fatalf("cleanup deleted=%d err=%v", deleted, err)
	}
	metadata, err = store.Metadata(ctx, "session")
	if err != nil || !metadata.CreatedAt.IsZero() {
		t.Fatalf("metadata after cleanup=%#v err=%v", metadata, err)
	}
	if fresh, err := store.Metadata(ctx, "fresh"); err != nil || fresh.MessageCount != 1 {
		t.Fatalf("fresh session was cleaned: %#v err=%v", fresh, err)
	}
}

func TestInMemorySessionLifecycle(t *testing.T) {
	policy := LifecyclePolicy{MaxMessages: 3, TTL: time.Hour}
	store := NewInMemory(policy)
	verifyLifecycleStore(t, store, func(now time.Time) { store.now = func() time.Time { return now } }, policy)
}

func TestDefaultSessionCapacityIsBounded(t *testing.T) {
	store := NewInMemory()
	if err := store.Append(context.Background(), "session", lifecycleMessages(DefaultMaxSessionMessages+1)...); err != nil {
		t.Fatal(err)
	}
	messages, err := store.List(context.Background(), "session")
	if err != nil || len(messages) != DefaultMaxSessionMessages {
		t.Fatalf("messages=%d err=%v", len(messages), err)
	}
}

func TestFileStoreSessionLifecyclePersistsMetadata(t *testing.T) {
	policy := LifecyclePolicy{MaxMessages: 3, TTL: time.Hour}
	path := filepath.Join(t.TempDir(), "memory.json")
	store, err := OpenFileStore(path, policy)
	if err != nil {
		t.Fatal(err)
	}
	verifyLifecycleStore(t, store, func(now time.Time) { store.now = func() time.Time { return now } }, policy)

	reloaded, err := OpenFileStore(path, policy)
	if err != nil {
		t.Fatal(err)
	}
	metadata, err := reloaded.Metadata(tenant.WithID(context.Background(), "tenant-a"), "session")
	if err != nil || !metadata.CreatedAt.IsZero() {
		t.Fatalf("cleaned session reappeared after reload: %#v err=%v", metadata, err)
	}
}

func TestGORMStoreSessionLifecycle(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+filepath.Join(t.TempDir(), "lifecycle.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	policy := LifecyclePolicy{MaxMessages: 3, TTL: time.Hour}
	store := NewGORMStore(db, policy)
	if err := store.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	verifyLifecycleStore(t, store, func(now time.Time) { store.now = func() time.Time { return now } }, policy)
}
