package knowledge

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type testEmbedder struct{}

func (testEmbedder) Embed(_ context.Context, texts []string) ([][]float64, error) {
	result := make([][]float64, len(texts))
	for n, text := range texts {
		if len(text) > 0 && text[0] == 'A' {
			result[n] = []float64{1, 0}
		} else {
			result[n] = []float64{0, 1}
		}
	}
	return result, nil
}

type namedEmbedder struct {
	name      string
	dimension int
}

type testReranker struct{}

func (testReranker) Rerank(_ context.Context, _ string, candidates []RerankCandidate) ([]float64, error) {
	scores := make([]float64, len(candidates))
	for index, candidate := range candidates {
		if candidate.Chunk.DocumentID == "b" {
			scores[index] = 10
		} else {
			scores[index] = 1
		}
	}
	return scores, nil
}

func (e namedEmbedder) EmbeddingModelName() string { return e.name }
func (e namedEmbedder) Embed(_ context.Context, texts []string) ([][]float64, error) {
	vectors := make([][]float64, len(texts))
	for index := range vectors {
		vectors[index] = make([]float64, e.dimension)
		vectors[index][0] = 1
	}
	return vectors, nil
}

func TestFileVectorIndexPersistsAcrossOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.json")
	index, err := OpenFileVectorIndex(path)
	if err != nil {
		t.Fatal(err)
	}
	chunk := Chunk{ID: "doc:0", DocumentID: "doc", Text: "persisted"}
	if err := index.Upsert(context.Background(), []Chunk{chunk}, [][]float64{{1, 0}}); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenFileVectorIndex(path)
	if err != nil {
		t.Fatal(err)
	}
	results, err := reopened.SearchVector(context.Background(), []float64{1, 0}, 1)
	if err != nil || len(results) != 1 || results[0].Chunk.Text != "persisted" {
		t.Fatalf("results=%#v err=%v", results, err)
	}
}

func TestVectorIndexesRejectDimensionMismatch(t *testing.T) {
	tests := []struct {
		name  string
		index VectorDatabase
	}{
		{name: "memory", index: NewInMemoryVectorIndex()},
	}
	file, err := OpenFileVectorIndex(filepath.Join(t.TempDir(), "vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	tests = append(tests, struct {
		name  string
		index VectorDatabase
	}{name: "file", index: file})
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			chunk := Chunk{ID: "doc:0", DocumentID: "doc", Text: "text"}
			if err := test.index.Upsert(ctx, []Chunk{chunk}, [][]float64{{1, 0}}); err != nil {
				t.Fatal(err)
			}
			if err := test.index.Upsert(ctx, []Chunk{{ID: "bad:0", DocumentID: "bad", Text: "bad"}}, [][]float64{{1, 0, 0}}); !errors.Is(err, ErrVectorDimensionMismatch) {
				t.Fatalf("upsert mismatch error=%v", err)
			}
			if _, err := test.index.SearchVector(ctx, []float64{1, 0, 0}, 5); !errors.Is(err, ErrVectorDimensionMismatch) {
				t.Fatalf("search mismatch error=%v", err)
			}
			if test.index.Count(ctx) != 1 {
				t.Fatalf("mismatched vector mutated index, count=%d", test.index.Count(ctx))
			}
		})
	}
}

func TestPersistentVectorMetadataRejectsEmbeddingModelSwitch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.json")
	index, err := NewPersistentHybridIndex(path, namedEmbedder{name: "embed-v1", dimension: 2}, .5)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.Add(context.Background(), Document{ID: "doc", Content: "content"}); err != nil {
		t.Fatal(err)
	}
	fileIndex := index.vector.(*FileVectorIndex)
	metadata := fileIndex.VectorMetadata()
	if metadata.EmbeddingModel != "embed-v1" || metadata.Dimension != 2 || metadata.FormatVersion != 1 || metadata.CreatedAt.IsZero() || metadata.UpdatedAt.IsZero() {
		t.Fatalf("metadata=%#v", metadata)
	}
	if _, err := NewPersistentHybridIndex(path, namedEmbedder{name: "embed-v2", dimension: 2}, .5); !errors.Is(err, ErrEmbeddingModelMismatch) {
		t.Fatalf("model switch error=%v", err)
	}
	reopened, err := NewPersistentHybridIndex(path, namedEmbedder{name: "embed-v1", dimension: 2}, .5)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.vector.(*FileVectorIndex).VectorMetadata(); got.EmbeddingModel != "embed-v1" || got.Dimension != 2 {
		t.Fatalf("reopened metadata=%#v", got)
	}
}

func TestFileVectorIndexRejectsInconsistentLegacyDimensions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.json")
	legacy := map[string]persistedVectorEntry{
		"a": {Chunk: Chunk{ID: "a", Text: "a"}, Vector: []float64{1, 0}},
		"b": {Chunk: Chunk{ID: "b", Text: "b"}, Vector: []float64{1, 0, 0}},
	}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileVectorIndex(path); !errors.Is(err, ErrVectorDimensionMismatch) {
		t.Fatalf("legacy open error=%v", err)
	}
}

func TestFileVectorIndexRollsBackFailedPersistence(t *testing.T) {
	root := t.TempDir()
	parentFile := filepath.Join(root, "not-a-directory")
	index, err := OpenFileVectorIndex(filepath.Join(parentFile, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(parentFile, []byte("occupied"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = index.Upsert(context.Background(), []Chunk{{ID: "doc:0", DocumentID: "doc", Text: "text"}}, [][]float64{{1, 0}})
	if err == nil {
		t.Fatal("expected persistence error")
	}
	if index.Count() != 0 || index.VectorMetadata().Dimension != 0 {
		t.Fatalf("failed write changed in-memory state: count=%d metadata=%#v", index.Count(), index.VectorMetadata())
	}
}

func TestInMemoryVectorIndexSearchesByCosine(t *testing.T) {
	index := NewInMemoryVectorIndex()
	chunks := []Chunk{{ID: "a", Text: "A"}, {ID: "b", Text: "B"}}
	if err := index.Upsert(context.Background(), chunks, [][]float64{{1, 0}, {0, 1}}); err != nil {
		t.Fatal(err)
	}
	results, err := index.SearchVector(context.Background(), []float64{0.9, 0.1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Chunk.ID != "a" {
		t.Fatalf("unexpected vector results: %#v", results)
	}
}

func TestVectorDatabaseFiltersAndRemovesDocuments(t *testing.T) {
	db := NewInMemoryVectorIndex()
	ctx := context.Background()
	chunks := []Chunk{{ID: "a:0", DocumentID: "a", Text: "a", Metadata: map[string]string{"tenant": "one"}}, {ID: "b:0", DocumentID: "b", Text: "b", Metadata: map[string]string{"tenant": "two"}}}
	if err := db.Upsert(ctx, chunks, [][]float64{{1, 0}, {1, 0}}); err != nil {
		t.Fatal(err)
	}
	got, err := db.SearchVectorWithFilter(ctx, []float64{1, 0}, 10, MetadataFilter{"tenant": "one"})
	if err != nil || len(got) != 1 {
		t.Fatalf("got=%#v err=%v", got, err)
	}
	if db.Count(ctx) != 2 {
		t.Fatal("unexpected count")
	}
	if err := db.RemoveDocument(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if db.Count(ctx) != 1 {
		t.Fatal("document was not removed")
	}
}

func TestHybridIndexCombinesLexicalAndVectorSearch(t *testing.T) {
	index, err := NewHybridIndex(testEmbedder{}, 0.5)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.Add(context.Background(), Document{ID: "a", Content: "Apple service"}); err != nil {
		t.Fatal(err)
	}
	if err := index.Add(context.Background(), Document{ID: "b", Content: "Banana service"}); err != nil {
		t.Fatal(err)
	}
	results, err := index.Search(context.Background(), "Apple", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 || results[0].Chunk.DocumentID != "a" {
		t.Fatalf("unexpected hybrid results: %#v", results)
	}
}

func TestHybridIndexExposesComponentScoresAndReranks(t *testing.T) {
	index, err := NewHybridIndex(testEmbedder{}, 0.5, WithReranker(testReranker{}))
	if err != nil {
		t.Fatal(err)
	}
	if err := index.Add(context.Background(), Document{ID: "a", Content: "Apple service"}); err != nil {
		t.Fatal(err)
	}
	if err := index.Add(context.Background(), Document{ID: "b", Content: "Banana service"}); err != nil {
		t.Fatal(err)
	}
	results, err := index.Search(context.Background(), "Apple", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 || results[0].Chunk.DocumentID != "b" || results[0].RerankScore != 10 || results[0].Score != 10 {
		t.Fatalf("reranked results=%#v", results)
	}
	if results[1].LexicalScore <= 0 || results[1].VectorScore <= 0 || results[1].RerankScore != 1 {
		t.Fatalf("component scores unavailable: %#v", results[1])
	}
}
