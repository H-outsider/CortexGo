package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/cortexgo/cortexgo/internal/provider"
)

// A failed commit must not leave the uncommitted change visible through the
// cached in-process table.
func TestFileStoreFailedPersistDoesNotLeakUncommittedState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	path := filepath.Join(dir, "memory.json")
	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := store.Append(ctx, "s", provider.Message{Role: "user", Content: "committed"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := store.Append(ctx, "s", provider.Message{Role: "user", Content: "lost"}); err == nil {
		t.Skip("directory permissions are not enforced for this user")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.Load(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Messages) != 1 || snapshot.Version != 1 {
		t.Fatalf("uncommitted write is visible: %#v", snapshot)
	}
}

// Writes from another instance must be observed even though each instance
// caches the decoded document between operations.
func TestFileStoreObservesExternalRewrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.json")
	first, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for n := 0; n < 20; n++ {
		writer, reader := first, second
		if n%2 == 1 {
			writer, reader = second, first
		}
		version, err := writer.AppendIfVersion(ctx, "s", uint64(n), provider.Message{Role: "user", Content: "x"})
		if err != nil || version != uint64(n+1) {
			t.Fatalf("append %d version=%d err=%v", n, version, err)
		}
		snapshot, err := reader.Load(ctx, "s")
		if err != nil || snapshot.Version != uint64(n+1) || len(snapshot.Messages) != n+1 {
			t.Fatalf("reader missed write %d: version=%d messages=%d err=%v", n, snapshot.Version, len(snapshot.Messages), err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if snapshot, err := first.Load(ctx, "s"); err != nil || snapshot.Version != 0 || len(snapshot.Messages) != 0 {
		t.Fatalf("store ignored removed document: %#v err=%v", snapshot, err)
	}
}

func TestFileStoreDeleteKeepsVersionTombstone(t *testing.T) {
	store, err := OpenFileStore(filepath.Join(t.TempDir(), "memory.json"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := store.Append(ctx, "s", provider.Message{Role: "user", Content: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendIfVersion(ctx, "s", 1, provider.Message{Role: "user", Content: "stale"}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale writer recreated deleted session: %v", err)
	}
	snapshot, err := store.Load(ctx, "s")
	if err != nil || len(snapshot.Messages) != 0 || snapshot.Version != 2 {
		t.Fatalf("snapshot after delete = %#v err=%v", snapshot, err)
	}
}

func TestCloneMessagesIsolatesToolCalls(t *testing.T) {
	original := []provider.Message{
		{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "a"}, {ID: "b"}}},
		{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "c"}}},
		{Role: "user", ToolCalls: []provider.ToolCall{}},
	}
	clone := cloneMessages(original)
	clone[0].ToolCalls = append(clone[0].ToolCalls, provider.ToolCall{ID: "appended"})
	clone[0].ToolCalls[0].ID = "mutated"
	if original[0].ToolCalls[0].ID != "a" || clone[1].ToolCalls[0].ID != "c" {
		t.Fatalf("clone shares tool calls: original=%#v clone=%#v", original, clone)
	}
	if clone[2].ToolCalls != nil {
		t.Fatalf("empty tool calls should clone to nil: %#v", clone[2].ToolCalls)
	}
	if cloneMessages(nil) != nil {
		t.Fatal("nil input should clone to nil")
	}
}

func TestInMemoryAppendAtCapacityKeepsNewestMessages(t *testing.T) {
	store := NewInMemory(LifecyclePolicy{MaxMessages: 3})
	ctx := context.Background()
	for n := 0; n < 10; n++ {
		if err := store.Append(ctx, "s", lifecycleMessages(10)[n]); err != nil {
			t.Fatal(err)
		}
		got, _ := store.List(ctx, "s")
		got[0].Content = "caller mutation"
	}
	got, err := store.List(ctx, "s")
	if err != nil || len(got) != 3 || got[0].Content != "message-7" || got[2].Content != "message-9" {
		t.Fatalf("messages=%#v err=%v", got, err)
	}
}
