package tasks

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/core"
	"github.com/cortexgo/cortexgo/internal/tenant"
)

type testTask struct {
	id  string
	err error
}

func (t testTask) ID() string                               { return t.id }
func (t testTask) Kind() string                             { return "test" }
func (t testTask) Execute(context.Context, *core.Run) error { return t.err }
func TestQueueRunsTasks(t *testing.T) {
	q := NewQueue(2, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q.Start(ctx)
	if err := q.Submit(ctx, testTask{id: "a"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		r, ok := q.Get("a")
		if ok && r.Status == Completed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timeout")
		}
		time.Sleep(time.Millisecond)
	}
	if err := q.Submit(ctx, testTask{id: "b", err: errors.New("boom")}); err != nil {
		t.Fatal(err)
	}
}
func TestCronSpec(t *testing.T) {
	if !validSpec("* * * * *") || validSpec("*") {
		t.Fatal("invalid spec handling")
	}
	if !match("* * * * *", time.Now()) {
		t.Fatal("wildcard mismatch")
	}
}

func TestQueuePropagatesTenantContext(t *testing.T) {
	q := NewQueue(1, 1)
	ctx, cancel := context.WithCancel(tenant.WithID(context.Background(), "tenant-a"))
	defer cancel()
	q.Start(ctx)
	task := contextTask{id: "tenant-task", done: make(chan struct{})}
	if err := q.Submit(ctx, task); err != nil {
		t.Fatal(err)
	}
	select {
	case <-task.done:
	case <-time.After(time.Second):
		t.Fatal("task did not execute")
	}
	record, ok := q.GetContext(ctx, task.id)
	if !ok || record.TenantID != "tenant-a" {
		t.Fatalf("record = %#v, ok=%v", record, ok)
	}
}

func TestQueueSanitizesStoredTaskError(t *testing.T) {
	secret := "postgres://user:pass@db/app /private/path"
	q := NewQueue(1, 1)
	var logged error
	q.ErrorLogger = func(_ string, err error) { logged = err }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q.Start(ctx)
	if err := q.Submit(ctx, testTask{id: "sensitive", err: errors.New(secret)}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		record, ok := q.Get("sensitive")
		if ok && record.Status == DeadLetter {
			if record.Error == nil || strings.Contains(record.Error.Error(), secret) {
				t.Fatalf("stored task error leaked detail: %v", record.Error)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timeout")
		}
		time.Sleep(time.Millisecond)
	}
	if logged == nil || !strings.Contains(logged.Error(), secret) {
		t.Fatalf("detailed task error was not logged: %v", logged)
	}
}

func TestQueueRetriesTemporaryErrorsAndStopsAtDeadLetter(t *testing.T) {
	tests := []struct {
		name       string
		failures   int32
		permanent  bool
		wantStatus Status
		wantCalls  int32
	}{
		{name: "eventual success", failures: 2, wantStatus: Completed, wantCalls: 3},
		{name: "permanent failure", failures: 1, permanent: true, wantStatus: DeadLetter, wantCalls: 1},
		{name: "retry exhaustion", failures: 10, wantStatus: DeadLetter, wantCalls: 3},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			q := NewQueue(4, 1)
			q.RetryPolicy = RetryPolicy{MaxAttempts: 3, BaseDelay: 2 * time.Millisecond, MaxDelay: 5 * time.Millisecond}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			q.Start(ctx)
			task := &retryTestTask{id: test.name, failures: test.failures, permanent: test.permanent}
			if err := q.Submit(ctx, task); err != nil {
				t.Fatal(err)
			}
			record := waitForTaskStatus(t, q, task.id, test.wantStatus)
			if record.Attempts != int(test.wantCalls) || atomic.LoadInt32(&task.calls) != test.wantCalls {
				t.Fatalf("attempts=%d calls=%d want=%d", record.Attempts, task.calls, test.wantCalls)
			}
			if test.wantStatus == DeadLetter && record.Error == nil {
				t.Fatal("dead-letter task has no error")
			}
			if test.wantStatus == Completed && record.Error != nil {
				t.Fatalf("completed task error = %v", record.Error)
			}
		})
	}
}

type retryTestTask struct {
	id        string
	failures  int32
	permanent bool
	calls     int32
}

func (t *retryTestTask) ID() string   { return t.id }
func (t *retryTestTask) Kind() string { return "retry-test" }
func (t *retryTestTask) Execute(context.Context, *core.Run) error {
	call := atomic.AddInt32(&t.calls, 1)
	if call <= t.failures {
		err := errors.New("temporary backend failure")
		if t.permanent {
			return Permanent(err)
		}
		return Retryable(err)
	}
	return nil
}

func waitForTaskStatus(t *testing.T, q *Queue, id string, status Status) Record {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		record, ok := q.Get(id)
		if ok && record.Status == status {
			return record
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for task %q status %q; record=%#v", id, status, record)
		}
		time.Sleep(time.Millisecond)
	}
}

type contextTask struct {
	id   string
	done chan struct{}
}

func (t contextTask) ID() string   { return t.id }
func (t contextTask) Kind() string { return "context" }
func (t contextTask) Execute(ctx context.Context, run *core.Run) error {
	if tenant.ID(ctx) != "tenant-a" || run.TenantID != "tenant-a" {
		return errors.New("tenant context was not propagated")
	}
	close(t.done)
	return nil
}
