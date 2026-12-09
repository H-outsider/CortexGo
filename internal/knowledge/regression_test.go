package knowledge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cortexgo/cortexgo/internal/tenant"
)

// A sentence boundary close to the start of a window used to make the next
// window start before the previous one (end - overlap < start), which either
// looped forever or sliced with a negative index.
func TestSplitDocumentLargeOverlapAlwaysMakesProgress(t *testing.T) {
	content := strings.Repeat("a", 29) + " " + strings.Repeat("b", 200)
	chunks, err := SplitDocument(Document{ID: "doc", Content: content}, ChunkOptions{MaxCharacters: 100, Overlap: 90})
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) == 0 || len(chunks) > len(content) {
		t.Fatalf("chunks=%d", len(chunks))
	}
	if last := chunks[len(chunks)-1].Text; !strings.HasSuffix(content, last) {
		t.Fatalf("last chunk does not reach end of document: %q", last)
	}
}

// Boundary detection used to search only (start+end/4, end], which is empty
// once start >= 3*MaxCharacters, so later chunks were cut mid-word.
func TestSplitDocumentKeepsWordBoundariesDeepIntoDocument(t *testing.T) {
	content := strings.TrimSpace(strings.Repeat("words ", 400))
	chunks, err := SplitDocument(Document{ID: "doc", Content: content}, ChunkOptions{MaxCharacters: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, chunk := range chunks {
		for _, field := range strings.Fields(chunk.Text) {
			if field != "words" {
				t.Fatalf("chunk %d split a word: %q", chunk.Ordinal, field)
			}
		}
	}
}

func TestFileLoaderKeepsNumericSlideAndSheetOrder(t *testing.T) {
	dir := t.TempDir()
	slides := map[string]string{}
	sheets := map[string]string{}
	var wantSlides, wantSheets []string
	for n := 1; n <= 11; n++ {
		slides[fmt.Sprintf("ppt/slides/slide%d.xml", n)] = fmt.Sprintf(`<p:sld xmlns:p="p" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><a:t>slide%d</a:t></p:sld>`, n)
		sheets[fmt.Sprintf("xl/worksheets/sheet%d.xml", n)] = fmt.Sprintf(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row><c t="inlineStr"><is><t>sheet%d</t></is></c></row></sheetData></worksheet>`, n)
		wantSlides = append(wantSlides, fmt.Sprintf("slide%d", n))
		wantSheets = append(wantSheets, fmt.Sprintf("sheet%d", n))
	}
	pptx := filepath.Join(dir, "deck.pptx")
	writeZip(t, pptx, slides)
	document, err := fileLoaderFor(pptx).Load(pptx)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(document.Content); strings.Join(got, ",") != strings.Join(wantSlides, ",") {
		t.Fatalf("slide order=%v", got)
	}
	xlsx := filepath.Join(dir, "book.xlsx")
	writeZip(t, xlsx, sheets)
	document, err = fileLoaderFor(xlsx).Load(xlsx)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(document.Content); strings.Join(got, ",") != strings.Join(wantSheets, ",") {
		t.Fatalf("sheet order=%v", got)
	}
}

// An importer wrapping a VersionedIndex around a non-hybrid index used to
// hold the VersionedIndex mutex and then call back into VersionedIndex
// methods that take the same mutex, deadlocking the import goroutine.
func TestAsyncImporterWithVersionedLexicalIndexCompletes(t *testing.T) {
	versioned, err := NewVersionedIndex(NewInMemoryIndex(), nil)
	if err != nil {
		t.Fatal(err)
	}
	importer := NewAsyncImporter(staticLoader{Document{ID: "doc", Content: "versioned lexical content"}}, versioned, nil)
	jobID, err := importer.Submit(context.Background(), "doc.txt")
	if err != nil {
		t.Fatal(err)
	}
	progress := waitForImport(t, importer, jobID)
	if progress.Status != ImportStatusCompleted {
		t.Fatalf("progress=%#v", progress)
	}
	if versions := versioned.Versions(context.Background(), "doc"); len(versions) != 1 {
		t.Fatalf("versions=%#v", versions)
	}
	if results, err := versioned.Search(context.Background(), "lexical", 5); err != nil || len(results) != 1 {
		t.Fatalf("results=%#v err=%v", results, err)
	}
}

func TestAsyncImporterJobIDsAreUnique(t *testing.T) {
	importer := NewAsyncImporter(staticLoader{Document{ID: "doc", Content: "content"}}, NewInMemoryIndex(), nil, WithImportJobRetention(DefaultImportJobRetention, 5000))
	seen := make(map[string]struct{})
	for n := 0; n < 2000; n++ {
		id, err := importer.Submit(context.Background(), "doc.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, duplicate := seen[id]; duplicate {
			t.Fatalf("duplicate job ID %q after %d submissions", id, n)
		}
		seen[id] = struct{}{}
	}
	for id := range seen {
		waitForImport(t, importer, id)
	}
}

type failingAfterEmbedder struct {
	mu    sync.Mutex
	calls int
	okFor int
}

func (e *failingAfterEmbedder) Embed(_ context.Context, texts []string) ([][]float64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	if e.calls > e.okFor {
		return nil, errors.New("embedding unavailable")
	}
	vectors := make([][]float64, len(texts))
	for n := range vectors {
		vectors[n] = []float64{1, 0}
	}
	return vectors, nil
}

// HybridIndex.Add used to remove the existing document before embedding the
// replacement, so an embedding failure silently deleted the previous content.
func TestHybridIndexFailedReplacementKeepsPreviousDocument(t *testing.T) {
	embedder := &failingAfterEmbedder{okFor: 2} // Add + one search query
	index, err := NewHybridIndex(embedder, .5)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := index.Add(ctx, Document{ID: "doc", Content: "original content"}); err != nil {
		t.Fatal(err)
	}
	embedder.okFor = 1
	if err := index.Add(ctx, Document{ID: "doc", Content: "replacement content"}); err == nil {
		t.Fatal("expected embedding failure")
	}
	embedder.okFor = 3
	results, err := index.Search(ctx, "original", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Chunk.Text != "original content" || results[0].VectorScore == 0 {
		t.Fatalf("previous document lost after failed replacement: %#v", results)
	}
}

func TestFileVectorIndexRemoveDocumentRollsBackFailedPersistence(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "store")
	index, err := OpenFileVectorIndex(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := index.Upsert(ctx, []Chunk{{ID: "doc:0", DocumentID: "doc", Text: "text"}}, [][]float64{{1, 0}}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("occupied"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := index.RemoveDocument(ctx, "doc"); err == nil {
		t.Fatal("expected persistence error")
	}
	if index.Count() != 1 {
		t.Fatalf("failed removal changed in-memory state: count=%d", index.Count())
	}
}

// mapVectorClient stores entries by chunk ID like a real Milvus/pgvector
// primary key and returns every stored row from Search, relying on the
// adapter to enforce tenant isolation.
type mapVectorClient struct {
	mu     sync.Mutex
	chunks map[string]Chunk
}

func newMapVectorClient() *mapVectorClient { return &mapVectorClient{chunks: map[string]Chunk{}} }

func (c *mapVectorClient) Upsert(_ context.Context, _ string, chunks []Chunk, _ [][]float64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, chunk := range chunks {
		c.chunks[chunk.ID] = chunk
	}
	return nil
}

func (c *mapVectorClient) Delete(_ context.Context, _ string, documentID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, chunk := range c.chunks {
		if chunk.DocumentID == documentID {
			delete(c.chunks, id)
		}
	}
	return nil
}

func (c *mapVectorClient) all() []Chunk {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Chunk, 0, len(c.chunks))
	for _, chunk := range c.chunks {
		out = append(out, chunk)
	}
	return out
}

func (c *mapVectorClient) Count(context.Context, string) (int, error) { return len(c.all()), nil }

type mapMilvus struct{ *mapVectorClient }

func (c mapMilvus) Search(_ context.Context, _ string, _ []float64, _ int, _ MetadataFilter) ([]MilvusHit, error) {
	var hits []MilvusHit
	for _, chunk := range c.all() {
		hits = append(hits, MilvusHit{ID: chunk.ID, DocumentID: chunk.DocumentID, TenantID: chunk.TenantID, Text: chunk.Text, Score: 1})
	}
	return hits, nil
}

type mapPGVector struct{ *mapVectorClient }

func (c mapPGVector) Search(_ context.Context, _ string, _ []float64, _ int, _ MetadataFilter) ([]PGVectorHit, error) {
	var hits []PGVectorHit
	for _, chunk := range c.all() {
		hits = append(hits, PGVectorHit{ID: chunk.ID, DocumentID: chunk.DocumentID, TenantID: chunk.TenantID, Text: chunk.Text, Score: 1})
	}
	return hits, nil
}

func TestExternalVectorStoresAreTenantScoped(t *testing.T) {
	milvusClient := mapMilvus{newMapVectorClient()}
	milvus, err := NewMilvusVectorStore(milvusClient, "docs")
	if err != nil {
		t.Fatal(err)
	}
	pgClient := mapPGVector{newMapVectorClient()}
	pg, err := NewPGVectorStore(pgClient, "docs")
	if err != nil {
		t.Fatal(err)
	}
	for name, store := range map[string]VectorDatabase{"milvus": milvus, "pgvector": pg} {
		t.Run(name, func(t *testing.T) {
			a := tenant.WithID(context.Background(), "tenant-a")
			b := tenant.WithID(context.Background(), "tenant-b")
			chunk := func(text string) []Chunk { return []Chunk{{ID: "doc:0", DocumentID: "doc", Text: text}} }
			if err := store.Upsert(a, chunk("secret of a"), [][]float64{{1, 0}}); err != nil {
				t.Fatal(err)
			}
			if err := store.Upsert(b, chunk("data of b"), [][]float64{{1, 0}}); err != nil {
				t.Fatal(err)
			}
			results, err := store.SearchVector(b, []float64{1, 0}, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(results) != 1 || results[0].Chunk.Text != "data of b" {
				t.Fatalf("tenant b results=%#v", results)
			}
			if err := store.RemoveDocument(b, "doc"); err != nil {
				t.Fatal(err)
			}
			results, err = store.SearchVector(a, []float64{1, 0}, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(results) != 1 || results[0].Chunk.Text != "secret of a" || results[0].Chunk.TenantID != "tenant-a" {
				t.Fatalf("tenant a data overwritten or deleted by tenant b: %#v", results)
			}
			if got := results[0].Citation.DocumentID; got != "doc" {
				t.Fatalf("citation exposes scoped document ID %q", got)
			}
		})
	}
}

func TestHybridIndexWithExternalStoreDoesNotLeakAcrossTenants(t *testing.T) {
	store, err := NewMilvusVectorStore(mapMilvus{newMapVectorClient()}, "docs")
	if err != nil {
		t.Fatal(err)
	}
	index, err := NewHybridIndexWithVectorDatabase(testEmbedder{}, store, .5)
	if err != nil {
		t.Fatal(err)
	}
	a := tenant.WithID(context.Background(), "tenant-a")
	b := tenant.WithID(context.Background(), "tenant-b")
	if err := index.Add(a, Document{ID: "a-doc", Content: "Alpha secret"}); err != nil {
		t.Fatal(err)
	}
	results, err := index.Search(b, "anything", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 0 {
		t.Fatalf("tenant b saw tenant a data: %#v", results)
	}
}
