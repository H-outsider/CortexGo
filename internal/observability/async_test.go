package observability

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/core"
	"github.com/cortexgo/cortexgo/internal/telemetry"
)

type blockingSink struct {
	release   chan struct{}
	mu        sync.Mutex
	published []string
	models    int
	panicOn   string
}

func (s *blockingSink) Publish(ctx context.Context, e core.Event) error {
	<-s.release
	if e.ID == s.panicOn {
		panic("boom")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.published = append(s.published, e.ID)
	return nil
}

func (s *blockingSink) RecordModel(context.Context, telemetry.ModelEvent) {
	<-s.release
	s.mu.Lock()
	defer s.mu.Unlock()
	s.models++
}

func TestAsyncSinkPublishDoesNotWaitForSlowSink(t *testing.T) {
	sink := &blockingSink{release: make(chan struct{})}
	async := NewAsyncSink(sink, AsyncSinkConfig{QueueSize: 4})
	start := time.Now()
	for _, id := range []string{"a", "b", "c"} {
		if err := async.Publish(context.Background(), core.Event{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	async.RecordModel(context.Background(), telemetry.ModelEvent{})
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("publish blocked for %v", elapsed)
	}
	close(sink.release)
	if err := async.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.published) != 3 || sink.published[0] != "a" || sink.published[2] != "c" || sink.models != 1 {
		t.Fatalf("published=%v models=%d", sink.published, sink.models)
	}
}

func TestAsyncSinkDropsWhenQueueIsFull(t *testing.T) {
	sink := &blockingSink{release: make(chan struct{})}
	async := NewAsyncSink(sink, AsyncSinkConfig{QueueSize: 1})
	// One event is taken by the worker (blocked in the sink), one fills the
	// queue, and the rest must be dropped rather than block.
	for n := 0; n < 10; n++ {
		if err := async.Publish(context.Background(), core.Event{ID: "e"}); err != nil {
			t.Fatal(err)
		}
	}
	if async.Dropped() < 8 {
		t.Fatalf("dropped=%d, want at least 8", async.Dropped())
	}
	close(sink.release)
	_ = async.Close(context.Background())
}

func TestAsyncSinkSurvivesPanicAndReportsErrors(t *testing.T) {
	sink := &blockingSink{release: make(chan struct{}), panicOn: "bad"}
	close(sink.release)
	var errs atomic.Int32
	async := NewAsyncSink(sink, AsyncSinkConfig{OnError: func(error) { errs.Add(1) }})
	_ = async.Publish(context.Background(), core.Event{ID: "bad"})
	_ = async.Publish(context.Background(), core.Event{ID: "good"})
	if err := async.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if errs.Load() != 1 || len(sink.published) != 1 || sink.published[0] != "good" {
		t.Fatalf("errors=%d published=%v", errs.Load(), sink.published)
	}
}

func TestAsyncSinkCloseRespectsDeadlineAndRejectsLateEvents(t *testing.T) {
	sink := &blockingSink{release: make(chan struct{})}
	async := NewAsyncSink(sink, AsyncSinkConfig{})
	_ = async.Publish(context.Background(), core.Event{ID: "stuck"})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := async.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("close err=%v", err)
	}
	if err := async.Publish(context.Background(), core.Event{ID: "late"}); !errors.Is(err, ErrAsyncSinkClosed) {
		t.Fatalf("publish after close err=%v", err)
	}
	close(sink.release)
	if err := async.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestAsyncSinkSendsAfterRequestContextIsCanceled(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	async := NewAsyncSink(&Langfuse{BaseURL: server.URL, PublicKey: "pk", SecretKey: "sk"}, AsyncSinkConfig{})
	ctx, cancel := context.WithCancel(context.Background())
	_ = async.Publish(ctx, core.Event{ID: "e", Type: "run.started"})
	cancel() // the request finished before the event was delivered
	if err := async.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Fatalf("langfuse hits=%d", hits.Load())
	}
}
