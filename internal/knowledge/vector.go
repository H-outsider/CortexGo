package knowledge

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/cortexgo/cortexgo/internal/tenant"
)

// EmbeddingModel converts text into vectors. Implementations can wrap any model provider.
type EmbeddingModel interface {
	Embed(ctx context.Context, texts []string) ([][]float64, error)
}

// EmbeddingModelDescriptor lets providers expose the exact model identifier
// used to build vectors. Providers with configurable models should implement
// this interface so same-dimension model switches are also rejected.
type EmbeddingModelDescriptor interface {
	EmbeddingModelName() string
}

type VectorIndexMetadata struct {
	FormatVersion  int       `json:"format_version"`
	EmbeddingModel string    `json:"embedding_model,omitempty"`
	Dimension      int       `json:"dimension"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type VectorMetadataIndex interface {
	VectorMetadata() VectorIndexMetadata
	ConfigureEmbeddingModel(string) error
}

var (
	ErrVectorDimensionMismatch = errors.New("knowledge: vector dimension mismatch")
	ErrEmbeddingModelMismatch  = errors.New("knowledge: embedding model mismatch")
)

type VectorDimensionError struct {
	Expected int
	Actual   int
	Index    int
}

func (e *VectorDimensionError) Error() string {
	return fmt.Sprintf("knowledge: vector dimension mismatch at index %d: expected %d, got %d", e.Index, e.Expected, e.Actual)
}

func (e *VectorDimensionError) Unwrap() error { return ErrVectorDimensionMismatch }

type EmbeddingModelError struct {
	Expected string
	Actual   string
}

func (e *EmbeddingModelError) Error() string {
	return fmt.Sprintf("knowledge: embedding model mismatch: expected %q, got %q", e.Expected, e.Actual)
}

func (e *EmbeddingModelError) Unwrap() error { return ErrEmbeddingModelMismatch }

type VectorResult struct {
	Chunk    Chunk
	Citation Citation
	Score    float64
}

type VectorIndex interface {
	Upsert(ctx context.Context, chunks []Chunk, vectors [][]float64) error
	SearchVector(ctx context.Context, vector []float64, limit int) ([]VectorResult, error)
}

// VectorDatabase is the dedicated vector-storage contract used by retrieval layers.
// Implementations may persist vectors and provide metadata-filtered nearest-neighbor search.
type VectorDatabase interface {
	VectorIndex
	SearchVectorWithFilter(ctx context.Context, vector []float64, limit int, filter MetadataFilter) ([]VectorResult, error)
	RemoveDocument(ctx context.Context, documentID string) error
	Count(ctx ...context.Context) int
}

type InMemoryVectorIndex struct {
	mu       sync.RWMutex
	entries  map[string]vectorEntry
	metadata VectorIndexMetadata
	now      func() time.Time
}

type vectorEntry struct {
	chunk  Chunk
	vector []float64
	norm   float64
}

// newVectorEntry copies chunk and vector and caches the vector norm so
// searches compute only one dot product per entry.
func newVectorEntry(chunk Chunk, vector []float64) vectorEntry {
	vector = append([]float64(nil), vector...)
	return vectorEntry{chunk: cloneChunk(chunk), vector: vector, norm: norm(vector)}
}

// searchVectorEntries ranks the entries visible to the tenant in ctx by
// cosine similarity. Callers must hold the lock protecting entries and must
// have validated the query dimension.
func searchVectorEntries(ctx context.Context, entries map[string]vectorEntry, query []float64, limit int, filter MetadataFilter) []VectorResult {
	tenantID := tenant.ID(ctx)
	queryNorm := norm(query)
	scored := make([]scoredItem[struct{}], 0, len(entries))
	for _, entry := range entries {
		if entry.chunk.TenantID != tenantID || !matchesMetadata(entry.chunk.Metadata, filter) {
			continue
		}
		var score float64
		if queryNorm != 0 && entry.norm != 0 {
			score = dot(query, entry.vector) / (queryNorm * entry.norm)
		}
		scored = append(scored, scoredItem[struct{}]{score: score, id: entry.chunk.ID})
	}
	scored = topScored(scored, limit)
	results := make([]VectorResult, len(scored))
	for n, item := range scored {
		chunk := cloneChunk(entries[item.id].chunk)
		results[n] = VectorResult{Chunk: chunk, Citation: CitationForChunk(chunk), Score: item.score}
	}
	return results
}

func NewInMemoryVectorIndex() *InMemoryVectorIndex {
	return &InMemoryVectorIndex{entries: make(map[string]vectorEntry), now: time.Now}
}

func (i *InMemoryVectorIndex) Upsert(ctx context.Context, chunks []Chunk, vectors [][]float64) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if len(chunks) != len(vectors) {
		return fmt.Errorf("knowledge: chunks and vectors length mismatch")
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	dimension, err := validateVectorBatch(vectors, i.metadata.Dimension)
	if err != nil {
		return err
	}
	i.initializeMetadataLocked(dimension)
	for n, chunk := range chunks {
		chunk = scopeChunk(ctx, chunk)
		i.entries[chunk.ID] = newVectorEntry(chunk, vectors[n])
	}
	return nil
}

func (i *InMemoryVectorIndex) SearchVector(ctx context.Context, vector []float64, limit int) ([]VectorResult, error) {
	return i.SearchVectorWithFilter(ctx, vector, limit, nil)
}

func (i *InMemoryVectorIndex) SearchVectorWithFilter(ctx context.Context, vector []float64, limit int, filter MetadataFilter) ([]VectorResult, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	if len(vector) == 0 || norm(vector) == 0 {
		return nil, fmt.Errorf("knowledge: query vector is empty or zero")
	}
	if limit <= 0 {
		limit = 10
	}
	i.mu.RLock()
	if i.metadata.Dimension > 0 && len(vector) != i.metadata.Dimension {
		expected := i.metadata.Dimension
		i.mu.RUnlock()
		return nil, &VectorDimensionError{Expected: expected, Actual: len(vector), Index: -1}
	}
	results := searchVectorEntries(ctx, i.entries, vector, limit, filter)
	i.mu.RUnlock()
	return results, nil
}

func (i *InMemoryVectorIndex) VectorMetadata() VectorIndexMetadata {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.metadata
}

func (i *InMemoryVectorIndex) ConfigureEmbeddingModel(model string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	_, err := configureEmbeddingModel(&i.metadata, i.now, model)
	return err
}

func (i *InMemoryVectorIndex) initializeMetadataLocked(dimension int) {
	touchVectorMetadata(&i.metadata, i.now, dimension)
}

func (i *InMemoryVectorIndex) RemoveDocument(ctx context.Context, documentID string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	for id, entry := range i.entries {
		if entry.chunk.DocumentID == tenant.ScopeID(ctx, documentID) {
			delete(i.entries, id)
		}
	}
	return nil
}

func (i *InMemoryVectorIndex) Count(_ ...context.Context) int {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return len(i.entries)
}

// touchVectorMetadata stamps metadata after a write: it initializes the
// format version and creation time on first use, records the dimension once
// known, and bumps UpdatedAt.
func touchVectorMetadata(metadata *VectorIndexMetadata, clock func() time.Time, dimension int) {
	now := time.Now().UTC()
	if clock != nil {
		now = clock().UTC()
	}
	if metadata.FormatVersion == 0 {
		metadata.FormatVersion = 1
		metadata.CreatedAt = now
	}
	if dimension > 0 {
		metadata.Dimension = dimension
	}
	metadata.UpdatedAt = now
}

// configureEmbeddingModel records model on first use and rejects a different
// model afterwards. It reports whether metadata changed.
func configureEmbeddingModel(metadata *VectorIndexMetadata, clock func() time.Time, model string) (bool, error) {
	if err := validateEmbeddingModel(metadata.EmbeddingModel, model); err != nil {
		return false, err
	}
	if model == "" || metadata.EmbeddingModel != "" {
		return false, nil
	}
	metadata.EmbeddingModel = model
	touchVectorMetadata(metadata, clock, metadata.Dimension)
	return true, nil
}

func validateEmbeddingModel(expected, actual string) error {
	if expected != "" && actual != "" && expected != actual {
		return &EmbeddingModelError{Expected: expected, Actual: actual}
	}
	return nil
}

func validateVectorBatch(vectors [][]float64, expectedDimension int) (int, error) {
	dimension := expectedDimension
	for index, vector := range vectors {
		if len(vector) == 0 || norm(vector) == 0 {
			return 0, fmt.Errorf("knowledge: vector %d is empty or zero", index)
		}
		if dimension == 0 {
			dimension = len(vector)
		}
		if len(vector) != dimension {
			return 0, &VectorDimensionError{Expected: dimension, Actual: len(vector), Index: index}
		}
	}
	return dimension, nil
}

func norm(vector []float64) float64 {
	var sum float64
	for _, value := range vector {
		sum += value * value
	}
	return math.Sqrt(sum)
}

func dot(left, right []float64) float64 {
	right = right[:len(left)]
	var sum float64
	for n := range left {
		sum += left[n] * right[n]
	}
	return sum
}

func cosine(left, right []float64) float64 {
	leftNorm, rightNorm := norm(left), norm(right)
	if leftNorm == 0 || rightNorm == 0 {
		return 0
	}
	return dot(left, right) / (leftNorm * rightNorm)
}
