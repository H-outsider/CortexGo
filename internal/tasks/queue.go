package tasks

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/cortexgo/cortexgo/internal/apperror"
	"github.com/cortexgo/cortexgo/internal/core"
	"github.com/cortexgo/cortexgo/internal/tenant"
	cronlib "github.com/robfig/cron/v3"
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
	token                 uint64
}

var ErrQueueClosed = errors.New("tasks: queue is closed")

type Queue struct {
	jobs        chan queuedJob
	workers     int
	mu          sync.RWMutex
	records     map[string]Record
	idle        *sync.Cond
	pending     int
	nextToken   uint64
	started     bool
	closing     bool
	stopCh      chan struct{}
	stopOnce    sync.Once
	workerWG    sync.WaitGroup
	ErrorLogger func(taskID string, err error)
	RetryPolicy RetryPolicy
}

type queuedJob struct {
	task     core.Task
	tenantID string
	attempts int
	token    uint64
}

func NewQueue(buffer, workers int) *Queue {
	if buffer < 1 {
		buffer = 1
	}
	if workers < 1 {
		workers = 1
	}
	q := &Queue{
		jobs:        make(chan queuedJob, buffer),
		workers:     workers,
		records:     make(map[string]Record),
		stopCh:      make(chan struct{}),
		RetryPolicy: DefaultRetryPolicy(),
	}
	q.idle = sync.NewCond(&q.mu)
	return q
}
func (q *Queue) Start(ctx context.Context) {
	ctx = normalizeTaskContext(ctx)
	q.mu.Lock()
	if q.started || q.closing {
		q.mu.Unlock()
		return
	}
	q.started = true
	q.workerWG.Add(q.workers)
	q.mu.Unlock()
	for n := 0; n < q.workers; n++ {
		go q.worker(ctx)
	}
	if done := ctx.Done(); done != nil {
		go func() {
			select {
			case <-done:
				_ = q.Shutdown(context.Background())
			case <-q.stopCh:
			}
		}()
	}
}
func (q *Queue) Submit(ctx context.Context, task core.Task) error {
	ctx = normalizeTaskContext(ctx)
	if task == nil || task.ID() == "" {
		return fmt.Errorf("tasks: task and ID are required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	tenantID := tenant.ID(ctx)
	q.mu.Lock()
	if q.closing {
		q.mu.Unlock()
		return ErrQueueClosed
	}
	q.nextToken++
	token := q.nextToken
	key := recordKey(tenantID, task.ID())
	q.records[key] = Record{ID: task.ID(), TenantID: tenantID, Status: Queued, token: token}
	q.pending++
	q.mu.Unlock()

	job := queuedJob{task: task, tenantID: tenantID, token: token}
	select {
	case q.jobs <- job:
		return nil
	case <-ctx.Done():
		q.rollbackSubmission(key, token)
		return ctx.Err()
	}
}
func (q *Queue) worker(ctx context.Context) {
	defer q.workerWG.Done()
	for {
		select {
		case <-q.stopCh:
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
	q.set(Record{ID: task.ID(), TenantID: tenantID, Status: Running, Attempts: attempts, StartedAt: now, token: job.token})
	run := &core.Run{ID: "run-" + task.ID(), TaskID: task.ID(), TenantID: tenantID, Status: string(Running), StartedAt: now}
	err := executeTaskSafely(tenant.WithID(ctx, tenantID), task, run)
	rec := Record{ID: task.ID(), TenantID: tenantID, Status: Completed, Attempts: attempts, StartedAt: now, FinishedAt: time.Now().UTC(), token: job.token}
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
			q.scheduleRetry(ctx, queuedJob{task: task, tenantID: tenantID, attempts: attempts, token: job.token}, delay, err)
			return
		}
	}
	q.set(rec)
	q.finishPending()
}

func (q *Queue) scheduleRetry(ctx context.Context, job queuedJob, delay time.Duration, cause error) {
	if delay <= 0 {
		q.enqueueRetry(ctx, job, cause)
		return
	}
	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
			q.enqueueRetry(ctx, job, cause)
		case <-ctx.Done():
			q.abandonRetry(job, cause)
		}
	}()
}

func (q *Queue) enqueueRetry(ctx context.Context, job queuedJob, cause error) {
	select {
	case q.jobs <- job:
	case <-ctx.Done():
		q.abandonRetry(job, cause)
	}
}

func (q *Queue) abandonRetry(job queuedJob, cause error) {
	q.set(Record{
		ID:         job.task.ID(),
		TenantID:   job.tenantID,
		Status:     DeadLetter,
		Error:      apperror.From(cause),
		Attempts:   job.attempts,
		FinishedAt: time.Now().UTC(),
		token:      job.token,
	})
	if q.ErrorLogger != nil {
		q.ErrorLogger(job.task.ID(), cause)
	}
	q.finishPending()
}

func executeTaskSafely(ctx context.Context, task core.Task, run *core.Run) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("task panic: %v\n%s", recovered, debug.Stack())
		}
	}()
	return task.Execute(ctx, run)
}

func (q *Queue) rollbackSubmission(key string, token uint64) {
	q.mu.Lock()
	if record, ok := q.records[key]; ok && record.token == token && record.Status == Queued {
		delete(q.records, key)
	}
	q.finishPendingLocked()
	q.mu.Unlock()
}

func (q *Queue) finishPending() {
	q.mu.Lock()
	q.finishPendingLocked()
	q.mu.Unlock()
}

func (q *Queue) finishPendingLocked() {
	if q.pending > 0 {
		q.pending--
	}
	if q.pending == 0 {
		q.idle.Broadcast()
	}
}

// Wait blocks until all submitted tasks and their scheduled retries reach a
// terminal state.
func (q *Queue) Wait() {
	q.mu.Lock()
	for q.pending > 0 {
		q.idle.Wait()
	}
	q.mu.Unlock()
}

// Shutdown stops accepting new tasks, drains submitted work, then stops
// workers. If ctx expires first, Shutdown returns ctx.Err while workers keep
// draining in the background.
func (q *Queue) Shutdown(ctx context.Context) error {
	ctx = normalizeTaskContext(ctx)
	q.mu.Lock()
	q.closing = true
	q.mu.Unlock()

	done := make(chan struct{})
	go func() {
		q.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		return ctx.Err()
	}
	q.stopOnce.Do(func() { close(q.stopCh) })
	q.workerWG.Wait()
	return nil
}

// set stores r unless a newer submission with the same ID already owns the
// record, so an older overlapping run cannot overwrite a newer run's state.
func (q *Queue) set(r Record) {
	q.mu.Lock()
	defer q.mu.Unlock()
	key := recordKey(r.TenantID, r.ID)
	if current, ok := q.records[key]; ok && current.token > r.token {
		return
	}
	q.records[key] = r
}
func (q *Queue) Get(id string) (Record, bool) {
	return q.GetContext(context.Background(), id)
}

// GetContext returns a task record scoped to the tenant in ctx.
func (q *Queue) GetContext(ctx context.Context, id string) (Record, bool) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	r, ok := q.records[recordKey(tenant.ID(ctx), id)]
	return r, ok
}

// recordKey matches tenant.ScopeID without allocating a context per lookup.
func recordKey(tenantID, id string) string {
	if tenantID == "" {
		return id
	}
	return tenantID + "\x00" + id
}

type Cron struct {
	queue    *Queue
	mu       sync.Mutex
	entries  []cronEntry
	parser   cronlib.Parser
	location *time.Location
	misfire  MisfirePolicy
	grace    time.Duration
}

type cronEntry struct {
	spec     string
	schedule cronlib.Schedule
	task     func() core.Task
	next     time.Time
}

type MisfirePolicy int

const (
	MisfireRunOnce MisfirePolicy = iota
	MisfireSkip
	MisfireRunAll
)

type CronOption func(*Cron)

// WithCronLocation sets the timezone used to calculate every schedule.
func WithCronLocation(location *time.Location) CronOption {
	return func(c *Cron) {
		if location != nil {
			c.location = location
		}
	}
}

// WithCronMisfirePolicy controls what happens when one or more scheduled
// occurrences were missed while the scheduler was delayed.
func WithCronMisfirePolicy(policy MisfirePolicy) CronOption {
	return func(c *Cron) { c.misfire = policy }
}

func NewCron(queue *Queue, options ...CronOption) *Cron {
	c := &Cron{
		queue:    queue,
		parser:   cronlib.NewParser(cronlib.Minute | cronlib.Hour | cronlib.Dom | cronlib.Month | cronlib.Dow | cronlib.Descriptor),
		location: time.UTC,
		misfire:  MisfireRunOnce,
		grace:    time.Minute,
	}
	for _, option := range options {
		if option != nil {
			option(c)
		}
	}
	if c.location == nil {
		c.location = time.UTC
	}
	if c.misfire < MisfireRunOnce || c.misfire > MisfireRunAll {
		c.misfire = MisfireRunOnce
	}
	return c
}

func (c *Cron) Add(spec string, task func() core.Task) error {
	if c == nil || c.queue == nil || task == nil {
		return fmt.Errorf("tasks: cron dependencies are required")
	}
	spec = strings.TrimSpace(spec)
	if strings.HasPrefix(spec, "CRON_TZ=") || strings.HasPrefix(spec, "TZ=") {
		return fmt.Errorf("tasks: set cron timezone with WithCronLocation instead of a spec prefix")
	}
	schedule, err := c.parser.Parse(spec)
	if err != nil {
		return fmt.Errorf("tasks: invalid cron spec %q: %w", spec, err)
	}
	c.mu.Lock()
	c.entries = append(c.entries, cronEntry{spec: spec, schedule: schedule, task: task})
	c.mu.Unlock()
	return nil
}

func (c *Cron) Run(ctx context.Context) {
	if c == nil || c.queue == nil {
		return
	}
	ctx = normalizeTaskContext(ctx)
	ticker := time.NewTicker(time.Second)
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
	now = now.In(c.location)
	type scheduledTask struct {
		task  func() core.Task
		count int
	}
	var dueTasks []scheduledTask
	c.mu.Lock()
	for n := range c.entries {
		entry := &c.entries[n]
		if entry.next.IsZero() {
			entry.next = entry.schedule.Next(now)
			continue
		}
		var occurrences []time.Time
		for !entry.next.After(now) && len(occurrences) < 1000 {
			occurrences = append(occurrences, entry.next)
			entry.next = entry.schedule.Next(entry.next)
		}
		if len(occurrences) == 1000 && !entry.next.After(now) {
			entry.next = entry.schedule.Next(now)
		}
		selected := c.selectOccurrences(occurrences, now)
		if len(selected) > 0 {
			dueTasks = append(dueTasks, scheduledTask{task: entry.task, count: len(selected)})
		}
	}
	c.mu.Unlock()

	for _, due := range dueTasks {
		for i := 0; i < due.count; i++ {
			task := due.task()
			if task == nil {
				continue
			}
			_ = c.queue.Submit(ctx, task)
		}
	}
}

func (c *Cron) selectOccurrences(occurrences []time.Time, now time.Time) []time.Time {
	if len(occurrences) == 0 {
		return nil
	}
	if len(occurrences) == 1 && now.Sub(occurrences[0]) <= c.grace {
		return occurrences
	}
	switch c.misfire {
	case MisfireSkip:
		return nil
	case MisfireRunAll:
		return occurrences
	default:
		return occurrences[len(occurrences)-1:]
	}
}
