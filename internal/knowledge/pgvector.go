package knowledge

import (
	"context"
	"fmt"
	"sync"
	"time"
)

type PGVectorHit struct {
	ID         string
	DocumentID string
	TenantID   string
	Text       string
	Title      string
	Source     string
	Page       int
	Ordinal    int
	Metadata   map[string]string
	Score      float64
}

// PGVectorClient is the small driver contract required from a pgx/database
// adapter. The implementation owns SQL schema creation and vector operators.
type PGVectorClient interface {
	Upsert(context.Context, string, []Chunk, [][]float64) error
	Delete(context.Context, string, string) error
	Search(context.Context, string, []float64, int, MetadataFilter) ([]PGVectorHit, error)
	Count(context.Context, string) (int, error)
}

// PGVectorStore adapts a PostgreSQL pgvector implementation to VectorDatabase.
// Metadata can be loaded from the application's index catalog and supplied to
// the constructor so model and dimension checks happen before any SQL call.
type PGVectorStore struct {
	client    PGVectorClient
	namespace string
	mu        sync.RWMutex
	metadata  VectorIndexMetadata
	now       func() time.Time
}

func NewPGVectorStore(client PGVectorClient, namespace string, metadata ...VectorIndexMetadata) (*PGVectorStore, error) {
	if client == nil || namespace == "" {
		return nil, fmt.Errorf("knowledge: pgvector client and namespace are required")
	}
	store := &PGVectorStore{client: client, namespace: namespace, now: time.Now}
	if len(metadata) > 0 {
		store.metadata = metadata[0]
	}
	return store, nil
}

func (s *PGVectorStore) Upsert(ctx context.Context, chunks []Chunk, vectors [][]float64) error {
	if len(chunks) != len(vectors) {
		return fmt.Errorf("knowledge: chunks and vectors length mismatch")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	dimension, err := validateVectorBatch(vectors, s.metadata.Dimension)
	if err != nil {
		return err
	}
	previous := s.metadata
	s.initializeMetadataLocked(dimension)
	if err := s.client.Upsert(ctx, s.namespace, chunks, vectors); err != nil {
		s.metadata = previous
		return err
	}
	return nil
}

func (s *PGVectorStore) SearchVector(ctx context.Context, vector []float64, limit int) ([]VectorResult, error) {
	return s.SearchVectorWithFilter(ctx, vector, limit, nil)
}

func (s *PGVectorStore) SearchVectorWithFilter(ctx context.Context, vector []float64, limit int, filter MetadataFilter) ([]VectorResult, error) {
	if len(vector) == 0 || norm(vector) == 0 {
		return nil, fmt.Errorf("knowledge: query vector is empty or zero")
	}
	s.mu.RLock()
	dimension := s.metadata.Dimension
	s.mu.RUnlock()
	if dimension > 0 && len(vector) != dimension {
		return nil, &VectorDimensionError{Expected: dimension, Actual: len(vector), Index: -1}
	}
	hits, err := s.client.Search(ctx, s.namespace, vector, limit, filter)
	if err != nil {
		return nil, err
	}
	results := make([]VectorResult, len(hits))
	for index, hit := range hits {
		chunk := Chunk{
			ID: hit.ID, DocumentID: hit.DocumentID, TenantID: hit.TenantID,
			Text: hit.Text, Title: hit.Title, Source: hit.Source, Page: hit.Page,
			Ordinal: hit.Ordinal, Metadata: cloneMetadata(hit.Metadata),
		}
		results[index] = VectorResult{Chunk: chunk, Citation: CitationForChunk(chunk), Score: hit.Score}
	}
	return results, nil
}

func (s *PGVectorStore) RemoveDocument(ctx context.Context, documentID string) error {
	return s.client.Delete(ctx, s.namespace, documentID)
}

func (s *PGVectorStore) Count(contexts ...context.Context) int {
	ctx := context.Background()
	if len(contexts) > 0 && contexts[0] != nil {
		ctx = contexts[0]
	}
	count, err := s.client.Count(ctx, s.namespace)
	if err != nil {
		return 0
	}
	return count
}

func (s *PGVectorStore) VectorMetadata() VectorIndexMetadata {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.metadata
}

func (s *PGVectorStore) ConfigureEmbeddingModel(model string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validateEmbeddingModel(s.metadata.EmbeddingModel, model); err != nil {
		return err
	}
	if model != "" && s.metadata.EmbeddingModel == "" {
		s.metadata.EmbeddingModel = model
		s.initializeMetadataLocked(s.metadata.Dimension)
	}
	return nil
}

func (s *PGVectorStore) initializeMetadataLocked(dimension int) {
	now := time.Now().UTC()
	if s.now != nil {
		now = s.now().UTC()
	}
	if s.metadata.FormatVersion == 0 {
		s.metadata.FormatVersion = 1
		s.metadata.CreatedAt = now
	}
	if dimension > 0 {
		s.metadata.Dimension = dimension
	}
	s.metadata.UpdatedAt = now
}

var _ VectorDatabase = (*PGVectorStore)(nil)
var _ VectorMetadataIndex = (*PGVectorStore)(nil)
