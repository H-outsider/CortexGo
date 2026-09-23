package knowledge

import (
	"context"
	"errors"
	"testing"
)

type fakePGVector struct{ chunks []Chunk }

func (f *fakePGVector) Upsert(_ context.Context, _ string, chunks []Chunk, _ [][]float64) error {
	f.chunks = append([]Chunk(nil), chunks...)
	return nil
}
func (f *fakePGVector) Delete(_ context.Context, _ string, documentID string) error {
	remaining := f.chunks[:0]
	for _, chunk := range f.chunks {
		if chunk.DocumentID != documentID {
			remaining = append(remaining, chunk)
		}
	}
	f.chunks = remaining
	return nil
}
func (f *fakePGVector) Search(_ context.Context, _ string, _ []float64, _ int, _ MetadataFilter) ([]PGVectorHit, error) {
	hits := make([]PGVectorHit, len(f.chunks))
	for index, chunk := range f.chunks {
		hits[index] = PGVectorHit{ID: chunk.ID, DocumentID: chunk.DocumentID, Text: chunk.Text, Score: 1}
	}
	return hits, nil
}
func (f *fakePGVector) Count(context.Context, string) (int, error) { return len(f.chunks), nil }

func TestPGVectorStoreValidatesMetadataBeforeClientCalls(t *testing.T) {
	client := &fakePGVector{}
	store, err := NewPGVectorStore(client, "documents", VectorIndexMetadata{EmbeddingModel: "embed-v1", Dimension: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ConfigureEmbeddingModel("embed-v2"); !errors.Is(err, ErrEmbeddingModelMismatch) {
		t.Fatalf("model mismatch error=%v", err)
	}
	chunk := Chunk{ID: "doc:0", DocumentID: "doc", Text: "text"}
	if err := store.Upsert(context.Background(), []Chunk{chunk}, [][]float64{{1, 0, 0}}); !errors.Is(err, ErrVectorDimensionMismatch) {
		t.Fatalf("dimension mismatch error=%v", err)
	}
	if len(client.chunks) != 0 {
		t.Fatal("invalid vector reached pgvector client")
	}
	if err := store.Upsert(context.Background(), []Chunk{chunk}, [][]float64{{1, 0}}); err != nil {
		t.Fatal(err)
	}
	if store.Count(context.Background()) != 1 {
		t.Fatal("valid vector was not written")
	}
}

func TestProductionVectorStoreRejectsModelSwitchDuringHybridConstruction(t *testing.T) {
	store, err := NewPGVectorStore(&fakePGVector{}, "documents", VectorIndexMetadata{EmbeddingModel: "embed-v1", Dimension: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewHybridIndexWithVectorDatabase(namedEmbedder{name: "embed-v2", dimension: 2}, store, .5); !errors.Is(err, ErrEmbeddingModelMismatch) {
		t.Fatalf("hybrid construction model mismatch error=%v", err)
	}
}
