package knowledge

import (
	"context"
	"fmt"
	"sync"
	"time"
)

type MilvusHit struct {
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
type MilvusClient interface {
	Upsert(context.Context, string, []Chunk, [][]float64) error
	Delete(context.Context, string, string) error
	Search(context.Context, string, []float64, int, MetadataFilter) ([]MilvusHit, error)
	Count(context.Context, string) (int, error)
}

// MilvusVectorStore adapts a Milvus SDK client to the repository's VectorDatabase contract.
type MilvusVectorStore struct {
	client     MilvusClient
	collection string
	mu         sync.RWMutex
	metadata   VectorIndexMetadata
	now        func() time.Time
}

func NewMilvusVectorStore(client MilvusClient, collection string, metadata ...VectorIndexMetadata) (*MilvusVectorStore, error) {
	if client == nil || collection == "" {
		return nil, fmt.Errorf("knowledge: milvus client and collection are required")
	}
	store := &MilvusVectorStore{client: client, collection: collection, now: time.Now}
	if len(metadata) > 0 {
		store.metadata = metadata[0]
	}
	return store, nil
}
func (s *MilvusVectorStore) Upsert(ctx context.Context, chunks []Chunk, vectors [][]float64) error {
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
	if err := s.client.Upsert(ctx, s.collection, chunks, vectors); err != nil {
		s.metadata = previous
		return err
	}
	return nil
}
func (s *MilvusVectorStore) SearchVector(ctx context.Context, vector []float64, limit int) ([]VectorResult, error) {
	return s.SearchVectorWithFilter(ctx, vector, limit, nil)
}
func (s *MilvusVectorStore) SearchVectorWithFilter(ctx context.Context, vector []float64, limit int, filter MetadataFilter) ([]VectorResult, error) {
	if len(vector) == 0 || norm(vector) == 0 {
		return nil, fmt.Errorf("knowledge: query vector is empty or zero")
	}
	s.mu.RLock()
	dimension := s.metadata.Dimension
	s.mu.RUnlock()
	if dimension > 0 && len(vector) != dimension {
		return nil, &VectorDimensionError{Expected: dimension, Actual: len(vector), Index: -1}
	}
	hits, err := s.client.Search(ctx, s.collection, vector, limit, filter)
	if err != nil {
		return nil, err
	}
	out := make([]VectorResult, len(hits))
	for i, h := range hits {
		chunk := Chunk{
			ID: h.ID, DocumentID: h.DocumentID, TenantID: h.TenantID, Text: h.Text, Title: h.Title,
			Source: h.Source, Page: h.Page, Ordinal: h.Ordinal, Metadata: cloneMetadata(h.Metadata),
		}
		out[i] = VectorResult{Chunk: chunk, Citation: CitationForChunk(chunk), Score: h.Score}
	}
	return out, nil
}

func (s *MilvusVectorStore) VectorMetadata() VectorIndexMetadata {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.metadata
}

func (s *MilvusVectorStore) ConfigureEmbeddingModel(model string) error {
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

func (s *MilvusVectorStore) initializeMetadataLocked(dimension int) {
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
func (s *MilvusVectorStore) RemoveDocument(ctx context.Context, documentID string) error {
	return s.client.Delete(ctx, s.collection, documentID)
}
func (s *MilvusVectorStore) Count(contexts ...context.Context) int {
	ctx := context.Background()
	if len(contexts) > 0 && contexts[0] != nil {
		ctx = contexts[0]
	}
	n, err := s.client.Count(ctx, s.collection)
	if err != nil {
		return 0
	}
	return n
}

var _ VectorDatabase = (*MilvusVectorStore)(nil)
var _ VectorMetadataIndex = (*MilvusVectorStore)(nil)
