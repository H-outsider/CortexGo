package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/cortexgo/cortexgo/internal/provider"
)

func TestFileStorePersistsAndReloadsSessions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.json")
	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	messages := []provider.Message{{Role: "user", Content: "hello"}, {Role: "assistant", Content: "hi"}}
	if err := store.Append(context.Background(), "s1", messages...); err != nil {
		t.Fatal(err)
	}
	reloaded, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	history, err := reloaded.List(context.Background(), "s1")
	if err != nil || len(history) != 2 || history[1].Content != "hi" {
		t.Fatalf("history=%#v err=%v", history, err)
	}
	if err := reloaded.Delete(context.Background(), "s1"); err != nil {
		t.Fatal(err)
	}
	history, _ = reloaded.List(context.Background(), "s1")
	if len(history) != 0 {
		t.Fatalf("history after delete=%#v", history)
	}
}

func TestFileStoreRejectsStaleVersion(t *testing.T) {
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
	if err := first.Append(ctx, "s1", provider.Message{Role: "user", Content: "first"}); err != nil {
		t.Fatal(err)
	}
	firstSnapshot, err := first.Load(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	secondSnapshot, err := second.Load(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if firstSnapshot.Version != 1 || secondSnapshot.Version != 1 {
		t.Fatalf("initial versions: first=%d second=%d", firstSnapshot.Version, secondSnapshot.Version)
	}

	if version, err := first.AppendIfVersion(ctx, "s1", firstSnapshot.Version, provider.Message{Role: "assistant", Content: "accepted"}); err != nil || version != 2 {
		t.Fatalf("versioned append: version=%d err=%v", version, err)
	}
	_, err = second.AppendIfVersion(ctx, "s1", secondSnapshot.Version, provider.Message{Role: "assistant", Content: "stale"})
	var conflict *VersionConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected version conflict, got %v", err)
	}
	if conflict.Expected != 1 || conflict.Actual != 2 {
		t.Fatalf("conflict details = %#v", conflict)
	}

	reloaded, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := reloaded.Load(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Version != 2 || len(snapshot.Messages) != 2 || snapshot.Messages[1].Content != "accepted" {
		t.Fatalf("persisted snapshot = %#v", snapshot)
	}
}

func TestFileStoreConcurrentAppendsAcrossInstances(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.json")
	stores := make([]*FileStore, 2)
	for i := range stores {
		store, err := OpenFileStore(path)
		if err != nil {
			t.Fatal(err)
		}
		stores[i] = store
	}

	const writes = 40
	start := make(chan struct{})
	errs := make(chan error, writes)
	var wg sync.WaitGroup
	for i := 0; i < writes; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			<-start
			errs <- stores[n%len(stores)].Append(context.Background(), "shared", provider.Message{Role: "user", Content: string(rune('A' + n))})
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	snapshot, err := stores[0].Load(context.Background(), "shared")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Messages) != writes || snapshot.Version != writes {
		t.Fatalf("messages=%d version=%d", len(snapshot.Messages), snapshot.Version)
	}
	seen := make(map[string]bool, writes)
	for _, message := range snapshot.Messages {
		if seen[message.Content] {
			t.Fatalf("duplicate message %q in %#v", message.Content, snapshot.Messages)
		}
		seen[message.Content] = true
	}
}

func TestFileStoreRecoversAfterInterruptedAtomicWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "memory.json")
	committed := []byte(`{"sessions":{"s1":[{"role":"user","content":"committed"}]},"versions":{"s1":4}}`)
	if err := os.WriteFile(path, committed, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".memory-interrupted"), []byte(`{"sessions":`), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.Load(context.Background(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Version != 4 || len(snapshot.Messages) != 1 || snapshot.Messages[0].Content != "committed" {
		t.Fatalf("snapshot after interrupted write = %#v", snapshot)
	}
	if version, err := store.AppendIfVersion(context.Background(), "s1", snapshot.Version, provider.Message{Role: "assistant", Content: "recovered"}); err != nil || version != 5 {
		t.Fatalf("append after recovery: version=%d err=%v", version, err)
	}
}
