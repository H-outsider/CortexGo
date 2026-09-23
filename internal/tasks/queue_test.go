package tasks

import (
	"context"
	"errors"
	"fmt"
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
func TestCronSupportsStandardSpecForms(t *testing.T) {
	q := NewQueue(4, 1)
	c := NewCron(q)
	tests := []struct {
		spec string
		base time.Time
		next time.Time
	}{
		{spec: "*/5 * * * *", base: time.Date(2026, 1, 1, 10, 1, 0, 0, time.UTC), next: time.Date(2026, 1, 1, 10, 5, 0, 0, time.UTC)},
		{spec: "1-5 * * * *", base: time.Date(2026, 1, 1, 10, 2, 0, 0, time.UTC), next: time.Date(2026, 1, 1, 10, 3, 0, 0, time.UTC)},
		{spec: "1,3,5 * * * *", base: time.Date(2026, 1, 1, 10, 3, 0, 0, time.UTC), next: time.Date(2026, 1, 1, 10, 5, 0, 0, time.UTC)},
	}
	for _, test := range tests {
		spec := test.spec
		if err := c.Add(spec, func() core.Task { return testTask{id: spec} }); err != nil {
			t.Fatalf("add %q: %v", spec, err)
		}
		if got := c.entries[len(c.entries)-1].schedule.Next(test.base); !got.Equal(test.next) {
			t.Fatalf("spec %q next=%s want=%s", spec, got, test.next)
		}
	}
	if err := c.Add("*", func() core.Task { return testTask{id: "invalid"} }); err == nil {
		t.Fatal("expected invalid cron spec error")
	}
	if err := c.Add("CRON_TZ=Asia/Shanghai 0 9 * * *", func() core.Task { return testTask{id: "tz"} }); err == nil {
		t.Fatal("expected timezone spec prefix to be rejected")
	}
}

func TestCronUsesConfiguredTimezone(t *testing.T) {
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	q := NewQueue(4, 1)
	c := NewCron(q, WithCronLocation(location))
	if err := c.Add("0 9 * * *", func() core.Task { return testTask{id: "nine"} }); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c.tick(ctx, time.Date(2026, 1, 1, 8, 59, 0, 0, location))
	c.tick(ctx, time.Date(2026, 1, 1, 8, 59, 59, 0, location))
	if _, ok := q.Get("nine"); ok {
		t.Fatal("task ran before 09:00 Asia/Shanghai")
	}
	c.tick(ctx, time.Date(2026, 1, 1, 9, 0, 0, 0, location))
	if record, ok := q.Get("nine"); !ok || record.Status != Queued {
		t.Fatalf("09:00 Asia/Shanghai task was not scheduled: %#v, ok=%v", record, ok)
	}
	q.Start(ctx)
	q.Wait()
	if err := q.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCronMisfirePolicies(t *testing.T) {
	tests := []struct {
		name   string
		policy MisfirePolicy
		want   int
	}{
		{name: "run once", policy: MisfireRunOnce, want: 1},
		{name: "skip", policy: MisfireSkip, want: 0},
		{name: "run all", policy: MisfireRunAll, want: 6},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			q := NewQueue(10, 1)
			c := NewCron(q, WithCronMisfirePolicy(test.policy))
			scheduled := 0
			if err := c.Add("* * * * *", func() core.Task {
				scheduled++
				return testTask{id: fmt.Sprintf("misfire-%d", scheduled)}
			}); err != nil {
				t.Fatal(err)
			}
			base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
			c.entries[0].next = base
			c.tick(context.Background(), base.Add(5*time.Minute))
			if scheduled != test.want {
				t.Fatalf("scheduled=%d want=%d", scheduled, test.want)
			}
			q.Start(context.Background())
			q.Wait()
			if err := q.Shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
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
			q.Wait()
			if err := q.Shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestQueueShutdownWaitsForRunningAndQueuedTasks(t *testing.T) {
	q := NewQueue(4, 1)
	q.Start(context.Background())
	first := &lifecycleTask{id: "first", entered: make(chan struct{}), release: make(chan struct{})}
	if err := q.Submit(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first.entered:
	case <-time.After(time.Second):
		t.Fatal("first task did not start")
	}
	if err := q.Submit(context.Background(), testTask{id: "second"}); err != nil {
		t.Fatal(err)
	}

	shutdownDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		shutdownDone <- q.Shutdown(ctx)
	}()
	select {
	case err := <-shutdownDone:
		t.Fatalf("shutdown returned before running task completed: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	close(first.release)
	if err := <-shutdownDone; err != nil {
		t.Fatal(err)
	}
	q.Wait()
	for _, id := range []string{"first", "second"} {
		record, ok := q.Get(id)
		if !ok || record.Status != Completed {
			t.Fatalf("task %q record = %#v, ok=%v", id, record, ok)
		}
	}
	if err := q.Submit(context.Background(), testTask{id: "after-shutdown"}); !errors.Is(err, ErrQueueClosed) {
		t.Fatalf("submit after shutdown error = %v", err)
	}
}

func TestQueueSubmitRollsBackWhenEnqueueIsCanceled(t *testing.T) {
	q := NewQueue(1, 1)
	if err := q.Submit(context.Background(), testTask{id: "first"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- q.Submit(ctx, testTask{id: "canceled"})
	}()
	deadline := time.Now().Add(time.Second)
	for {
		if _, ok := q.Get("canceled"); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("canceled submission did not set a provisional record")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("submit error = %v", err)
	}
	if _, ok := q.Get("canceled"); ok {
		t.Fatal("canceled submission left a queued record")
	}
	q.Start(context.Background())
	q.Wait()
	if err := q.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestQueueRecoversPanickingTask(t *testing.T) {
	q := NewQueue(1, 1)
	var logged error
	q.ErrorLogger = func(_ string, err error) { logged = err }
	q.Start(context.Background())
	if err := q.Submit(context.Background(), panicTask{id: "panic"}); err != nil {
		t.Fatal(err)
	}
	record := waitForTaskStatus(t, q, "panic", DeadLetter)
	if record.Error == nil || record.Attempts != 1 {
		t.Fatalf("panic record = %#v", record)
	}
	if logged == nil || !strings.Contains(logged.Error(), "panic: boom") {
		t.Fatalf("panic detail was not logged: %v", logged)
	}
	q.Wait()
	if err := q.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

type retryTestTask struct {
	id        string
	failures  int32
	permanent bool
	calls     int32
}

type lifecycleTask struct {
	id      string
	entered chan struct{}
	release chan struct{}
}

func (t *lifecycleTask) ID() string   { return t.id }
func (t *lifecycleTask) Kind() string { return "lifecycle-test" }
func (t *lifecycleTask) Execute(context.Context, *core.Run) error {
	close(t.entered)
	<-t.release
	return nil
}

type panicTask struct{ id string }

func (t panicTask) ID() string   { return t.id }
func (t panicTask) Kind() string { return "panic-test" }
func (t panicTask) Execute(context.Context, *core.Run) error {
	panic("boom")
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
