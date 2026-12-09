package knowledge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/cortexgo/cortexgo/internal/tenant"
)

type FileVectorIndex struct {
	mu       sync.RWMutex
	path     string
	entries  map[string]vectorEntry
	metadata VectorIndexMetadata
	now      func() time.Time
}

type persistedVectorEntry struct {
	Chunk  Chunk     `json:"chunk"`
	Vector []float64 `json:"vector"`
}

type persistedVectorIndex struct {
	Metadata VectorIndexMetadata             `json:"metadata"`
	Entries  map[string]persistedVectorEntry `json:"entries"`
}

func OpenFileVectorIndex(path string) (*FileVectorIndex, error) {
	if path == "" {
		return nil, fmt.Errorf("knowledge: vector index path is required")
	}
	index := &FileVectorIndex{path: path, entries: make(map[string]vectorEntry), now: time.Now}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return index, nil
	}
	if err != nil {
		return nil, fmt.Errorf("knowledge: read vector index: %w", err)
	}
	var envelope persistedVectorIndex
	if err := json.Unmarshal(data, &envelope); err == nil && envelope.Entries != nil {
		index.metadata = envelope.Metadata
		if err := index.loadEntries(envelope.Entries); err != nil {
			return nil, err
		}
		return index, nil
	}
	// Backward compatibility: the original format was a bare entry map.
	var legacy map[string]persistedVectorEntry
	if err := json.Unmarshal(data, &legacy); err != nil {
		return nil, fmt.Errorf("knowledge: decode vector index: %w", err)
	}
	if err := index.loadEntries(legacy); err != nil {
		return nil, err
	}
	return index, nil
}

func (i *FileVectorIndex) loadEntries(stored map[string]persistedVectorEntry) error {
	vectors := make([][]float64, 0, len(stored))
	for id, entry := range stored {
		if entry.Chunk.ID == "" {
			return fmt.Errorf("knowledge: invalid persisted entry %q", id)
		}
		vectors = append(vectors, entry.Vector)
	}
	dimension, err := validateVectorBatch(vectors, i.metadata.Dimension)
	if err != nil {
		return fmt.Errorf("knowledge: invalid persisted index: %w", err)
	}
	now := i.currentTime()
	if i.metadata.FormatVersion == 0 {
		i.metadata.FormatVersion = 1
		i.metadata.CreatedAt = now
		i.metadata.UpdatedAt = now
	}
	if i.metadata.CreatedAt.IsZero() {
		i.metadata.CreatedAt = now
	}
	if i.metadata.UpdatedAt.IsZero() {
		i.metadata.UpdatedAt = i.metadata.CreatedAt
	}
	i.metadata.Dimension = dimension
	for id, entry := range stored {
		i.entries[id] = vectorEntry{chunk: cloneChunk(entry.Chunk), vector: append([]float64(nil), entry.Vector...)}
	}
	return nil
}

func (i *FileVectorIndex) Upsert(ctx context.Context, chunks []Chunk, vectors [][]float64) error {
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
	previousMetadata := i.metadata
	previousEntries := make(map[string]vectorEntry, len(chunks))
	newEntryIDs := make(map[string]struct{}, len(chunks))
	for n, chunk := range chunks {
		chunk = scopeChunk(ctx, chunk)
		if _, recorded := previousEntries[chunk.ID]; !recorded {
			if _, recorded = newEntryIDs[chunk.ID]; !recorded {
				if previous, exists := i.entries[chunk.ID]; exists {
					previousEntries[chunk.ID] = previous
				} else {
					newEntryIDs[chunk.ID] = struct{}{}
				}
			}
		}
		i.entries[chunk.ID] = vectorEntry{chunk: cloneChunk(chunk), vector: append([]float64(nil), vectors[n]...)}
	}
	i.initializeMetadataLocked(dimension)
	if err := i.persistLocked(); err != nil {
		i.metadata = previousMetadata
		for id, entry := range previousEntries {
			i.entries[id] = entry
		}
		for id := range newEntryIDs {
			delete(i.entries, id)
		}
		return err
	}
	return nil
}

func (i *FileVectorIndex) SearchVector(ctx context.Context, vector []float64, limit int) ([]VectorResult, error) {
	return i.SearchVectorWithFilter(ctx, vector, limit, nil)
}

func (i *FileVectorIndex) SearchVectorWithFilter(ctx context.Context, vector []float64, limit int, filter MetadataFilter) ([]VectorResult, error) {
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
	results := make([]VectorResult, 0, len(i.entries))
	for _, entry := range i.entries {
		if entry.chunk.TenantID != tenant.ID(ctx) {
			continue
		}
		if !matchesMetadata(entry.chunk.Metadata, filter) {
			continue
		}
		chunk := cloneChunk(entry.chunk)
		results = append(results, VectorResult{Chunk: chunk, Citation: CitationForChunk(chunk), Score: cosine(vector, entry.vector)})
	}
	i.mu.RUnlock()
	sort.Slice(results, func(a, b int) bool { return results[a].Score > results[b].Score })
	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

func (i *FileVectorIndex) VectorMetadata() VectorIndexMetadata {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.metadata
}

func (i *FileVectorIndex) ConfigureEmbeddingModel(model string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if err := validateEmbeddingModel(i.metadata.EmbeddingModel, model); err != nil {
		return err
	}
	if model == "" || i.metadata.EmbeddingModel == model {
		return nil
	}
	previous := i.metadata
	i.metadata.EmbeddingModel = model
	i.initializeMetadataLocked(i.metadata.Dimension)
	if err := i.persistLocked(); err != nil {
		i.metadata = previous
		return err
	}
	return nil
}

func (i *FileVectorIndex) initializeMetadataLocked(dimension int) {
	now := i.currentTime()
	if i.metadata.FormatVersion == 0 {
		i.metadata.FormatVersion = 1
		i.metadata.CreatedAt = now
	}
	if dimension > 0 {
		i.metadata.Dimension = dimension
	}
	i.metadata.UpdatedAt = now
}

func (i *FileVectorIndex) currentTime() time.Time {
	if i.now == nil {
		return time.Now().UTC()
	}
	return i.now().UTC()
}

func (i *FileVectorIndex) Count(_ ...context.Context) int {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return len(i.entries)
}

// OpenVectorDatabase opens the built-in persistent vector database.
func OpenVectorDatabase(path string) (*FileVectorIndex, error) { return OpenFileVectorIndex(path) }

func (i *FileVectorIndex) RemoveDocument(ctx context.Context, documentID string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	scopedID := tenant.ScopeID(ctx, documentID)
	removed := make(map[string]vectorEntry)
	for id, entry := range i.entries {
		if entry.chunk.DocumentID == scopedID {
			removed[id] = entry
			delete(i.entries, id)
		}
	}
	if len(removed) == 0 {
		return nil
	}
	if err := i.persistLocked(); err != nil {
		for id, entry := range removed {
			i.entries[id] = entry
		}
		return err
	}
	return nil
}

func (i *FileVectorIndex) Chunks() []Chunk {
	i.mu.RLock()
	defer i.mu.RUnlock()
	chunks := make([]Chunk, 0, len(i.entries))
	for _, entry := range i.entries {
		chunks = append(chunks, cloneChunk(entry.chunk))
	}
	return chunks
}

func (i *FileVectorIndex) persistLocked() error {
	stored := make(map[string]persistedVectorEntry, len(i.entries))
	for id, entry := range i.entries {
		stored[id] = persistedVectorEntry{Chunk: cloneChunk(entry.chunk), Vector: entry.vector}
	}
	data, err := json.MarshalIndent(persistedVectorIndex{Metadata: i.metadata, Entries: stored}, "", "  ")
	if err != nil {
		return fmt.Errorf("knowledge: encode vector index: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(i.path), 0o755); err != nil {
		return fmt.Errorf("knowledge: create vector index directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(i.path), ".vector-index-*")
	if err != nil {
		return fmt.Errorf("knowledge: create vector index temp: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("knowledge: write vector index: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("knowledge: sync vector index: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("knowledge: close vector index: %w", err)
	}
	if err := os.Rename(tmpName, i.path); err != nil {
		return fmt.Errorf("knowledge: commit vector index: %w", err)
	}
	if directory, err := os.Open(filepath.Dir(i.path)); err == nil {
		_ = directory.Sync()
		_ = directory.Close()
	}
	return nil
}

func NewPersistentHybridIndex(path string, embedder EmbeddingModel, alpha float64, options ...HybridOption) (*HybridIndex, error) {
	vector, err := OpenFileVectorIndex(path)
	if err != nil {
		return nil, err
	}
	hybrid, err := newHybridIndex(embedder, vector, alpha, options...)
	if err != nil {
		return nil, err
	}
	for _, chunk := range vector.Chunks() {
		if err := hybrid.lexical.addChunk(chunk); err != nil {
			return nil, err
		}
	}
	return hybrid, nil
}

// NewPersistentVersionedHybridIndex opens a persistent hybrid search index and
// a persistent document-version catalog. Rollbacks update both lexical and
// vector search to the selected version.
func NewPersistentVersionedHybridIndex(indexPath, versionsPath string, embedder EmbeddingModel, alpha float64, options ...HybridOption) (*VersionedIndex, error) {
	index, err := NewPersistentHybridIndex(indexPath, embedder, alpha, options...)
	if err != nil {
		return nil, err
	}
	versions, err := OpenVersionStore(versionsPath)
	if err != nil {
		return nil, err
	}
	return NewVersionedIndex(index, versions)
}
