package knowledge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/cortexgo/cortexgo/internal/tenant"
)

type DocumentVersionStatus string

const (
	DocumentVersionCurrent    DocumentVersionStatus = "current"
	DocumentVersionHistorical DocumentVersionStatus = "historical"
)

var ErrDocumentVersionNotFound = errors.New("knowledge: document version not found")

type DocumentVersion struct {
	DocumentID string                `json:"document_id"`
	Version    string                `json:"version"`
	Hash       string                `json:"hash"`
	Status     DocumentVersionStatus `json:"status"`
	CreatedAt  time.Time             `json:"created_at"`
	Document   Document              `json:"document"`
}

type documentHistory struct {
	Current  string            `json:"current"`
	Next     int               `json:"next"`
	Versions []DocumentVersion `json:"versions"`
}

type VersionStore struct {
	mu        sync.RWMutex
	histories map[string]documentHistory
	path      string
	now       func() time.Time
}

func NewVersionStore() *VersionStore {
	return &VersionStore{histories: make(map[string]documentHistory), now: time.Now}
}

// OpenVersionStore opens a persistent document-version catalog. The catalog
// stores immutable documents and the current-version pointer; search chunks
// remain the responsibility of the wrapped Index.
func OpenVersionStore(path string) (*VersionStore, error) {
	if path == "" {
		return nil, fmt.Errorf("knowledge: version store path is required")
	}
	store := &VersionStore{histories: make(map[string]documentHistory), path: path, now: time.Now}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return store, nil
	}
	if err != nil {
		return nil, fmt.Errorf("knowledge: read version store: %w", err)
	}
	if err := json.Unmarshal(data, &store.histories); err != nil {
		return nil, fmt.Errorf("knowledge: decode version store: %w", err)
	}
	if store.histories == nil {
		store.histories = make(map[string]documentHistory)
	}
	return store, nil
}

func (s *VersionStore) Add(document Document) (DocumentVersion, bool) {
	version, created, _ := s.AddContext(context.Background(), document)
	return version, created
}

func (s *VersionStore) AddContext(ctx context.Context, document Document) (DocumentVersion, bool, error) {
	if err := contextError(ctx); err != nil {
		return DocumentVersion{}, false, err
	}
	if document.ID == "" {
		return DocumentVersion{}, false, fmt.Errorf("knowledge: document ID is required")
	}
	encodedDocument, err := json.Marshal(document)
	if err != nil {
		return DocumentVersion{}, false, fmt.Errorf("knowledge: hash document: %w", err)
	}
	h := sha256.Sum256(encodedDocument)
	hash := hex.EncodeToString(h[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	key := tenant.ScopeID(ctx, document.ID)
	history := s.histories[key]
	if current, ok := findDocumentVersion(history, history.Current); ok && current.Hash == hash {
		return cloneDocumentVersion(current), false, nil
	}
	previous := cloneDocumentHistory(history)
	_, existed := s.histories[key]
	for index := range history.Versions {
		history.Versions[index].Status = DocumentVersionHistorical
	}
	history.Next++
	version := DocumentVersion{
		DocumentID: document.ID, Version: fmt.Sprintf("v%d", history.Next), Hash: hash,
		Status: DocumentVersionCurrent, CreatedAt: s.currentTime(), Document: cloneDocument(document),
	}
	history.Current = version.Version
	history.Versions = append(history.Versions, version)
	s.histories[key] = history
	if err := s.persistLocked(); err != nil {
		if existed {
			s.histories[key] = previous
		} else {
			delete(s.histories, key)
		}
		return DocumentVersion{}, false, err
	}
	return cloneDocumentVersion(version), true, nil
}

func (s *VersionStore) List(documentID string) []DocumentVersion {
	return s.ListContext(context.Background(), documentID)
}

func (s *VersionStore) ListContext(ctx context.Context, documentID string) []DocumentVersion {
	s.mu.RLock()
	defer s.mu.RUnlock()
	history := s.histories[tenant.ScopeID(ctx, documentID)]
	return cloneDocumentVersions(history.Versions)
}

func (s *VersionStore) Current(ctx context.Context, documentID string) (DocumentVersion, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	history := s.histories[tenant.ScopeID(ctx, documentID)]
	version, ok := findDocumentVersion(history, history.Current)
	return cloneDocumentVersion(version), ok
}

func (s *VersionStore) Get(ctx context.Context, documentID, versionID string) (DocumentVersion, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	version, ok := findDocumentVersion(s.histories[tenant.ScopeID(ctx, documentID)], versionID)
	return cloneDocumentVersion(version), ok
}

func (s *VersionStore) Rollback(ctx context.Context, documentID, versionID string) (DocumentVersion, error) {
	if err := contextError(ctx); err != nil {
		return DocumentVersion{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := tenant.ScopeID(ctx, documentID)
	history := s.histories[key]
	if _, ok := findDocumentVersion(history, versionID); !ok {
		return DocumentVersion{}, fmt.Errorf("%w: %s@%s", ErrDocumentVersionNotFound, documentID, versionID)
	}
	previous := cloneDocumentHistory(history)
	history.Current = versionID
	for index := range history.Versions {
		if history.Versions[index].Version == versionID {
			history.Versions[index].Status = DocumentVersionCurrent
		} else {
			history.Versions[index].Status = DocumentVersionHistorical
		}
	}
	s.histories[key] = history
	if err := s.persistLocked(); err != nil {
		s.histories[key] = previous
		return DocumentVersion{}, err
	}
	version, _ := findDocumentVersion(history, versionID)
	return cloneDocumentVersion(version), nil
}

func (s *VersionStore) DeleteVersion(ctx context.Context, documentID, versionID string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := tenant.ScopeID(ctx, documentID)
	history := s.histories[key]
	index := -1
	for n := range history.Versions {
		if history.Versions[n].Version == versionID {
			index = n
			break
		}
	}
	if index < 0 {
		return fmt.Errorf("%w: %s@%s", ErrDocumentVersionNotFound, documentID, versionID)
	}
	previous := cloneDocumentHistory(history)
	history.Versions = append(history.Versions[:index:index], history.Versions[index+1:]...)
	if history.Current == versionID {
		history.Current = ""
		if len(history.Versions) > 0 {
			history.Current = history.Versions[len(history.Versions)-1].Version
		}
	}
	for n := range history.Versions {
		if history.Versions[n].Version == history.Current {
			history.Versions[n].Status = DocumentVersionCurrent
		} else {
			history.Versions[n].Status = DocumentVersionHistorical
		}
	}
	// Keep the monotonic Next counter even when every version was deleted, so
	// a future version never reuses an identifier that may exist in audit logs.
	s.histories[key] = history
	if err := s.persistLocked(); err != nil {
		s.histories[key] = previous
		return err
	}
	return nil
}

func (s *VersionStore) DeleteDocument(ctx context.Context, documentID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := tenant.ScopeID(ctx, documentID)
	previous, exists := s.histories[key]
	delete(s.histories, key)
	if err := s.persistLocked(); err != nil {
		if exists {
			s.histories[key] = previous
		}
		return err
	}
	return nil
}

func (s *VersionStore) currentTime() time.Time {
	if s.now == nil {
		return time.Now().UTC()
	}
	return s.now().UTC()
}

func (s *VersionStore) persistLocked() error {
	if s.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(s.histories, "", "  ")
	if err != nil {
		return fmt.Errorf("knowledge: encode version store: %w", err)
	}
	return writeFileAtomic(s.path, data, 0o700, ".document-versions-*", "version store")
}

func findDocumentVersion(history documentHistory, versionID string) (DocumentVersion, bool) {
	for _, version := range history.Versions {
		if version.Version == versionID {
			return version, true
		}
	}
	return DocumentVersion{}, false
}

func cloneDocument(document Document) Document {
	document.Metadata = cloneMetadata(document.Metadata)
	document.Pages = append([]DocumentPage(nil), document.Pages...)
	return document
}

func cloneDocumentVersion(version DocumentVersion) DocumentVersion {
	version.Document = cloneDocument(version.Document)
	return version
}

func cloneDocumentVersions(versions []DocumentVersion) []DocumentVersion {
	cloned := make([]DocumentVersion, len(versions))
	for index := range versions {
		cloned[index] = cloneDocumentVersion(versions[index])
	}
	return cloned
}

func cloneDocumentHistory(history documentHistory) documentHistory {
	history.Versions = cloneDocumentVersions(history.Versions)
	return history
}
