package tasks

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/core"
	"github.com/cortexgo/cortexgo/internal/tenant"
)

// When the Start context is canceled while a retry is waiting on its backoff
// timer, the retry is dead-lettered instead of keeping Shutdown waiting.
func TestQueueAbandonsPendingRetryWhenStartContextIsCanceled(t *testing.T) {
	q := NewQueue(1, 1)
	q.RetryPolicy = RetryPolicy{MaxAttempts: 5, BaseDelay: time.Hour}
	loggedCh := make(chan struct{}, 4)
	q.ErrorLogger = func(string, error) {
		loggedCh <- struct{}{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	q.Start(ctx)
	task := &retryTestTask{id: "retry", failures: 10}
	if err := q.Submit(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, q, "retry", Retrying)
	cancel()
	record := waitForTaskStatus(t, q, "retry", DeadLetter)
	if record.Attempts != 1 || record.Error == nil {
		t.Fatalf("abandoned retry record = %#v", record)
	}
	waitDone := make(chan struct{})
	go func() { q.Wait(); close(waitDone) }()
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Wait blocked on an abandoned retry")
	}
	<-loggedCh
	<-loggedCh
	if calls := atomic.LoadInt32(&task.calls); calls != 1 {
		t.Fatalf("abandoned task executed %d times", calls)
	}
	if err := q.Submit(context.Background(), testTask{id: "late"}); !errors.Is(err, ErrQueueClosed) {
		t.Fatalf("submit after context shutdown = %v", err)
	}
}

func TestQueueShutdownReturnsContextErrorWhileTasksRun(t *testing.T) {
	q := NewQueue(1, 1)
	q.Start(context.Background())
	blocked := &lifecycleTask{id: "blocked", entered: make(chan struct{}), release: make(chan struct{})}
	if err := q.Submit(context.Background(), blocked); err != nil {
		t.Fatal(err)
	}
	<-blocked.entered
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := q.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown error = %v", err)
	}
	if err := q.Submit(context.Background(), testTask{id: "after"}); !errors.Is(err, ErrQueueClosed) {
		t.Fatalf("queue accepted work after shutdown began: %v", err)
	}
	close(blocked.release)
	if err := q.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if record, _ := q.Get("blocked"); record.Status != Completed {
		t.Fatalf("running task was not drained: %#v", record)
	}
}

func TestQueueSubmitValidation(t *testing.T) {
	q := NewQueue(0, 0)
	if err := q.Submit(context.Background(), nil); err == nil {
		t.Fatal("nil task accepted")
	}
	if err := q.Submit(context.Background(), testTask{}); err == nil {
		t.Fatal("task without ID accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := q.Submit(ctx, testTask{id: "x"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled submit error = %v", err)
	}
	if _, ok := q.Get("x"); ok {
		t.Fatal("canceled submit left a record")
	}
}

func TestRecordKeyMatchesTenantScope(t *testing.T) {
	for _, tenantID := range []string{"", "tenant-a"} {
		want := tenant.ScopeID(tenant.WithID(context.Background(), tenantID), "id")
		if got := recordKey(tenantID, "id"); got != want {
			t.Fatalf("recordKey(%q) = %q, want %q", tenantID, got, want)
		}
	}
}

func TestRetryDelayDoesNotOverflow(t *testing.T) {
	policy := RetryPolicy{BaseDelay: time.Nanosecond, MaxDelay: time.Duration(math.MaxInt64)}
	previous := time.Duration(0)
	for attempt := 1; attempt <= 200; attempt++ {
		delay := policy.Delay(attempt)
		if delay <= 0 || delay < previous {
			t.Fatalf("attempt %d delay %v after %v", attempt, delay, previous)
		}
		previous = delay
	}
	if got := (RetryPolicy{BaseDelay: time.Hour, MaxDelay: time.Minute}).Delay(1); got != time.Hour {
		t.Fatalf("max delay below base should be raised to base, got %v", got)
	}
	if got := (RetryPolicy{}).Delay(0); got != defaultBaseDelay {
		t.Fatalf("default delay = %v", got)
	}
}

func TestCronRunStopsOnContextCancel(t *testing.T) {
	q := NewQueue(4, 1)
	cron := NewCron(q)
	if err := cron.Add("* * * * *", func() core.Task { return testTask{id: "tick"} }); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { cron.Run(ctx); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cron Run did not stop after cancel")
	}
	var nilCron *Cron
	nilCron.Run(context.Background())
	if err := nilCron.Add("* * * * *", nil); err == nil {
		t.Fatal("nil cron accepted entry")
	}
	if err := cron.Add("CRON_TZ=UTC * * * * *", func() core.Task { return nil }); err == nil {
		t.Fatal("timezone prefix accepted")
	}
	if err := cron.Add("not a spec", func() core.Task { return nil }); err == nil {
		t.Fatal("invalid spec accepted")
	}
}

func TestGORMStoreValidation(t *testing.T) {
	var nilStore *GORMStore
	if _, err := nilStore.Claim(context.Background(), "w", time.Second); err == nil {
		t.Fatal("nil store claim accepted")
	}
	if err := nilStore.Complete(context.Background(), "id", "w", nil); err == nil {
		t.Fatal("nil store complete accepted")
	}
	store := newTestGORMStore(t)
	if _, err := store.Claim(context.Background(), " ", time.Second); err == nil {
		t.Fatal("blank worker accepted")
	}
	if _, err := store.Claim(context.Background(), "w", 0); err == nil {
		t.Fatal("zero lease accepted")
	}
	if err := store.Complete(context.Background(), "", "w", nil); err == nil {
		t.Fatal("blank task ID accepted")
	}
	if err := store.Complete(context.Background(), "missing", "w", nil); !errors.Is(err, ErrTaskLeaseLost) {
		t.Fatalf("complete of unknown task = %v", err)
	}
}
