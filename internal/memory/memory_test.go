package memory

import (
	"context"
	"errors"
	"testing"

	"github.com/cortexgo/cortexgo/internal/provider"
)

func TestInMemoryVersionedWritesDetectConflicts(t *testing.T) {
	store := NewInMemory()
	ctx := context.Background()

	version, err := store.AppendIfVersion(ctx, "s1", 0, provider.Message{Role: "user", Content: "first"})
	if err != nil || version != 1 {
		t.Fatalf("append version=%d err=%v", version, err)
	}
	_, err = store.AppendIfVersion(ctx, "s1", 0, provider.Message{Role: "assistant", Content: "stale"})
	var conflict *VersionConflictError
	if !errors.As(err, &conflict) || conflict.Expected != 0 || conflict.Actual != 1 {
		t.Fatalf("append conflict = %#v, err=%v", conflict, err)
	}

	version, err = store.ReplaceIfVersion(ctx, "s1", 1, provider.Message{Role: "user", Content: "replacement"})
	if err != nil || version != 2 {
		t.Fatalf("replace version=%d err=%v", version, err)
	}
	_, err = store.ReplaceIfVersion(ctx, "s1", 1, provider.Message{Role: "user", Content: "stale"})
	if !errors.As(err, &conflict) || conflict.Expected != 1 || conflict.Actual != 2 {
		t.Fatalf("replace conflict = %#v, err=%v", conflict, err)
	}

	snapshot, err := store.Load(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Version != 2 || len(snapshot.Messages) != 1 || snapshot.Messages[0].Content != "replacement" {
		t.Fatalf("snapshot = %#v", snapshot)
	}
}

func TestGORMStoreValidationAndMessageDecoding(t *testing.T) {
	store := NewGORMStore(nil)
	if err := store.Migrate(context.Background()); err == nil {
		t.Fatal("expected missing database error")
	}
	if _, err := store.AppendIfVersion(context.Background(), "s1", 0); err == nil {
		t.Fatal("expected missing database error")
	}
	if err := store.validateSession(" "); err == nil {
		t.Fatal("expected empty session error")
	}

	messages, err := decodeStoredMessages([]byte(`[{"role":"user","content":"hello"}]`))
	if err != nil || len(messages) != 1 || messages[0].Content != "hello" {
		t.Fatalf("decoded messages=%#v err=%v", messages, err)
	}
	if _, err := decodeStoredMessages([]byte(`{"role":`)); err == nil {
		t.Fatal("expected malformed message error")
	}
}
