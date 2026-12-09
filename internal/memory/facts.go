package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cortexgo/cortexgo/internal/tenant"
)

// Fact is a user-scoped long-term memory item. Values should not contain secrets.
type Fact struct {
	UserID    string    `json:"user_id"`
	Key       string    `json:"key"`
	Value     string    `json:"value"`
	Source    string    `json:"source,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Sensitive bool      `json:"sensitive,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
}

type FactPrivacyPolicy struct {
	AllowSensitive bool
	MaxValueBytes  int
	DefaultTTL     time.Duration
}

type FactStore interface {
	Upsert(ctx context.Context, fact Fact) error
	List(ctx context.Context, userID string) ([]Fact, error)
	Forget(ctx context.Context, userID, key string) error
}

type UserForgetStore interface {
	FactStore
	ForgetUser(ctx context.Context, userID string) error
}

// factSweepInterval bounds how long an expired fact belonging to an idle user
// may stay resident. The requesting user's facts are always swept on List.
const factSweepInterval = time.Minute

// factTable indexes facts by tenant-scoped user, then by key, so per-user
// operations do not scan every tenant's facts and cannot match another
// tenant's entries. Callers must hold the owning store's lock.
type factTable struct {
	users     map[string]map[string]Fact
	lastSweep time.Time
}

func newFactTable() factTable {
	return factTable{users: make(map[string]map[string]Fact)}
}

func (t *factTable) upsert(ctx context.Context, fact Fact, policy FactPrivacyPolicy, now time.Time) error {
	scope := factScope(ctx, fact.UserID)
	var existing *Fact
	if value, ok := t.users[scope][fact.Key]; ok {
		existing = &value
	}
	fact, err := normalizeFact(fact, policy, existing, now)
	if err != nil {
		return err
	}
	if fact.CreatedAt.IsZero() {
		fact.CreatedAt = now
	}
	fact.UpdatedAt = now
	bucket := t.users[scope]
	if bucket == nil {
		bucket = make(map[string]Fact)
		t.users[scope] = bucket
	}
	bucket[fact.Key] = fact
	return nil
}

// list returns the user's visible facts sorted by key and reports whether any
// expired facts were removed.
func (t *factTable) list(ctx context.Context, userID string, policy FactPrivacyPolicy, now time.Time) ([]Fact, bool) {
	scope := factScope(ctx, userID)
	changed := sweepBucket(t.users, scope, now)
	if now.Sub(t.lastSweep) >= factSweepInterval {
		t.lastSweep = now
		for other := range t.users {
			if sweepBucket(t.users, other, now) {
				changed = true
			}
		}
	}
	bucket := t.users[scope]
	result := make([]Fact, 0, len(bucket))
	for _, fact := range bucket {
		if fact.Sensitive && !policy.AllowSensitive {
			continue
		}
		result = append(result, fact)
	}
	sort.Slice(result, func(a, b int) bool { return result[a].Key < result[b].Key })
	return result, changed
}

func (t *factTable) forget(ctx context.Context, userID, key string) {
	scope := factScope(ctx, userID)
	if bucket := t.users[scope]; bucket != nil {
		delete(bucket, key)
		if len(bucket) == 0 {
			delete(t.users, scope)
		}
	}
}

func (t *factTable) forgetUser(ctx context.Context, userID string) {
	delete(t.users, factScope(ctx, userID))
}

// flatten returns the legacy on-disk representation keyed by factID.
func (t *factTable) flatten() map[string]Fact {
	flat := make(map[string]Fact)
	for scope, bucket := range t.users {
		for key, fact := range bucket {
			flat[scope+"\x00"+key] = fact
		}
	}
	return flat
}

func (t *factTable) load(flat map[string]Fact) {
	t.users = make(map[string]map[string]Fact)
	for id, fact := range flat {
		scope := strings.TrimSuffix(id, "\x00"+fact.Key)
		if scope == id {
			// Malformed ID: fall back to the last separator.
			if cut := strings.LastIndex(id, "\x00"); cut >= 0 {
				scope = id[:cut]
			}
		}
		bucket := t.users[scope]
		if bucket == nil {
			bucket = make(map[string]Fact)
			t.users[scope] = bucket
		}
		bucket[fact.Key] = fact
	}
}

func sweepBucket(users map[string]map[string]Fact, scope string, now time.Time) bool {
	bucket := users[scope]
	changed := false
	for key, fact := range bucket {
		if isExpired(fact, now) {
			delete(bucket, key)
			changed = true
		}
	}
	if bucket != nil && len(bucket) == 0 {
		delete(users, scope)
	}
	return changed
}

// InMemoryFactStore provides deterministic, concurrency-safe long-term memory for local use.
type InMemoryFactStore struct {
	mu     sync.Mutex
	facts  factTable
	policy FactPrivacyPolicy
}

func NewInMemoryFactStore() *InMemoryFactStore {
	return NewInMemoryFactStoreWithPolicy(FactPrivacyPolicy{})
}

func NewInMemoryFactStoreWithPolicy(policy FactPrivacyPolicy) *InMemoryFactStore {
	return &InMemoryFactStore{facts: newFactTable(), policy: policy}
}

func (s *InMemoryFactStore) Upsert(ctx context.Context, fact Fact) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.facts.upsert(ctx, fact, s.policy, now)
}

func (s *InMemoryFactStore) List(ctx context.Context, userID string) ([]Fact, error) {
	if err := validateFactIdentifiers(ctx, userID); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	result, _ := s.facts.list(ctx, userID, s.policy, now)
	return result, nil
}

func (s *InMemoryFactStore) Forget(ctx context.Context, userID, key string) error {
	if err := validateFactIdentifiers(ctx, userID, key); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.facts.forget(ctx, userID, key)
	return nil
}

func (s *InMemoryFactStore) ForgetUser(ctx context.Context, userID string) error {
	if err := validateFactIdentifiers(ctx, userID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.facts.forgetUser(ctx, userID)
	return nil
}

func validateFact(fact Fact, policy FactPrivacyPolicy) error {
	if fact.UserID == "" || fact.Key == "" {
		return fmt.Errorf("memory: fact user ID and key are required")
	}
	if strings.Contains(fact.UserID, "\x00") || strings.Contains(fact.Key, "\x00") {
		return fmt.Errorf("memory: fact user ID and key must not contain NUL")
	}
	if fact.Sensitive && !policy.AllowSensitive {
		return fmt.Errorf("memory: sensitive facts are disabled by policy")
	}
	if policy.MaxValueBytes > 0 && len(fact.Value) > policy.MaxValueBytes {
		return fmt.Errorf("memory: fact value exceeds privacy policy limit")
	}
	return nil
}

// validateFactIdentifiers rejects NUL, the tenant scope separator, so a
// crafted ID cannot address another tenant's facts.
func validateFactIdentifiers(ctx context.Context, ids ...string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	for _, id := range ids {
		if strings.Contains(id, "\x00") {
			return fmt.Errorf("memory: fact user ID and key must not contain NUL")
		}
	}
	return nil
}

func normalizeFact(fact Fact, policy FactPrivacyPolicy, existing *Fact, now time.Time) (Fact, error) {
	if err := validateFact(fact, policy); err != nil {
		return Fact{}, err
	}
	if existing != nil {
		fact.CreatedAt = existing.CreatedAt
		if fact.ExpiresAt.IsZero() {
			fact.ExpiresAt = existing.ExpiresAt
		}
	}
	if fact.ExpiresAt.IsZero() && policy.DefaultTTL > 0 {
		fact.ExpiresAt = now.Add(policy.DefaultTTL)
	}
	return fact, nil
}

func isExpired(fact Fact, now time.Time) bool {
	return !fact.ExpiresAt.IsZero() && !now.Before(fact.ExpiresAt)
}

// FileFactStore persists user facts as JSON with restrictive file permissions.
type FileFactStore struct {
	mu     sync.Mutex
	path   string
	facts  factTable
	policy FactPrivacyPolicy
}

func OpenFileFactStore(path string) (*FileFactStore, error) {
	return OpenFileFactStoreWithPolicy(path, FactPrivacyPolicy{})
}

func OpenFileFactStoreWithPolicy(path string, policy FactPrivacyPolicy) (*FileFactStore, error) {
	s := &FileFactStore{path: path, facts: newFactTable(), policy: policy}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("memory: read fact store: %w", err)
	}
	if len(data) == 0 {
		return s, nil
	}
	var flat map[string]Fact
	if err := json.Unmarshal(data, &flat); err != nil {
		return nil, fmt.Errorf("memory: decode fact store: %w", err)
	}
	s.facts.load(flat)
	return s, nil
}

func (s *FileFactStore) Upsert(ctx context.Context, fact Fact) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.facts.upsert(ctx, fact, s.policy, now); err != nil {
		return err
	}
	return s.persistLocked()
}

func (s *FileFactStore) List(ctx context.Context, userID string) ([]Fact, error) {
	if err := validateFactIdentifiers(ctx, userID); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	result, changed := s.facts.list(ctx, userID, s.policy, now)
	if changed {
		if err := s.persistLocked(); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (s *FileFactStore) Forget(ctx context.Context, userID, key string) error {
	if err := validateFactIdentifiers(ctx, userID, key); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.facts.forget(ctx, userID, key)
	return s.persistLocked()
}

func (s *FileFactStore) ForgetUser(ctx context.Context, userID string) error {
	if err := validateFactIdentifiers(ctx, userID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.facts.forgetUser(ctx, userID)
	return s.persistLocked()
}

func factScope(ctx context.Context, userID string) string {
	return tenant.ScopeID(ctx, userID)
}

func (s *FileFactStore) persistLocked() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("memory: create fact store directory: %w", err)
	}
	data, err := json.MarshalIndent(s.facts.flatten(), "", "  ")
	if err != nil {
		return fmt.Errorf("memory: encode fact store: %w", err)
	}
	if err := writeFileAtomic(s.path, data, ".facts-*"); err != nil {
		return fmt.Errorf("memory: persist fact store: %w", err)
	}
	return nil
}
