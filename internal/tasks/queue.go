package tasks

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/cortexgo/cortexgo/internal/apperror"
	"github.com/cortexgo/cortexgo/internal/core"
	"github.com/cortexgo/cortexgo/internal/tenant"
)

type Status string

const (
	Queued     Status = "queued"
	Running    Status = "running"
	Retrying   Status = "retrying"
	Completed  Status = "completed"
	Failed     Status = "failed"
	DeadLetter Status = "dead_letter"
)

type Record struct {
	ID                    string
	TenantID              string
	Status                Status
	Error                 error // client-safe; detailed causes are sent to ErrorLogger
	Attempts              int
	NextAttemptAt         *time.Time
	StartedAt, FinishedAt time.Time
}

type Queue struct {
	jobs        chan queuedJob
	workers     int
	mu          sync.RWMutex
	records     map[string]Record
	ErrorLogger func(taskID string, err error)
	RetryPolicy RetryPolicy
}

type queuedJob struct {
	task     core.Task
	tenantID string
	attempts int
}

func NewQueue(buffer, workers int) *Queue {
	if buffer < 1 {
		buffer = 1
	}
	if workers < 1 {
		workers = 1
	}
	return &Queue{jobs: make(chan queuedJob, buffer), workers: workers, records: make(map[string]Record), RetryPolicy: DefaultRetryPolicy()}
}
func (q *Queue) Start(ctx context.Context) {
	for n := 0; n < q.workers; n++ {
		go q.worker(ctx)
	}
}
func (q *Queue) Submit(ctx context.Context, task core.Task) error {
	if task == nil || task.ID() == "" {
		return fmt.Errorf("tasks: task and ID are required")
	}
	q.set(Record{ID: task.ID(), TenantID: tenant.ID(ctx), Status: Queued})
	select {
	case q.jobs <- queuedJob{task: task, tenantID: tenant.ID(ctx)}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (q *Queue) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-q.jobs:
			q.run(ctx, job)
		}
	}
}
func (q *Queue) run(ctx context.Context, job queuedJob) {
	task := job.task
	now := time.Now().UTC()
	tenantID := job.tenantID
	attempts := job.attempts + 1
	q.set(Record{ID: task.ID(), TenantID: tenantID, Status: Running, Attempts: attempts, StartedAt: now})
	run := &core.Run{ID: "run-" + task.ID(), TaskID: task.ID(), TenantID: tenantID, Status: string(Running), StartedAt: now}
	err := task.Execute(tenant.WithID(ctx, tenantID), run)
	rec := Record{ID: task.ID(), TenantID: tenantID, Status: Completed, Attempts: attempts, StartedAt: now, FinishedAt: time.Now().UTC()}
	if err != nil {
		rec.Status = DeadLetter
		rec.Error = apperror.From(err)
		if q.ErrorLogger != nil {
			q.ErrorLogger(task.ID(), err)
		}
		policy := q.RetryPolicy.normalized()
		if policy.retryable(err) && attempts < policy.MaxAttempts {
			delay := policy.Delay(attempts)
			nextAttemptAt := time.Now().UTC().Add(delay)
			rec.Status = Retrying
			rec.NextAttemptAt = &nextAttemptAt
			q.set(rec)
			q.scheduleRetry(ctx, queuedJob{task: task, tenantID: tenantID, attempts: attempts}, delay)
			return
		}
	}
	q.set(rec)
}

func (q *Queue) scheduleRetry(ctx context.Context, job queuedJob, delay time.Duration) {
	if delay <= 0 {
		select {
		case q.jobs <- job:
		case <-ctx.Done():
		}
		return
	}
	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
			select {
			case q.jobs <- job:
			case <-ctx.Done():
			}
		case <-ctx.Done():
		}
	}()
}
func (q *Queue) set(r Record) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.records[tenant.ScopeID(tenant.WithID(context.Background(), r.TenantID), r.ID)] = r
}
func (q *Queue) Get(id string) (Record, bool) {
	return q.GetContext(context.Background(), id)
}

// GetContext returns a task record scoped to the tenant in ctx.
func (q *Queue) GetContext(ctx context.Context, id string) (Record, bool) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	r, ok := q.records[tenant.ScopeID(ctx, id)]
	return r, ok
}

type Cron struct {
	queue *Queue
	tasks []cronEntry
	mu    sync.Mutex
}
type cronEntry struct {
	spec string
	task func() core.Task
	last time.Time
}

func NewCron(queue *Queue) *Cron { return &Cron{queue: queue} }
func (c *Cron) Add(spec string, task func() core.Task) error {
	if c.queue == nil || task == nil {
		return fmt.Errorf("tasks: cron dependencies are required")
	}
	if !validSpec(spec) {
		return fmt.Errorf("tasks: cron spec must have five fields")
	}
	c.mu.Lock()
	c.tasks = append(c.tasks, cronEntry{spec: spec, task: task})
	c.mu.Unlock()
	return nil
}
func (c *Cron) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	c.tick(ctx, time.Now())
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			c.tick(ctx, now)
		}
	}
}
func (c *Cron) tick(ctx context.Context, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for n := range c.tasks {
		e := &c.tasks[n]
		if sameMinute(e.last, now) || !match(e.spec, now) {
			continue
		}
		e.last = now
		_ = c.queue.Submit(ctx, e.task())
	}
}
func sameMinute(a, b time.Time) bool {
	return !a.IsZero() && a.Truncate(time.Minute).Equal(b.Truncate(time.Minute))
}
func validSpec(s string) bool {
	var a, b, c, d, e string
	_, err := fmt.Sscan(s, &a, &b, &c, &d, &e)
	return err == nil
}
func match(spec string, t time.Time) bool {
	var f [5]string
	if _, e := fmt.Sscan(spec, &f[0], &f[1], &f[2], &f[3], &f[4]); e != nil {
		return false
	}
	vals := [5]int{t.Minute(), t.Hour(), t.Day(), int(t.Month()), int(t.Weekday())}
	for i, v := range vals {
		if f[i] != "*" && f[i] != fmt.Sprint(v) {
			return false
		}
	}
	return true
}
