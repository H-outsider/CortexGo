package knowledge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
		i.entries[id] = newVectorEntry(entry.Chunk, entry.Vector)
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
		i.entries[chunk.ID] = newVectorEntry(chunk, vectors[n])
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
	results := searchVectorEntries(ctx, i.entries, vector, limit, filter)
	i.mu.RUnlock()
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
	previous := i.metadata
	changed, err := configureEmbeddingModel(&i.metadata, i.now, model)
	if err != nil || !changed {
		return err
	}
	if err := i.persistLocked(); err != nil {
		i.metadata = previous
		return err
	}
	return nil
}

func (i *FileVectorIndex) initializeMetadataLocked(dimension int) {
	touchVectorMetadata(&i.metadata, i.now, dimension)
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
	return writeFileAtomic(i.path, data, 0o755, ".vector-index-*", "vector index")
}

// writeFileAtomic replaces path with data via a synced 0600 temp file and a
// rename, so readers never observe a partially written file. label names the
// store in error messages.
func writeFileAtomic(path string, data []byte, dirPerm os.FileMode, tempPattern, label string) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, dirPerm); err != nil {
		return fmt.Errorf("knowledge: create %s directory: %w", label, err)
	}
	tmp, err := os.CreateTemp(directory, tempPattern)
	if err != nil {
		return fmt.Errorf("knowledge: create %s temp: %w", label, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("knowledge: write %s: %w", label, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("knowledge: sync %s: %w", label, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("knowledge: close %s: %w", label, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("knowledge: commit %s: %w", label, err)
	}
	if dir, err := os.Open(directory); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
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
