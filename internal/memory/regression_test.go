package memory

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/tenant"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func factStores(t *testing.T) map[string]FactStore {
	t.Helper()
	file, err := OpenFileFactStore(filepath.Join(t.TempDir(), "facts.json"))
	if err != nil {
		t.Fatal(err)
	}
	return map[string]FactStore{"memory": NewInMemoryFactStore(), "file": file}
}

// A request without a tenant (legacy single-tenant mode) must not observe or
// delete facts written under any tenant, including when the tenant ID happens
// to equal the user ID.
func TestFactStoresDoNotLeakTenantFactsToUnscopedContext(t *testing.T) {
	for name, store := range factStores(t) {
		t.Run(name, func(t *testing.T) {
			unscoped := context.Background()
			acme := tenant.WithID(context.Background(), "acme")
			sameName := tenant.WithID(context.Background(), "user")
			for _, ctx := range []context.Context{acme, sameName} {
				if err := store.Upsert(ctx, Fact{UserID: "user", Key: "secret", Value: tenant.ID(ctx)}); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := store.List(unscoped, "user"); err != nil || len(got) != 0 {
				t.Fatalf("unscoped list leaked tenant facts: %#v err=%v", got, err)
			}
			if forgetter, ok := store.(UserForgetStore); ok {
				if err := forgetter.ForgetUser(unscoped, "user"); err != nil {
					t.Fatal(err)
				}
			}
			for _, ctx := range []context.Context{acme, sameName} {
				if got, err := store.List(ctx, "user"); err != nil || len(got) != 1 || got[0].Value != tenant.ID(ctx) {
					t.Fatalf("tenant %q facts = %#v err=%v", tenant.ID(ctx), got, err)
				}
			}
		})
	}
}

func TestFactStoresRejectSeparatorInIdentifiers(t *testing.T) {
	for name, store := range factStores(t) {
		t.Run(name, func(t *testing.T) {
			for _, fact := range []Fact{{UserID: "a\x00b", Key: "k"}, {UserID: "u", Key: "k\x00x"}} {
				if err := store.Upsert(context.Background(), fact); err == nil {
					t.Fatalf("fact %#v with NUL separator was accepted", fact)
				}
			}
			acme := tenant.WithID(context.Background(), "acme")
			if err := store.Upsert(acme, Fact{UserID: "u", Key: "k", Value: "private"}); err != nil {
				t.Fatal(err)
			}
			if got, err := store.List(context.Background(), "acme\x00u"); err == nil || len(got) != 0 {
				t.Fatalf("crafted user ID listed tenant facts: %#v err=%v", got, err)
			}
			if err := store.Forget(context.Background(), "acme\x00u", "k"); err == nil {
				t.Fatal("crafted user ID forget was accepted")
			}
		})
	}
}

// Without validation, an unscoped caller could address "<tenant>\x00<session>"
// and read another tenant's conversation through the shared key space.
func TestSessionStoresRejectTenantSeparatorInSessionID(t *testing.T) {
	file, err := OpenFileStore(filepath.Join(t.TempDir(), "memory.json"))
	if err != nil {
		t.Fatal(err)
	}
	stores := map[string]VersionedStore{"memory": NewInMemory(), "file": file}
	for name, store := range stores {
		t.Run(name, func(t *testing.T) {
			acme := tenant.WithID(context.Background(), "acme")
			if err := store.Append(acme, "s", provider.Message{Role: "user", Content: "private"}); err != nil {
				t.Fatal(err)
			}
			got, err := store.List(context.Background(), "acme\x00s")
			if err == nil || len(got) != 0 {
				t.Fatalf("crafted session ID read tenant data: %#v err=%v", got, err)
			}
			if err := store.Append(context.Background(), "acme\x00s", provider.Message{Role: "user", Content: "inject"}); err == nil {
				t.Fatal("crafted session ID write was accepted")
			}
			if _, err := store.AppendIfVersion(context.Background(), "acme\x00s", 1); err == nil {
				t.Fatal("crafted session ID versioned write was accepted")
			}
		})
	}
}

func TestInMemoryMetadataDoesNotAliasInternalState(t *testing.T) {
	store := NewInMemory()
	ctx := context.Background()
	if err := store.Append(ctx, "s", provider.Message{Role: "user", Content: "hi"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Archive(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	metadata, err := store.Metadata(ctx, "s")
	if err != nil || metadata.ArchivedAt == nil {
		t.Fatalf("metadata=%#v err=%v", metadata, err)
	}
	original := *metadata.ArchivedAt
	*metadata.ArchivedAt = time.Time{}
	snapshot, err := store.Load(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	*snapshot.Metadata.ArchivedAt = time.Time{}
	again, _ := store.Metadata(ctx, "s")
	if again.ArchivedAt == nil || !again.ArchivedAt.Equal(original) {
		t.Fatalf("caller mutated internal ArchivedAt: %v want %v", again.ArchivedAt, original)
	}
}

func TestCompactToTokenBudgetDoesNotAliasInput(t *testing.T) {
	messages := []provider.Message{
		{Role: "user", Content: "a long message that must be summarized to fit the budget"},
		{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "call-1"}}},
	}
	result, err := CompactToTokenBudget(context.Background(), messages, 20, func(context.Context, []provider.Message) (string, error) {
		return "s", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	result[1].ToolCalls[0].ID = "mutated"
	if messages[1].ToolCalls[0].ID != "call-1" {
		t.Fatal("compacted result aliases the caller's tool calls")
	}
}

// Load refreshes last_accessed_at outside the write transaction. It must not
// overwrite message_count with the stale count it read when another writer
// commits in between.
func TestGORMStoreLoadDoesNotClobberConcurrentWrite(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "memory.db") + "?_busy_timeout=10000&_journal_mode=WAL"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	store := NewGORMStore(db)
	ctx := context.Background()
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(ctx, "s", provider.Message{Role: "user", Content: "one"}); err != nil {
		t.Fatal(err)
	}
	var armed, fired atomic.Bool
	var interleaveErr error
	if err := db.Callback().Query().After("gorm:query").Register("test:interleave", func(tx *gorm.DB) {
		if armed.Load() && fired.CompareAndSwap(false, true) {
			interleaveErr = store.Append(ctx, "s", provider.Message{Role: "user", Content: "two"})
		}
	}); err != nil {
		t.Fatal(err)
	}
	armed.Store(true)
	snapshot, err := store.Load(ctx, "s")
	if err != nil || interleaveErr != nil {
		t.Fatalf("load err=%v interleave err=%v", err, interleaveErr)
	}
	if !fired.Load() || len(snapshot.Messages) != 1 {
		t.Fatalf("interleaving did not happen as expected: fired=%v snapshot=%#v", fired.Load(), snapshot)
	}
	armed.Store(false)
	metadata, err := store.Metadata(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	if metadata.MessageCount != 2 || metadata.Version != 2 {
		t.Fatalf("stale load clobbered concurrent write metadata: %#v", metadata)
	}
}

func TestFileStoreRejectsCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.json")
	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(path, []byte("{not json"), ".memory-*"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.List(context.Background(), "s"); err == nil {
		t.Fatal("expected decode error for corrupt store")
	}
	if _, err := OpenFileStore(path); err == nil {
		t.Fatal("expected open error for corrupt store")
	}
}

func TestFileStoreHonorsCanceledContext(t *testing.T) {
	store, err := OpenFileStore(filepath.Join(t.TempDir(), "memory.json"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	checks := map[string]error{
		"append":  store.Append(ctx, "s"),
		"replace": store.Replace(ctx, "s"),
		"delete":  store.Delete(ctx, "s"),
		"archive": store.Archive(ctx, "s"),
	}
	_, checks["list"] = store.List(ctx, "s")
	_, checks["metadata"] = store.Metadata(ctx, "s")
	_, checks["cleanup"] = store.CleanupExpired(ctx, time.Now())
	_, checks["page"] = store.ListPage(ctx, "s", PageRequest{})
	for name, err := range checks {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s error = %v, want context.Canceled", name, err)
		}
	}
}

// A second process holding the advisory lock must not block a caller whose
// context expires; the caller should give up with the context error.
func TestFileStoreLockWaitRespectsContextDeadline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.json")
	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	other, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	held := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- other.withDiskLock(context.Background(), func() (bool, error) {
			close(held)
			<-release
			return false, nil
		})
	}()
	<-held
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err = store.Append(ctx, "s", provider.Message{Role: "user", Content: "blocked"})
	close(release)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("append under held lock error = %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := store.Append(context.Background(), "s", provider.Message{Role: "user", Content: "ok"}); err != nil {
		t.Fatal(err)
	}
}
