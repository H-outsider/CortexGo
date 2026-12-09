package agent

import (
	"context"
	"sync"

	"github.com/cortexgo/cortexgo/internal/tenant"
)

// WithTenantID associates a tenant with an Agent request. The tenant is part
// of the session lock key and prevents same-named sessions across tenants from
// blocking or sharing concurrency state.
func WithTenantID(ctx context.Context, tenantID string) context.Context {
	return tenant.WithID(ctx, tenantID)
}

func TenantIDFromContext(ctx context.Context) string {
	return tenant.ID(ctx)
}

func sessionKey(ctx context.Context, sessionID string) string {
	return TenantIDFromContext(ctx) + "\x00" + sessionID
}

// SessionLocker serializes operations for one logical conversation key.
// Implementations may be local or distributed; callers must always invoke the
// returned release function exactly once after a successful acquisition.
type SessionLocker interface {
	Acquire(context.Context, string) (release func(), err error)
}

type sessionLockEntry struct {
	gate chan struct{}
	refs int
}

// LocalSessionLocker provides cancellable, per-key mutual exclusion within a
// process. Entries are reference counted so idle sessions do not accumulate in
// memory indefinitely.
type LocalSessionLocker struct {
	mu    sync.Mutex
	locks map[string]*sessionLockEntry
}

func NewLocalSessionLocker() *LocalSessionLocker {
	return &LocalSessionLocker{locks: make(map[string]*sessionLockEntry)}
}

func (l *LocalSessionLocker) Acquire(ctx context.Context, key string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if key == "" {
		return func() {}, nil
	}
	// select picks randomly among ready cases, so without this check a free
	// lock would sometimes be granted to an already-canceled caller.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	l.mu.Lock()
	entry := l.locks[key]
	if entry == nil {
		entry = &sessionLockEntry{gate: make(chan struct{}, 1)}
		l.locks[key] = entry
	}
	entry.refs++
	l.mu.Unlock()

	select {
	case entry.gate <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() {
				<-entry.gate
				l.release(key, entry)
			})
		}, nil
	case <-ctx.Done():
		l.release(key, entry)
		return nil, ctx.Err()
	}
}

func (l *LocalSessionLocker) release(key string, entry *sessionLockEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry.refs--
	if entry.refs == 0 && l.locks[key] == entry {
		delete(l.locks, key)
	}
}
