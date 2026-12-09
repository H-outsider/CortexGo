package security

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

var (
	ErrAPIKeyNotFound = errors.New("security: API key not found")
	ErrAPIKeyRevoked  = errors.New("security: API key revoked")
)

type APIKeyMetadata struct {
	ID         string    `json:"id"`
	Prefix     string    `json:"prefix"`
	Identity   Identity  `json:"identity"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at,omitempty"`
	LastUsedAt time.Time `json:"last_used_at,omitempty"`
	RevokedAt  time.Time `json:"revoked_at,omitempty"`
}

// CreatedAPIKey contains the secret exactly once. Only Metadata is persisted.
type CreatedAPIKey struct {
	Key string `json:"-"`
	APIKeyMetadata
}

type apiKeyRecord struct {
	Hash string `json:"hash"`
	APIKeyMetadata
}

type apiKeyFile struct {
	Version int            `json:"version"`
	Keys    []apiKeyRecord `json:"keys"`
}

type APIKeyStore struct {
	mu   sync.RWMutex
	keys map[string]apiKeyRecord
}

func NewAPIKeyStore() *APIKeyStore {
	return &APIKeyStore{keys: make(map[string]apiKeyRecord)}
}

func keyHash(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:])
}

// Create generates a cryptographically random key. ttl <= 0 creates a key
// without a store-level expiration unless Identity.ExpiresAt is already set.
func (s *APIKeyStore) Create(identity Identity, ttl time.Duration) (CreatedAPIKey, error) {
	created, record, err := newAPIKeyRecord(identity, ttl)
	if err != nil {
		return CreatedAPIKey{}, err
	}
	s.mu.Lock()
	if s.keys == nil {
		s.keys = make(map[string]apiKeyRecord)
	}
	s.keys[record.Hash] = record
	s.mu.Unlock()
	return created, nil
}

func newAPIKeyRecord(identity Identity, ttl time.Duration) (CreatedAPIKey, apiKeyRecord, error) {
	keyBytes := make([]byte, 32)
	if _, err := rand.Read(keyBytes); err != nil {
		return CreatedAPIKey{}, apiKeyRecord{}, fmt.Errorf("security: generate API key: %w", err)
	}
	idBytes := make([]byte, 12)
	if _, err := rand.Read(idBytes); err != nil {
		return CreatedAPIKey{}, apiKeyRecord{}, fmt.Errorf("security: generate API key ID: %w", err)
	}
	secret := "cgk_" + base64.RawURLEncoding.EncodeToString(keyBytes)
	now := time.Now().UTC()
	expiresAt := identity.ExpiresAt
	if ttl > 0 {
		expiresAt = now.Add(ttl)
	}
	identity.ExpiresAt = expiresAt
	metadata := APIKeyMetadata{
		ID: base64.RawURLEncoding.EncodeToString(idBytes), Prefix: displayKeyPrefix(secret),
		Identity: cloneIdentity(identity), CreatedAt: now, ExpiresAt: expiresAt,
	}
	record := apiKeyRecord{Hash: keyHash(secret), APIKeyMetadata: metadata}
	return CreatedAPIKey{Key: secret, APIKeyMetadata: cloneAPIKeyMetadata(metadata)}, record, nil
}

// Put keeps backward compatibility for caller-supplied keys while storing only
// their hash. New integrations should prefer Create.
func (s *APIKeyStore) Put(key string, identity Identity) {
	now := time.Now().UTC()
	hash := keyHash(key)
	record := apiKeyRecord{Hash: hash, APIKeyMetadata: APIKeyMetadata{
		ID: hash[:24], Prefix: displayKeyPrefix(key), Identity: cloneIdentity(identity),
		CreatedAt: now, ExpiresAt: identity.ExpiresAt,
	}}
	s.mu.Lock()
	if s.keys == nil {
		s.keys = make(map[string]apiKeyRecord)
	}
	s.keys[hash] = record
	s.mu.Unlock()
}

func (s *APIKeyStore) Authenticate(key string) (Identity, bool) {
	if key == "" {
		return Identity{}, false
	}
	hash := keyHash(key)
	now := time.Now().UTC()
	s.mu.RLock()
	record, ok := s.keys[hash]
	s.mu.RUnlock()
	if !ok || !record.RevokedAt.IsZero() || (!record.ExpiresAt.IsZero() && !now.Before(record.ExpiresAt)) {
		return Identity{}, false
	}
	if now.Sub(record.LastUsedAt) >= lastUsedResolution {
		// Only take the write lock when LastUsedAt is stale, so concurrent
		// requests with the same key do not serialize on every call.
		s.mu.Lock()
		if current, ok := s.keys[hash]; ok && current.RevokedAt.IsZero() {
			current.LastUsedAt = now
			s.keys[hash] = current
		}
		s.mu.Unlock()
	}
	return cloneIdentity(record.Identity), true
}

// lastUsedResolution bounds how often Authenticate rewrites LastUsedAt.
const lastUsedResolution = time.Second

// Revoke revokes a key by its secret without retaining the plaintext.
func (s *APIKeyStore) Revoke(key string) {
	_ = s.revokeHash(keyHash(key))
}

func (s *APIKeyStore) RevokeID(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for hash, record := range s.keys {
		if record.ID == id {
			if record.RevokedAt.IsZero() {
				record.RevokedAt = time.Now().UTC()
				s.keys[hash] = record
			}
			return nil
		}
	}
	return ErrAPIKeyNotFound
}

func (s *APIKeyStore) revokeHash(hash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.keys[hash]
	if !ok {
		return ErrAPIKeyNotFound
	}
	if record.RevokedAt.IsZero() {
		record.RevokedAt = time.Now().UTC()
		s.keys[hash] = record
	}
	return nil
}

// Rotate creates a replacement with the same identity and revokes the old key
// atomically in memory. The new secret is returned exactly once.
func (s *APIKeyStore) Rotate(id string, ttl time.Duration) (CreatedAPIKey, error) {
	s.mu.RLock()
	var identity Identity
	found := false
	for _, record := range s.keys {
		if record.ID == id && record.RevokedAt.IsZero() {
			identity, found = cloneIdentity(record.Identity), true
			break
		}
	}
	s.mu.RUnlock()
	if !found {
		return CreatedAPIKey{}, ErrAPIKeyNotFound
	}
	created, replacement, err := newAPIKeyRecord(identity, ttl)
	if err != nil {
		return CreatedAPIKey{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for hash, record := range s.keys {
		if record.ID == id && record.RevokedAt.IsZero() {
			record.RevokedAt = time.Now().UTC()
			s.keys[hash] = record
			s.keys[replacement.Hash] = replacement
			return created, nil
		}
	}
	return CreatedAPIKey{}, ErrAPIKeyNotFound
}

func (s *APIKeyStore) List() []APIKeyMetadata {
	s.mu.RLock()
	result := make([]APIKeyMetadata, 0, len(s.keys))
	for _, record := range s.keys {
		result = append(result, cloneAPIKeyMetadata(record.APIKeyMetadata))
	}
	s.mu.RUnlock()
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.Before(result[j].CreatedAt) })
	return result
}

func (s *APIKeyStore) Save(path string) error {
	s.mu.RLock()
	records := make([]apiKeyRecord, 0, len(s.keys))
	for _, record := range s.keys {
		records = append(records, record)
	}
	s.mu.RUnlock()
	sort.Slice(records, func(i, j int) bool { return records[i].ID < records[j].ID })
	data, err := json.MarshalIndent(apiKeyFile{Version: 1, Keys: records}, "", "  ")
	if err != nil {
		return fmt.Errorf("security: encode API keys: %w", err)
	}
	return atomicSaveAPIKeys(path, data)
}

func (s *APIKeyStore) Load(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	keys := make(map[string]apiKeyRecord)
	var stored apiKeyFile
	if err := json.Unmarshal(data, &stored); err == nil && stored.Version == 1 {
		for _, record := range stored.Keys {
			if len(record.Hash) != sha256.Size*2 || record.ID == "" || record.Prefix == "" {
				return errors.New("security: invalid persisted API key record")
			}
			keys[record.Hash] = record
		}
	} else {
		// Backward compatibility for the original hash -> Identity format.
		var legacy map[string]Identity
		if err := json.Unmarshal(data, &legacy); err != nil {
			return err
		}
		now := time.Now().UTC()
		for hash, identity := range legacy {
			if len(hash) != sha256.Size*2 {
				return errors.New("security: invalid legacy API key hash")
			}
			keys[hash] = apiKeyRecord{Hash: hash, APIKeyMetadata: APIKeyMetadata{
				ID: hash[:24], Prefix: "legacy", Identity: cloneIdentity(identity),
				CreatedAt: now, ExpiresAt: identity.ExpiresAt,
			}}
		}
	}
	s.mu.Lock()
	s.keys = keys
	s.mu.Unlock()
	return nil
}

func displayKeyPrefix(key string) string {
	const length = 12
	if len(key) <= length {
		return key
	}
	return key[:length]
}

func cloneIdentity(identity Identity) Identity {
	identity.Roles = append([]string(nil), identity.Roles...)
	return identity
}

func cloneAPIKeyMetadata(metadata APIKeyMetadata) APIKeyMetadata {
	metadata.Identity = cloneIdentity(metadata.Identity)
	return metadata
}

func atomicSaveAPIKeys(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".apikey-*")
	if err != nil {
		return err
	}
	tmp := file.Name()
	defer os.Remove(tmp)
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
