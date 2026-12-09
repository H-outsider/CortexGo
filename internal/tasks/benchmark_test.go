package tasks

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func BenchmarkQueueSubmitAndRun(b *testing.B) {
	q := NewQueue(1024, 4)
	q.Start(context.Background())
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if err := q.Submit(ctx, testTask{id: fmt.Sprintf("task-%d", n%4096)}); err != nil {
			b.Fatal(err)
		}
	}
	q.Wait()
	b.StopTimer()
	if err := q.Shutdown(context.Background()); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkQueueSubmitParallel(b *testing.B) {
	q := NewQueue(1024, 8)
	q.Start(context.Background())
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		ctx := context.Background()
		n := 0
		for pb.Next() {
			if err := q.Submit(ctx, testTask{id: fmt.Sprintf("task-%d", n%4096)}); err != nil {
				b.Fatal(err)
			}
			n++
		}
	})
	q.Wait()
	b.StopTimer()
	if err := q.Shutdown(context.Background()); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkQueueGet(b *testing.B) {
	q := NewQueue(1, 1)
	for n := 0; n < 1000; n++ {
		q.set(Record{ID: fmt.Sprintf("task-%d", n), Status: Completed})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if _, ok := q.Get("task-500"); !ok {
			b.Fatal("missing record")
		}
	}
}

// BenchmarkGORMEnqueueClaimComplete measures one full persistent task cycle
// against a backlog of 200 queued tasks on SQLite.
func BenchmarkGORMEnqueueClaimComplete(b *testing.B) {
	store := newTestGORMStore(b)
	ctx := context.Background()
	for n := 0; n < 200; n++ {
		if err := store.Enqueue(ctx, PersistentTask{ID: fmt.Sprintf("backlog-%d", n), Kind: "bench"}); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if err := store.Enqueue(ctx, PersistentTask{ID: fmt.Sprintf("task-%d", n), Kind: "bench"}); err != nil {
			b.Fatal(err)
		}
		task, err := store.Claim(ctx, "worker", time.Minute)
		if err != nil {
			b.Fatal(err)
		}
		if err := store.Complete(ctx, task.ID, "worker", nil); err != nil {
			b.Fatal(err)
		}
	}
}
