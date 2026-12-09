package memory

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/tenant"
)

func benchMessage(n int) provider.Message {
	return provider.Message{
		Role: "assistant", Content: fmt.Sprintf("message %d with a realistic amount of conversational text", n),
		ToolCalls: []provider.ToolCall{{ID: fmt.Sprintf("call-%d", n)}},
	}
}

func seedSession(b *testing.B, store Store, ctx context.Context, sessionID string, count int) {
	b.Helper()
	for n := 0; n < count; n++ {
		if err := store.Append(ctx, sessionID, benchMessage(n)); err != nil {
			b.Fatal(err)
		}
	}
}

// Appending to a session at the default retention cap is the steady state of
// a long-running conversation.
func BenchmarkInMemoryAppendFullSession(b *testing.B) {
	store := NewInMemory()
	ctx := tenant.WithID(context.Background(), "tenant")
	seedSession(b, store, ctx, "s", DefaultMaxSessionMessages)
	message := benchMessage(0)
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if err := store.Append(ctx, "s", message); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkInMemoryAppendParallel(b *testing.B) {
	store := NewInMemory()
	message := benchMessage(0)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		ctx := tenant.WithID(context.Background(), "tenant")
		n := 0
		for pb.Next() {
			if err := store.Append(ctx, fmt.Sprintf("s-%d", n%64), message); err != nil {
				b.Fatal(err)
			}
			n++
		}
	})
}

func BenchmarkInMemoryList100(b *testing.B) {
	store := NewInMemory()
	ctx := context.Background()
	seedSession(b, store, ctx, "s", 100)
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if _, err := store.List(ctx, "s"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkInMemoryAppendIfVersion(b *testing.B) {
	store := NewInMemory(LifecyclePolicy{MaxMessages: 100})
	ctx := context.Background()
	message := benchMessage(0)
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		snapshot, err := store.Load(ctx, "s")
		if err != nil {
			b.Fatal(err)
		}
		if _, err := store.AppendIfVersion(ctx, "s", snapshot.Version, message); err != nil {
			b.Fatal(err)
		}
	}
}

// fileStoreFixture holds 20 sessions of 50 messages, a typical small
// deployment. Every operation rereads and, for writes, rewrites the document.
func fileStoreFixture(b *testing.B) (*FileStore, context.Context) {
	b.Helper()
	store, err := OpenFileStore(filepath.Join(b.TempDir(), "memory.json"))
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	for s := 0; s < 20; s++ {
		messages := make([]provider.Message, 50)
		for n := range messages {
			messages[n] = benchMessage(n)
		}
		if err := store.Replace(ctx, fmt.Sprintf("s-%d", s), messages...); err != nil {
			b.Fatal(err)
		}
	}
	return store, ctx
}

func BenchmarkFileStoreAppend(b *testing.B) {
	store, ctx := fileStoreFixture(b)
	message := benchMessage(0)
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if err := store.Append(ctx, "s-0", message); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFileStoreList(b *testing.B) {
	store, ctx := fileStoreFixture(b)
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if _, err := store.List(ctx, "s-0"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFileStoreMetadata(b *testing.B) {
	store, ctx := fileStoreFixture(b)
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if _, err := store.Metadata(ctx, "s-0"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkInMemoryFactList(b *testing.B) {
	store := NewInMemoryFactStore()
	for u := 0; u < 200; u++ {
		ctx := tenant.WithID(context.Background(), fmt.Sprintf("tenant-%d", u%4))
		for k := 0; k < 10; k++ {
			if err := store.Upsert(ctx, Fact{UserID: fmt.Sprintf("user-%d", u), Key: fmt.Sprintf("k-%d", k), Value: "v"}); err != nil {
				b.Fatal(err)
			}
		}
	}
	ctx := tenant.WithID(context.Background(), "tenant-1")
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		facts, err := store.List(ctx, "user-1")
		if err != nil || len(facts) != 10 {
			b.Fatalf("facts=%d err=%v", len(facts), err)
		}
	}
}
