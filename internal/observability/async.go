package observability

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cortexgo/cortexgo/internal/core"
	"github.com/cortexgo/cortexgo/internal/telemetry"
)

// ErrAsyncSinkClosed is returned by Publish after Close has been called.
var ErrAsyncSinkClosed = errors.New("observability: async sink is closed")

// Defaults for AsyncSink.
const (
	DefaultAsyncQueueSize   = 1024
	DefaultAsyncSendTimeout = 10 * time.Second
)

// AsyncSinkConfig tunes an AsyncSink. Zero values select the defaults.
type AsyncSinkConfig struct {
	// QueueSize bounds how many events may wait for delivery. When the queue
	// is full new events are dropped (and counted) instead of blocking.
	QueueSize int
	// SendTimeout bounds each delivery to the wrapped sink.
	SendTimeout time.Duration
	// OnError, if set, receives delivery errors from the background worker.
	OnError func(error)
}

// AsyncSink moves delivery to a slow sink (such as Langfuse) off the request
// path. Publish and RecordModel only enqueue; a single background worker
// delivers in order. Events keep the caller's context values but not its
// cancellation, so an event is still sent after the request has finished.
type AsyncSink struct {
	sink    Sink
	cfg     AsyncSinkConfig
	queue   chan func(time.Duration) error
	done    chan struct{}
	mu      sync.RWMutex
	closed  bool
	once    sync.Once
	dropped atomic.Uint64
}

// NewAsyncSink starts the background worker. Call Close to flush and stop it.
func NewAsyncSink(sink Sink, cfg AsyncSinkConfig) *AsyncSink {
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = DefaultAsyncQueueSize
	}
	if cfg.SendTimeout <= 0 {
		cfg.SendTimeout = DefaultAsyncSendTimeout
	}
	a := &AsyncSink{sink: sink, cfg: cfg, queue: make(chan func(time.Duration) error, cfg.QueueSize), done: make(chan struct{})}
	go a.run()
	return a
}

func (a *AsyncSink) run() {
	defer close(a.done)
	for job := range a.queue {
		err := a.deliver(job)
		if err != nil && a.cfg.OnError != nil {
			a.cfg.OnError(err)
		}
	}
}

// deliver runs one job, turning a panicking sink into an error so the worker
// keeps running.
func (a *AsyncSink) deliver(job func(time.Duration) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.New("observability: async sink delivery panicked")
		}
	}()
	return job(a.cfg.SendTimeout)
}

// enqueue drops the event (and counts it) when the queue is full.
func (a *AsyncSink) enqueue(job func(time.Duration) error) error {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.closed {
		return ErrAsyncSinkClosed
	}
	select {
	case a.queue <- job:
	default:
		a.dropped.Add(1)
	}
	return nil
}

// Publish enqueues e without waiting for delivery. A full queue drops the
// event and returns nil so observability never fails the caller's request.
func (a *AsyncSink) Publish(ctx context.Context, e core.Event) error {
	values := context.WithoutCancel(ctx)
	return a.enqueue(func(timeout time.Duration) error {
		sendCtx, cancel := context.WithTimeout(values, timeout)
		defer cancel()
		return a.sink.Publish(sendCtx, e)
	})
}

// RecordModel enqueues e without waiting for delivery.
func (a *AsyncSink) RecordModel(ctx context.Context, e telemetry.ModelEvent) {
	values := context.WithoutCancel(ctx)
	_ = a.enqueue(func(timeout time.Duration) error {
		sendCtx, cancel := context.WithTimeout(values, timeout)
		defer cancel()
		a.sink.RecordModel(sendCtx, e)
		return nil
	})
}

// Dropped reports how many events were discarded because the queue was full.
func (a *AsyncSink) Dropped() uint64 { return a.dropped.Load() }

// Close stops accepting events and waits for queued events to be delivered,
// or until ctx ends. It is safe to call more than once.
func (a *AsyncSink) Close(ctx context.Context) error {
	a.once.Do(func() {
		a.mu.Lock()
		a.closed = true
		close(a.queue)
		a.mu.Unlock()
	})
	select {
	case <-a.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
